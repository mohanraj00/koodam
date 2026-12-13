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
	"net"
	"sync"
	"time"
)

const (
	// MaxPerSource is the limit of the open connections from one source IP on a proxy listener.
	MaxPerSource = 64
	// DefaultMaxPerNamespace is the default of Proxy.MaxPerNamespace.
	DefaultMaxPerNamespace = 256
	// refusalPause is the time between two spans for the refused connections of one source.
	refusalPause = time.Second
)

// connLimit counts the open connections of one listener, for each source IP and for each
// namespace. All the sources with no identity share one limit, as a namespace with no name.
type connLimit struct {
	perSource, perNamespace int
	// namespaceOf gives the namespace of the pod with the source IP, or an empty string.
	namespaceOf func(ip string) string

	mu         sync.Mutex
	sources    map[string]int
	namespaces map[string]int
}

func (p *Proxy) newConnLimit() *connLimit {
	l := &connLimit{perSource: MaxPerSource, perNamespace: p.MaxPerNamespace, namespaceOf: p.NamespaceOf,
		sources: map[string]int{}, namespaces: map[string]int{}}
	if l.perNamespace <= 0 {
		l.perNamespace = DefaultMaxPerNamespace
	}
	return l
}

// take counts a connection of src. If a limit is reached, release is nil and reason is the reason
// of the span. release gives the place back, and more calls of it have no effect.
func (l *connLimit) take(src string) (namespace, reason string, release func()) {
	if l.namespaceOf != nil {
		namespace = l.namespaceOf(src)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sources[src] >= l.perSource {
		return namespace, reasonLimit, nil
	}
	if l.namespaceOf != nil && l.namespaces[namespace] >= l.perNamespace {
		return namespace, reasonNamespaceLimit, nil
	}
	l.sources[src]++
	l.namespaces[namespace]++
	return namespace, "", sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		drop(l.sources, src)
		drop(l.namespaces, namespace)
	})
}

// drop counts one connection less for key.
func drop(open map[string]int, key string) {
	if open[key]--; open[key] == 0 {
		delete(open, key)
	}
}

// Limit returns a listener for an HTTP server of the proxy. It closes a new connection at once, with
// a span, if its source IP or its namespace is at its limit.
func (p *Proxy) Limit(ln net.Listener) net.Listener {
	return &limitListener{Listener: ln, proxy: p, limit: p.newConnLimit()}
}

type limitListener struct {
	net.Listener
	proxy *Proxy
	limit *connLimit
}

func (l *limitListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		src := sourceIP(c.RemoteAddr().String())
		namespace, reason, release := l.limit.take(src)
		if release == nil {
			_ = c.Close()
			l.proxy.refuseConn(KindHTTP, src, namespace, reason)
			continue
		}
		return &limitedConn{Conn: c, release: release}, nil
	}
}

// refuseConn writes the span of a connection that a limit refuses before its first byte. An accept
// loop calls it, thus it does not wait for the sink. A source can connect again and again, so it
// gets one span for each kind and reason in refusalPause, and one goroutine writes it.
func (p *Proxy) refuseConn(kind, src, namespace, reason string) {
	key := [3]string{kind, src, reason}
	if _, recent := p.refusals.LoadOrStore(key, struct{}{}); recent {
		return
	}
	sp := Span{V: SpanVersion, Time: time.Now().UTC(), Source: src, Kind: kind, Namespace: namespace,
		Zone: p.Zone, Result: ResultDenied, Reason: reason}
	go func() {
		p.Sink.Write(sp)
		time.Sleep(refusalPause)
		p.refusals.Delete(key)
	}()
}

// limitedConn gives its place back to the listener on the first Close.
type limitedConn struct {
	net.Conn
	release func()
}

func (c *limitedConn) Close() error {
	c.release()
	return c.Conn.Close()
}
