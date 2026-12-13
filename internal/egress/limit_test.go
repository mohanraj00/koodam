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
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// limitedNamespace is the namespace at its limit.
const limitedNamespace = "dev-a"

// limited starts a listener with the limits of p, and gives a function that dials it. The function
// returns the two ends of the connection. The accepted end is nil if the proxy refused it.
func limited(t *testing.T, p *Proxy) (dial func() (pod, accepted net.Conn), sink chanSink) {
	t.Helper()
	sink = make(chanSink, 4)
	if p.Sink == nil {
		p.Sink = sink
	}
	inner, err := net.Listen("tcp", loopback+":0")
	if err != nil {
		t.Fatal(err)
	}
	ln := p.Limit(inner)
	t.Cleanup(func() { _ = ln.Close() })
	conns := make(chan net.Conn, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns <- c
		}
	}()
	return func() (net.Conn, net.Conn) {
		pod, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pod.Close() })
		refused := make(chan struct{})
		go func() {
			defer close(refused)
			_, _ = pod.Read(make([]byte, 1))
		}()
		select {
		case c := <-conns:
			return pod, c
		case <-refused:
			return pod, nil
		case <-time.After(5 * time.Second):
			t.Fatal("the proxy did not accept or close the connection")
			return nil, nil
		}
	}, sink
}

func TestSourceLimit(t *testing.T) {
	dial, sink := limited(t, &Proxy{})
	_, first := dial()
	for range MaxPerSource - 1 {
		if _, c := dial(); c == nil {
			t.Fatal("the proxy refused a connection below the limit")
		}
	}
	if _, c := dial(); c != nil {
		t.Fatal("the connection over the limit is open")
	}
	if sp := sink.next(t); sp.Result != ResultDenied || sp.Reason != reasonLimit || sp.Source != loopback {
		t.Fatalf("span %+v", sp)
	}
	// A closed connection gives its place back. Close twice: the count goes down only once.
	_ = first.Close()
	_ = first.Close()
	if _, c := dial(); c == nil {
		t.Fatal("the closed connection did not give its place back")
	}
	if _, c := dial(); c != nil {
		t.Fatal("the second Close gave a second place back")
	}
}

// One namespace at its limit does not block a second namespace.
func TestNamespaceLimit(t *testing.T) {
	var namespace atomic.Value
	namespace.Store(limitedNamespace)
	dial, sink := limited(t, &Proxy{MaxPerNamespace: 2,
		NamespaceOf: func(string) string { return namespace.Load().(string) }})
	_, first := dial()
	dial()
	if _, c := dial(); c != nil {
		t.Fatal("the third connection of dev-a is open")
	}
	if sp := sink.next(t); sp.Reason != reasonNamespaceLimit || sp.Namespace != limitedNamespace {
		t.Fatalf("span %+v", sp)
	}
	for _, other := range []string{"dev-b", ""} {
		namespace.Store(other)
		if _, c := dial(); c == nil {
			t.Fatalf("dev-a at its limit blocks the namespace %q", other)
		}
	}
	namespace.Store(limitedNamespace)
	_ = first.Close()
	if _, c := dial(); c == nil {
		t.Fatal("the closed connection did not give its place back")
	}
}

// blockedSink counts the spans, and each write stops until the channel closes.
type blockedSink struct {
	writes atomic.Int32
	first  chan Span
	open   chan struct{}
}

func (s *blockedSink) Write(sp Span) {
	if s.writes.Add(1) == 1 {
		s.first <- sp
	}
	<-s.open
}

// Many refused connections give one span, and a slow sink does not stop the other namespaces.
func TestRefusalDoesNotWaitForTheSink(t *testing.T) {
	sink := &blockedSink{first: make(chan Span, 1), open: make(chan struct{})}
	defer close(sink.open)
	var namespace atomic.Value
	namespace.Store(limitedNamespace)
	dial, _ := limited(t, &Proxy{Sink: sink, MaxPerNamespace: 1,
		NamespaceOf: func(string) string { return namespace.Load().(string) }})
	dial()
	for range 5 {
		if _, c := dial(); c != nil {
			t.Fatal("the connection over the limit is open")
		}
	}
	namespace.Store("dev-b")
	if _, c := dial(); c == nil {
		t.Fatal("the refused connections of dev-a block dev-b")
	}
	if sp := chanSink(sink.first).next(t); sp.Reason != reasonNamespaceLimit || sp.Namespace != limitedNamespace {
		t.Fatalf("span %+v", sp)
	}
	time.Sleep(50 * time.Millisecond)
	if n := sink.writes.Load(); n != 1 {
		t.Fatalf("%d spans for 5 refused connections in one pause", n)
	}
}

// The transparent TLS listener has the same limit for a namespace.
func TestTransparentTLSNamespaceLimit(t *testing.T) {
	var calls atomic.Int32
	addr, sink := startTLS(t, false, "443", func(p *Proxy) {
		p.MaxPerNamespace = 1
		p.NamespaceOf = func(string) string {
			// The first two connections come from dev-a, and the third one from dev-b.
			if calls.Add(1) < 3 {
				return limitedNamespace
			}
			return "dev-b"
		}
	})
	dial := func() net.Conn {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	dial()
	dial()
	if sp := sink.next(t); sp.Kind != KindTLS || sp.Reason != reasonNamespaceLimit || sp.Namespace != limitedNamespace {
		t.Fatalf("span %+v", sp)
	}
	// The proxy reads the first bytes of the connection of dev-b.
	_, _ = io.WriteString(dial(), "GET / HTTP/1.1\r\n\r\n")
	if sp := sink.next(t); sp.Reason != reasonNoTLS {
		t.Fatalf("dev-a at its limit blocks dev-b: span %+v", sp)
	}
}

// A refused call does not keep its connection.
func TestRefusalClosesTheConnection(t *testing.T) {
	pu, sink := start(t, true, "80", nil, func(p *Proxy) {
		p.Identify = func(*http.Request, *Span) error { return errUnknownIP }
	})
	c, err := net.Dial("tcp", pu.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_, _ = io.WriteString(c, "GET http://"+testHost+"/ HTTP/1.1\r\nHost: "+testHost+"\r\n\r\n")
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	// ReadAll returns with no error only if the proxy closes the connection.
	answer, err := io.ReadAll(c)
	if err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 403") {
		t.Fatalf("got the answer %q and the error %v, want 403 and a closed connection", answer, err)
	}
	if sp := sink.next(t); sp.Reason != reasonIdentity {
		t.Fatalf("span %+v", sp)
	}
}

// A tunnel and a plain HTTP call end at the maximum life, also while bytes move.
func TestMaxLife(t *testing.T) {
	const life = 300 * time.Millisecond
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for r.Context().Err() == nil {
			_, _ = io.WriteString(w, "x")
			_ = http.NewResponseController(w).Flush()
			time.Sleep(10 * time.Millisecond)
		}
	}))
	defer up.Close()
	tlsUp := httptest.NewTLSServer(up.Config.Handler)
	defer tlsUp.Close()
	check := func(t *testing.T, sink chanSink, began time.Time) {
		t.Helper()
		sp := sink.next(t)
		if sp.Result != ResultError || sp.Reason != reasonLife || sp.BytesIn == 0 {
			t.Fatalf("span %+v", sp)
		}
		if took := time.Since(began); took < life {
			t.Fatalf("the call ended after %v", took)
		}
	}
	maxLife := func(p *Proxy) { p.MaxLife = life }
	get := "GET / HTTP/1.1\r\nHost: " + testHost + "\r\n\r\n"
	secure := func(t *testing.T, c net.Conn) {
		t.Helper()
		tc := tls.Client(c, &tls.Config{ServerName: testHost, InsecureSkipVerify: true})
		_, _ = io.WriteString(tc, get)
		_, _ = io.Copy(io.Discard, tc)
	}
	t.Run("plain HTTP", func(t *testing.T) {
		pu, sink := start(t, false, port(t, up.URL), nil, maxLife)
		began := time.Now()
		c, err := net.Dial("tcp", pu.Host)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		host := net.JoinHostPort(testHost, port(t, up.URL))
		_, _ = io.WriteString(c, "GET http://"+host+"/ HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
		_, _ = io.Copy(io.Discard, c)
		check(t, sink, began)
	})
	t.Run("plain HTTP with a client that does not read", func(t *testing.T) {
		big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			chunk := make([]byte, 1<<20)
			for {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		}))
		defer big.Close()
		pu, sink := start(t, false, port(t, big.URL), nil, maxLife)
		began := time.Now()
		c, err := net.Dial("tcp", pu.Host)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		host := net.JoinHostPort(testHost, port(t, big.URL))
		_, _ = io.WriteString(c, "GET http://"+host+"/ HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
		check(t, sink, began)
	})
	t.Run("an upload that stops after the response", func(t *testing.T) {
		early := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		}))
		defer early.Close()
		pu, _ := start(t, false, port(t, early.URL), nil, maxLife)
		c, err := net.Dial("tcp", pu.Host)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		host := net.JoinHostPort(testHost, port(t, early.URL))
		_, _ = io.WriteString(c, "POST http://"+host+"/ HTTP/1.1\r\nHost: "+host+
			"\r\nConnection: close\r\nTransfer-Encoding: chunked\r\n\r\n1\r\nx\r\n")
		// The idle limit is 10 minutes, so only the life can close the connection in this time.
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.Copy(io.Discard, c); errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal("the connection is open after the maximum life")
		}
	})
	t.Run("plain HTTP with a slow client in the limit", func(t *testing.T) {
		const size = 8 << 20
		big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(make([]byte, size))
		}))
		defer big.Close()
		pu, sink := start(t, false, port(t, big.URL), nil, func(p *Proxy) { p.MaxLife = time.Minute })
		c, err := net.Dial("tcp", pu.Host)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		host := net.JoinHostPort(testHost, port(t, big.URL))
		_, _ = io.WriteString(c, "GET http://"+host+"/ HTTP/1.1\r\nHost: "+host+"\r\n\r\n")
		// The client stops for more than the limit of the other cases, then it reads.
		time.Sleep(2 * life)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if n, err := io.Copy(io.Discard, resp.Body); err != nil || n != size {
			t.Fatalf("got %d of %d bytes and the error %v", n, size, err)
		}
		if sp := sink.next(t); sp.Result != ResultOK || sp.BytesIn != size {
			t.Fatalf("span %+v", sp)
		}
	})
	t.Run("CONNECT", func(t *testing.T) {
		pu, sink := start(t, false, port(t, tlsUp.URL), nil, maxLife)
		began := time.Now()
		c, _ := connect(t, pu, net.JoinHostPort(testHost, port(t, tlsUp.URL)))
		secure(t, c)
		check(t, sink, began)
	})
	t.Run("transparent TLS", func(t *testing.T) {
		addr, sink := startTLS(t, false, port(t, tlsUp.URL), maxLife)
		began := time.Now()
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		secure(t, c)
		check(t, sink, began)
	})
}

func TestPipeIdle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		active bool
	}{{"an idle tunnel closes", false}, {"a tunnel that sends bytes stays open", true}} {
		t.Run(tc.name, func(t *testing.T) {
			client, pod := net.Pipe()
			upstream, remote := net.Pipe()
			defer func() { _ = pod.Close() }()
			defer func() { _ = remote.Close() }()
			go func() { _, _ = io.Copy(io.Discard, pod) }()
			stop := make(chan struct{})
			go func() {
				defer close(stop)
				if !tc.active {
					return
				}
				// The stream sends 1 byte for each 50ms, for 3 idle limits.
				for range 12 {
					if _, err := remote.Write([]byte("x")); err != nil {
						return
					}
					time.Sleep(50 * time.Millisecond)
				}
			}()
			idle := 200 * time.Millisecond
			start := time.Now()
			in, _ := pipe(client, client, upstream, idle, nil)
			took := time.Since(start)
			<-stop
			switch {
			case !tc.active && (took < idle || took > 2*idle):
				t.Fatalf("the idle tunnel closed after %v", took)
			case tc.active && (took < 3*idle || in != 12):
				t.Fatalf("the active tunnel closed after %v with %d bytes", took, in)
			}
		})
	}
}

func TestStalledBody(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	}))
	defer up.Close()
	pu, sink := start(t, false, port(t, up.URL), nil, func(p *Proxy) { p.Idle = 200 * time.Millisecond })
	c, err := net.Dial("tcp", pu.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	target := "http://" + net.JoinHostPort(testHost, port(t, up.URL)) + "/"
	// The pod promises 10 bytes, sends 1 and stops.
	_, _ = io.WriteString(c, "POST "+target+" HTTP/1.1\r\nHost: "+testHost+"\r\nContent-Length: 10\r\n\r\nx")
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err == nil {
		_ = resp.Body.Close()
	}
	sp := sink.next(t)
	if sp.Result == ResultOK && sp.Status == http.StatusOK {
		t.Fatalf("the stalled body passed: span %+v", sp)
	}
	if sp.BytesOut != 1 || !strings.HasPrefix(sp.Host, testHost) {
		t.Fatalf("span %+v", sp)
	}
}

// idleCall sends raw to a proxy with an idle limit of 200ms, and returns the time until the
// proxy ends the call.
func idleCall(t *testing.T, strict bool, upPort, raw string) (time.Duration, Span) {
	t.Helper()
	pu, sink := start(t, strict, upPort, nil, func(p *Proxy) { p.Idle = 200 * time.Millisecond })
	c, err := net.Dial("tcp", pu.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	begin := time.Now()
	_, _ = io.WriteString(c, raw)
	sp := sink.next(t)
	return time.Since(begin), sp
}

func TestIdleCalls(t *testing.T) {
	// The upstream sends the headers, then stops.
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer stalled.Close()
	// The upstream accepts an upgrade, then stops.
	upgrade := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "test")
		w.WriteHeader(http.StatusSwitchingProtocols)
		c, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = io.Copy(io.Discard, c)
	}))
	defer upgrade.Close()
	get := func(up *httptest.Server, extra string) string {
		return "GET http://" + net.JoinHostPort(testHost, port(t, up.URL)) + "/ HTTP/1.1\r\nHost: " + testHost +
			"\r\n" + extra + "\r\n"
	}
	tests := []struct {
		name, upPort, raw, reason string
		strict                    bool
	}{
		{"a response that stops after the headers", port(t, stalled.URL), get(stalled, ""), reasonIdle, false},
		{"an upgrade with no bytes", port(t, upgrade.URL), get(upgrade, "Connection: Upgrade\r\nUpgrade: test\r\n"),
			reasonIdle, false},
		{"a denied address with a body that does not come", port(t, stalled.URL),
			"POST http://" + net.JoinHostPort(testHost, port(t, stalled.URL)) + "/ HTTP/1.1\r\nHost: " + testHost +
				"\r\nContent-Length: 1\r\n\r\n", reasonAddress, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			took, sp := idleCall(t, tc.strict, tc.upPort, tc.raw)
			if took > 2*time.Second || sp.Reason != tc.reason {
				t.Fatalf("the call ended after %v, span %+v", took, sp)
			}
		})
	}
}

func TestWatchStopWaitsForFire(t *testing.T) {
	var a activity
	started := make(chan struct{})
	var done atomic.Bool
	stop := a.watch(context.Background(), 20*time.Millisecond, func() {
		close(started)
		time.Sleep(100 * time.Millisecond)
		done.Store(true)
	})
	<-started
	stop()
	if !done.Load() {
		t.Fatal("stop returned before fire was complete")
	}
	stop()
}

func TestKeepAliveAfterTheIdleLimit(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer up.Close()
	idle := 200 * time.Millisecond
	pu, sink := start(t, false, port(t, up.URL), nil, func(p *Proxy) { p.Idle = idle })
	c, err := net.Dial("tcp", pu.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	raw := "GET http://" + net.JoinHostPort(testHost, port(t, up.URL)) + "/ HTTP/1.1\r\nHost: " + testHost + "\r\n\r\n"
	for i := range 2 {
		if i == 1 {
			// The deadlines of the first call end before the second call.
			time.Sleep(2 * idle)
		}
		_, _ = io.WriteString(c, raw)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if sp := sink.next(t); resp.StatusCode != http.StatusOK || sp.Result != ResultOK {
			t.Fatalf("call %d: status %d, span %+v", i, resp.StatusCode, sp)
		}
	}
}
