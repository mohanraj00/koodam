/*
Copyright 2026 Mohan Raj.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package egress

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	dnsTimeout = 5 * time.Second
	// dnsRetry is the time after which the responder sends a UDP query to the cluster DNS again,
	// as a stub resolver does. The total wait stays at dnsTimeout.
	dnsRetry = time.Second
	// maxDNSQueries is the limit of the queries that the responder answers at the same time.
	maxDNSQueries = 512
	// maxTCPPerSource is the limit of the open TCP connections from one source address.
	maxTCPPerSource = 8
	// tcpLifetime is the longest time that a TCP connection stays open.
	tcpLifetime = 30 * time.Second
	netUDP      = "udp"
)

// Resolver is the DNS server of the Agent and Workspace pods. It sends a name in the cluster
// domain to the cluster DNS. It answers each other name itself: the A record is Answer, and the
// other types are empty. It never sends an external name upstream, so a query cannot carry data
// out of the cluster.
type Resolver struct {
	// Answer is the IPv4 address of the proxy. It is required.
	Answer netip.Addr
	// ClusterDNS is the host:port of the cluster DNS. It is required.
	ClusterDNS string
	// ClusterDomain is the cluster domain. The default is cluster.local.
	ClusterDomain string
	// TTL is the time to live of an answer, in seconds. The default is 30.
	TTL uint32
	// Exchange sends a query to the cluster DNS and returns the response. The default dials
	// ClusterDNS with network ("udp" or "tcp").
	Exchange func(ctx context.Context, query []byte, network string) ([]byte, error)

	// timeout and retry replace dnsTimeout and dnsRetry in a test.
	timeout, retry time.Duration
}

// Respond returns the response to query. It returns nil if query has no valid header, or if
// query is a response.
func (r *Resolver) Respond(ctx context.Context, query []byte, network string) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(query)
	if err != nil || h.Response {
		return nil
	}
	if h.OpCode != 0 {
		return r.reply(h, nil, dnsmessage.RCodeNotImplemented, nil)
	}
	// Check the question count before the parse, so that a large message costs no allocation.
	// Start read the header, so query has at least 12 bytes.
	if binary.BigEndian.Uint16(query[4:6]) != 1 {
		return r.reply(h, nil, dnsmessage.RCodeFormatError, nil)
	}
	q, err := p.Question()
	if err != nil || q.Class != dnsmessage.ClassINET {
		return r.reply(h, nil, dnsmessage.RCodeFormatError, nil)
	}
	if r.inCluster(q.Name.String()) {
		resp, err := r.exchange(ctx, query, network)
		if err != nil {
			return r.reply(h, &q, dnsmessage.RCodeServerFailure, nil)
		}
		return resp
	}
	var a *dnsmessage.AResource
	if q.Type == dnsmessage.TypeA {
		a = &dnsmessage.AResource{A: r.Answer.As4()}
	}
	return r.reply(h, &q, dnsmessage.RCodeSuccess, a)
}

// inCluster is true for a name in the cluster domain.
func (r *Resolver) inCluster(name string) bool {
	domain := r.ClusterDomain
	if domain == "" {
		domain = "cluster.local"
	}
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	domain = strings.ToLower(strings.Trim(domain, "."))
	return name == domain || strings.HasSuffix(name, "."+domain)
}

// reply builds a response to the query with header h. q and a can be nil.
func (r *Resolver) reply(h dnsmessage.Header, q *dnsmessage.Question, rcode dnsmessage.RCode,
	a *dnsmessage.AResource) []byte {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: h.ID, Response: true, OpCode: h.OpCode,
		RecursionDesired: h.RecursionDesired, RecursionAvailable: true, RCode: rcode})
	b.EnableCompression()
	if q != nil {
		_ = b.StartQuestions()
		_ = b.Question(*q)
		if a != nil {
			ttl := r.TTL
			if ttl == 0 {
				ttl = 30
			}
			_ = b.StartAnswers()
			_ = b.AResource(dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: ttl}, *a)
		}
	}
	msg, err := b.Finish()
	if err != nil {
		return nil
	}
	return msg
}

func (r *Resolver) exchange(ctx context.Context, query []byte, network string) ([]byte, error) {
	if r.Exchange != nil {
		return r.Exchange(ctx, query, network)
	}
	timeout, retry := dnsTimeout, dnsRetry
	if r.timeout > 0 {
		timeout, retry = r.timeout, r.retry
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c, err := (&net.Dialer{}).DialContext(ctx, network, r.ClusterDNS)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Close() }()
	deadline, _ := ctx.Deadline()
	_ = c.SetDeadline(deadline)
	if network == netUDP {
		return exchangeUDP(c, query, deadline, retry)
	}
	if err := writeTCPMessage(c, query); err != nil {
		return nil, err
	}
	return readTCPMessage(c)
}

// exchangeUDP sends query on c, and sends it again after each retry until deadline. It returns
// the first response with the ID of query. It ignores each other packet.
func exchangeUDP(c net.Conn, query []byte, deadline time.Time, retry time.Duration) ([]byte, error) {
	buf := make([]byte, 65535)
	for {
		if _, err := c.Write(query); err != nil {
			return nil, err
		}
		wait := time.Now().Add(retry)
		if wait.After(deadline) {
			wait = deadline
		}
		_ = c.SetReadDeadline(wait)
		for {
			n, err := c.Read(buf)
			if err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() && time.Now().Before(deadline) {
					break
				}
				return nil, err
			}
			// A response has the ID of the query and the QR bit.
			if n >= 12 && buf[0] == query[0] && buf[1] == query[1] && buf[2]&0x80 != 0 {
				return bytes.Clone(buf[:n]), nil
			}
		}
	}
}

// ServeUDP answers the queries on pc until ctx ends.
func (r *Resolver) ServeUDP(ctx context.Context, pc net.PacketConn) error {
	go func() {
		<-ctx.Done()
		_ = pc.Close()
	}()
	slots := make(chan struct{}, maxDNSQueries)
	buf := make([]byte, 65535)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case slots <- struct{}{}:
		default:
			// Too many queries at the same time. The client sends the query again.
			continue
		}
		query := bytes.Clone(buf[:n])
		go func() {
			defer func() { <-slots }()
			if resp := r.Respond(ctx, query, netUDP); resp != nil {
				_, _ = pc.WriteTo(resp, addr)
			}
		}()
	}
}

// ServeTCP answers the queries on ln until ctx ends.
func (r *Resolver) ServeTCP(ctx context.Context, ln net.Listener) error {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	slots := make(chan struct{}, maxDNSQueries)
	var mu sync.Mutex
	open := map[string]int{}
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		src := sourceIP(c.RemoteAddr().String())
		mu.Lock()
		admit := open[src] < maxTCPPerSource
		if admit {
			select {
			case slots <- struct{}{}:
				open[src]++
			default:
				admit = false
			}
		}
		mu.Unlock()
		if !admit {
			_ = c.Close()
			continue
		}
		go func() {
			defer func() {
				_ = c.Close()
				mu.Lock()
				if open[src]--; open[src] == 0 {
					delete(open, src)
				}
				mu.Unlock()
				<-slots
			}()
			// The shutdown closes the open connections too.
			defer context.AfterFunc(ctx, func() { _ = c.Close() })()
			end := time.Now().Add(tcpLifetime)
			for {
				deadline := time.Now().Add(10 * time.Second)
				if deadline.After(end) {
					deadline = end
				}
				_ = c.SetDeadline(deadline)
				query, err := readTCPMessage(c)
				if err != nil {
					return
				}
				resp := r.Respond(ctx, query, "tcp")
				if resp == nil || writeTCPMessage(c, resp) != nil {
					return
				}
			}
		}()
	}
}

// readTCPMessage reads a DNS message with its 2-byte length prefix.
func readTCPMessage(c io.Reader) ([]byte, error) {
	var n [2]byte
	if _, err := io.ReadFull(c, n[:]); err != nil {
		return nil, err
	}
	msg := make([]byte, binary.BigEndian.Uint16(n[:]))
	if _, err := io.ReadFull(c, msg); err != nil {
		return nil, err
	}
	return msg, nil
}

// writeTCPMessage writes a DNS message with its 2-byte length prefix.
func writeTCPMessage(c io.Writer, msg []byte) error {
	if len(msg) > 65535 {
		return errors.New("the DNS message is too large")
	}
	_, err := c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(msg))), msg...))
	return err
}
