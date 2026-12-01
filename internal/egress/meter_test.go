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
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testRunID  = "0b5d2a51-run"
	otherRun   = "7c1e9f04-run"
	goodBearer = "Bearer good"
)

// withRun gives the proxy the meter m, and pods of the run testRunID with the egress byte cap runCap.
func withRun(m *RunMeter, runCap int64) func(*Proxy) {
	return func(p *Proxy) {
		p.Meter = m
		p.Identify = func(_ *http.Request, sp *Span) error {
			sp.Namespace, sp.Agent, sp.RunID, sp.runCap, sp.capped = ns, "a1", testRunID, runCap, true
			return nil
		}
	}
}

// add counts the bytes of sp in m as one connection that ended.
func add(m *RunMeter, sp *Span) {
	end, _ := m.Open(sp, func() {})
	end()
}

// admit is true if m permits a new connection of the run of sp.
func admit(m *RunMeter, sp *Span) bool {
	_, ok := m.Open(sp, func() {})
	return ok
}

// get sends one HTTP/1.1 request on the TLS connection c and reads the full answer.
func get(t *testing.T, c *tls.Conn) {
	t.Helper()
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: "+testHost+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// The proxy counts the bytes during the copy. Thus it refuses a new CONNECT of the run while a
// tunnel above the cap is still open. The open tunnel continues.
func TestConnectEgressBytesCap(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hello")
	}))
	defer up.Close()
	m := NewRunMeter()
	pu, sink := start(t, false, port(t, up.URL), nil, withRun(m, 100))
	target := net.JoinHostPort(testHost, port(t, up.URL))

	// The tunnel stays open. Its bytes are in the total of the run before it ends.
	c1, code := connect(t, pu, target)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	//nolint:gosec // The test server has a self-signed certificate.
	open := tls.Client(c1, &tls.Config{ServerName: testHost, InsecureSkipVerify: true})
	get(t, open)
	if live := m.Total(testRunID); live <= 100 {
		t.Fatalf("the live total is %d, want more than the cap", live)
	}

	// The proxy refuses the next tunnel.
	if _, code := connect(t, pu, target); code != http.StatusForbidden {
		t.Fatalf("got the status %d, want 403", code)
	}
	sp := sink.next(t)
	if sp.Result != ResultDenied || sp.Reason != ReasonEgressBytesCap || sp.RunID != testRunID || sp.RunBytes <= 100 {
		t.Fatalf("span %+v", sp)
	}

	// The open tunnel continues. After it ends, the total is the bytes of its span.
	get(t, open)
	_ = open.Close()
	sp = sink.next(t)
	if sp.Result != ResultOK || sp.RunBytes != sp.BytesIn+sp.BytesOut {
		t.Fatalf("span %+v", sp)
	}
	if got := m.Total(testRunID); got != sp.RunBytes {
		t.Fatalf("the meter has %d, the span has %d", got, sp.RunBytes)
	}
}

const (
	// bigAnswer is the size of the answer of bigHandler. It is much more than closeCap.
	bigAnswer = 4 << 20
	// closeCap is the cap of the run in the tests of the close at the cap. A TLS handshake is less.
	closeCap = 256 << 10
)

func bigHandler(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, bigAnswer)) }

// withClose is withRun for a run that closes its open connections at the cap.
func withClose(m *RunMeter) func(*Proxy) {
	return func(p *Proxy) {
		withRun(m, closeCap)(p)
		identify := p.Identify
		p.Identify = func(r *http.Request, sp *Span) error {
			sp.closeAtCap = true
			return identify(r, sp)
		}
	}
}

// cutSpans reads n spans of connections that the meter closed at the cap. The total of the run is
// then at the cap, and above it by at most the copy steps in progress of the n connections.
func cutSpans(t *testing.T, m *RunMeter, sink chanSink, kind string, n int) {
	t.Helper()
	for range n {
		if sp := sink.next(t); sp.Kind != kind || sp.Result != ResultDenied || sp.Reason != ReasonEgressBytesCap {
			t.Fatalf("span %+v", sp)
		}
	}
	if got, most := m.Total(testRunID), int64(closeCap+n*2*copyChunk); got < closeCap || got > most {
		t.Fatalf("the total is %d, want from %d to %d", got, closeCap, most)
	}
}

// download asks for the big answer on the TLS connection c, and returns the bytes that came.
func download(t *testing.T, c *tls.Conn) int64 {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: "+testHost+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, c)
	return n
}

// closed fails the test if the connection c is still open.
func closed(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the connection is open: %v", err)
	}
}

// With the close at the cap, the proxy closes each open CONNECT tunnel of the run when the live
// total comes to the cap. Then it refuses a new tunnel.
func TestConnectClosesAtTheCap(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(bigHandler))
	defer up.Close()
	m := NewRunMeter()
	pu, sink := start(t, false, port(t, up.URL), nil, withClose(m))
	target := net.JoinHostPort(testHost, port(t, up.URL))
	dial := func() *tls.Conn {
		c, code := connect(t, pu, target)
		if code != http.StatusOK {
			t.Fatalf("status %d", code)
		}
		//nolint:gosec // The test server has a self-signed certificate.
		tc := tls.Client(c, &tls.Config{ServerName: testHost, InsecureSkipVerify: true})
		if err := tc.Handshake(); err != nil {
			t.Fatal(err)
		}
		return tc
	}
	idle, busy := dial(), dial()
	if n := download(t, busy); n >= bigAnswer {
		t.Fatalf("the tunnel moved %d bytes, the full answer", n)
	}
	closed(t, idle)
	cutSpans(t, m, sink, KindConnect, 2)
	if _, code := connect(t, pu, target); code != http.StatusForbidden {
		t.Fatalf("got the status %d, want 403", code)
	}
}

// With the close at the cap, the proxy closes each open transparent TLS connection of the run.
func TestTransparentTLSClosesAtTheCap(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(bigHandler))
	defer up.Close()
	m := NewRunMeter()
	addr, sink := startTLS(t, false, port(t, up.URL), withClose(m))
	dial := func() *tls.Conn {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		//nolint:gosec // The test server has a self-signed certificate.
		tc := tls.Client(c, &tls.Config{ServerName: testHost, InsecureSkipVerify: true})
		if err := tc.Handshake(); err != nil {
			t.Fatal(err)
		}
		return tc
	}
	idle, busy := dial(), dial()
	if n := download(t, busy); n >= bigAnswer {
		t.Fatalf("the connection moved %d bytes, the full answer", n)
	}
	closed(t, idle)
	cutSpans(t, m, sink, KindTLS, 2)
}

// With the close at the cap, the proxy ends each open HTTP call of the run: a download, an upload
// and a call that waits for its answer.
func TestHTTPClosesAtTheCap(t *testing.T) {
	hold := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wait":
			select {
			case <-hold:
			case <-r.Context().Done():
			}
		case "/upload":
			_, _ = io.Copy(io.Discard, r.Body)
		default:
			bigHandler(w, r)
		}
	}))
	defer up.Close()
	defer close(hold)
	base := "http://" + net.JoinHostPort(testHost, port(t, up.URL))

	t.Run("a download ends, and a call that waits ends", func(t *testing.T) {
		m := NewRunMeter()
		pu, sink := start(t, false, port(t, up.URL), nil, withClose(m))
		c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 10 * time.Second}
		waited := make(chan error, 1)
		started := make(chan struct{})
		go func() {
			close(started)
			resp, err := c.Get(base + "/wait")
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					err = errors.New("the call that waits got the status 200")
				} else {
					err = nil
				}
			} else {
				err = nil
			}
			waited <- err
		}()
		<-started
		eventually(t, "the open call", func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			tot := m.totals[testRunID]
			return tot != nil && len(tot.open) == 1
		})
		resp, err := c.Get(base + "/big")
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if err == nil || n >= bigAnswer {
			t.Fatalf("the call moved %d bytes with the error %v", n, err)
		}
		if err := <-waited; err != nil {
			t.Fatal(err)
		}
		cutSpans(t, m, sink, KindHTTP, 2)
		resp, err = c.Get(base + "/big")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("got the status %d, want 403", resp.StatusCode)
		}
	})

	t.Run("an upload ends", func(t *testing.T) {
		m := NewRunMeter()
		pu, sink := start(t, false, port(t, up.URL), nil, withClose(m))
		c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 10 * time.Second}
		resp, err := c.Post(base+"/upload", "application/octet-stream", bytes.NewReader(make([]byte, bigAnswer)))
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				t.Fatal("the upload got the status 200")
			}
		}
		cutSpans(t, m, sink, KindHTTP, 1)
	})
}

// After a 101 answer, the bytes of the upgraded connection count in the span and in the meter, and
// the proxy closes the connection at the cap.
func TestHTTPUpgradeCountsAndClosesAtTheCap(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		_ = buf.Flush()
		_, _ = io.Copy(c, c)
	}))
	defer up.Close()
	m := NewRunMeter()
	pu, sink := start(t, false, port(t, up.URL), nil, withClose(m))
	c, err := net.Dial("tcp", pu.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	target := net.JoinHostPort(testHost, port(t, up.URL))
	_, _ = io.WriteString(c, "GET http://"+target+"/ HTTP/1.1\r\nHost: "+target+
		"\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("got %v and the error %v, want 101", resp, err)
	}
	// The echo of each block comes back before the next block, so the count is exact.
	block := make([]byte, 1024)
	sent := 0
	for ; sent < bigAnswer; sent += len(block) {
		if _, err := c.Write(block); err != nil {
			break
		}
		if _, err := io.ReadFull(br, block); err != nil {
			break
		}
	}
	if sent >= bigAnswer {
		t.Fatal("the upgraded connection moved all the bytes")
	}
	sp := sink.next(t)
	if sp.Kind != KindHTTP || sp.Result != ResultDenied || sp.Reason != ReasonEgressBytesCap ||
		sp.BytesIn+sp.BytesOut != sp.RunBytes || sp.RunBytes < closeCap || sp.RunBytes > closeCap+int64(2*len(block)) {
		t.Fatalf("span %+v after %d bytes", sp, sent)
	}
}

// For a run that divides its cap between the replicas, each proxy replica applies its part: the
// cap divided by the count of the replicas. For each other run, each replica applies the full cap.
func TestRunMeterReplicas(t *testing.T) {
	m := NewRunMeter()
	m.Replicas = 2
	add(m, &Span{RunID: testRunID, BytesIn: 49})
	sp := Span{RunID: testRunID, runCap: 100, capped: true, splitCap: true}
	full := Span{RunID: testRunID, runCap: 100, capped: true}
	if m.Limit(&sp) != 50 || !admit(m, &sp) {
		t.Fatalf("the part is %d, and the meter refuses 49 bytes", m.Limit(&sp))
	}
	add(m, &Span{RunID: testRunID, BytesOut: 1})
	if admit(m, &sp) {
		t.Fatal("the meter permits a connection at the part of the cap")
	}
	// The same run with no division of the cap gets the full cap on this replica.
	if m.Limit(&full) != 100 || !admit(m, &full) {
		t.Fatalf("the limit is %d, and the meter refuses 50 bytes with the full cap", m.Limit(&full))
	}
	add(m, &Span{RunID: testRunID, BytesOut: 50})
	if admit(m, &full) {
		t.Fatal("the meter permits a connection at the full cap")
	}
	// A cap that is less than the count of the replicas gives a part of 0.
	if one := (Span{RunID: otherRun, runCap: 1, capped: true, splitCap: true}); m.Limit(&one) != 0 || admit(m, &one) {
		t.Fatal("the meter permits a connection with a part of 0")
	}
	if m.Limit(&Span{RunID: testRunID}) != -1 {
		t.Fatal("a run with no cap has a part")
	}
}

// The meter stops each open connection of a run that closes at the cap, one time, and only then.
// A connection of the run that does not close at the cap continues.
func TestRunMeterStopsAtTheCap(t *testing.T) {
	m := NewRunMeter()
	stops := map[string]int{}
	open := func(name string, closeAtCap bool) (*Span, func()) {
		sp := &Span{RunID: testRunID, runCap: 100, capped: true, closeAtCap: closeAtCap}
		end, ok := m.Open(sp, func() { stops[name]++ })
		if !ok {
			t.Fatalf("the meter refuses %s", name)
		}
		return sp, end
	}
	a, endA := open("a", true)
	b, endB := open("b", true)
	c, endC := open("c", false)
	a.count(99)
	if len(stops) != 0 {
		t.Fatalf("the meter stopped %v under the cap", stops)
	}
	c.count(1)
	b.count(5)
	if stops["a"] != 1 || stops["b"] != 1 || stops["c"] != 0 {
		t.Fatalf("got the stops %v, want one for a and one for b", stops)
	}
	a.BytesIn, b.BytesOut, c.BytesIn = 99, 5, 1
	endA()
	endB()
	endC()
	if a.Result != ResultDenied || a.Reason != ReasonEgressBytesCap || b.Result != ResultDenied || c.Result != "" {
		t.Fatalf("got the results %q, %q and %q", a.Result, b.Result, c.Result)
	}
	if c.RunBytes != 105 || m.Total(testRunID) != 105 {
		t.Fatalf("got %d and %d, want 105", c.RunBytes, m.Total(testRunID))
	}
	// A run with no cap never closes.
	free := &Span{RunID: otherRun, closeAtCap: true}
	end, _ := m.Open(free, func() { stops["free"]++ })
	free.count(1 << 30)
	end()
	if stops["free"] != 0 || free.Result != "" {
		t.Fatal("the meter stopped a run with no cap")
	}
}

// At the cap, the proxy refuses a new transparent TLS connection of the run.
func TestTransparentTLSEgressBytesCap(t *testing.T) {
	up := httptest.NewTLSServer(http.NotFoundHandler())
	defer up.Close()
	m := NewRunMeter()
	add(m, &Span{RunID: testRunID, BytesIn: 60, BytesOut: 40})
	addr, sink := startTLS(t, false, port(t, up.URL), withRun(m, 100))
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	//nolint:gosec // The test server has a self-signed certificate.
	if err := tls.Client(c, &tls.Config{ServerName: testHost, InsecureSkipVerify: true}).Handshake(); err == nil {
		t.Fatal("the handshake passed")
	}
	if sp := sink.next(t); sp.Kind != KindTLS || sp.Result != ResultDenied || sp.Reason != ReasonEgressBytesCap {
		t.Fatalf("span %+v", sp)
	}
}

// A run with no cap, or a pod with no run, is never refused.
func TestRunMeterAdmit(t *testing.T) {
	m := NewRunMeter()
	add(m, &Span{RunID: testRunID, BytesIn: 10})
	tests := []struct {
		name string
		sp   Span
		want bool
	}{
		{"under the cap", Span{RunID: testRunID, runCap: 11, capped: true}, true},
		{"at the cap", Span{RunID: testRunID, runCap: 10, capped: true}, false},
		{"a cap of 0", Span{RunID: otherRun, runCap: 0, capped: true}, false},
		{"no cap", Span{RunID: testRunID}, true},
		{"no run", Span{runCap: 0, capped: true}, true},
	}
	for _, tc := range tests {
		if got := admit(m, &tc.sp); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	var none *RunMeter
	add(none, &Span{RunID: testRunID, BytesIn: 10})
	if !admit(none, &Span{RunID: testRunID, capped: true}) || none.Total(testRunID) != 0 {
		t.Fatal("a nil meter counts or refuses")
	}
}

// The meter adds the 2 directions, ignores a negative count, and removes old totals.
func TestRunMeterAdd(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	m := NewRunMeter()
	m.TTL, m.Now = time.Hour, func() time.Time { return now }
	sp := Span{RunID: testRunID, BytesIn: 7, BytesOut: 5}
	add(m, &sp)
	sp2 := Span{RunID: testRunID, BytesIn: -1, BytesOut: 3}
	add(m, &sp2)
	if sp.RunBytes != 12 || sp2.RunBytes != 15 || m.Total(testRunID) != 15 {
		t.Fatalf("got %d, %d and %d", sp.RunBytes, sp2.RunBytes, m.Total(testRunID))
	}
	add(m, &Span{BytesIn: 9})
	if m.Total("") != 0 {
		t.Fatal("the meter counts a span with no run")
	}
	now = now.Add(2 * time.Hour)
	add(m, &Span{RunID: otherRun, BytesIn: 1})
	if m.Total(testRunID) != 0 || m.Total(otherRun) != 1 {
		t.Fatalf("got %d and %d after the TTL", m.Total(testRunID), m.Total(otherRun))
	}
}

func TestTotalsHandler(t *testing.T) {
	m := NewRunMeter()
	add(m, &Span{RunID: testRunID, BytesIn: 30, BytesOut: 12})
	h := m.Handler(func(_ context.Context, token string) error {
		if token != "good" {
			return errTokenRefused
		}
		return nil
	})
	tests := []struct {
		name, method, path, auth string
		want                     int
	}{
		{"no token", http.MethodGet, TotalsPath + testRunID, "", http.StatusUnauthorized},
		{"not a bearer token", http.MethodGet, TotalsPath + testRunID, "Basic good", http.StatusUnauthorized},
		{"an empty token", http.MethodGet, TotalsPath + testRunID, "Bearer  ", http.StatusUnauthorized},
		{"a refused token", http.MethodGet, TotalsPath + testRunID, "Bearer bad", http.StatusForbidden},
		{"a refused token and a bad path", http.MethodGet, "/x", "Bearer bad", http.StatusForbidden},
		{"POST", http.MethodPost, TotalsPath + testRunID, goodBearer, http.StatusMethodNotAllowed},
		{"no run", http.MethodGet, TotalsPath, goodBearer, http.StatusNotFound},
		{"a nested path", http.MethodGet, TotalsPath + "a/b", goodBearer, http.StatusNotFound},
		{"a long run ID", http.MethodGet, TotalsPath + strings.Repeat("a", 64), goodBearer, http.StatusNotFound},
		{"another path", http.MethodGet, "/metrics", goodBearer, http.StatusNotFound},
		{"a valid token", http.MethodGet, TotalsPath + testRunID, goodBearer, http.StatusOK},
	}
	for _, tc := range tests {
		r := httptest.NewRequest(tc.method, "http://proxy"+tc.path, nil)
		if tc.auth != "" {
			r.Header.Set("Authorization", tc.auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, w.Code, tc.want)
		}
		if strings.Contains(w.Body.String(), "good") || strings.Contains(w.Body.String(), "bad") {
			t.Errorf("%s: the answer has the token", tc.name)
		}
		if tc.want != http.StatusOK {
			continue
		}
		var got RunTotal
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got != (RunTotal{RunID: testRunID, EgressBytes: 42}) {
			t.Errorf("got %q, %v", w.Body.String(), err)
		}
	}
}

func TestTokenReviewer(t *testing.T) {
	const user = "system:serviceaccount:koodam-system:koodam-controller-manager"
	ok := authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{TotalsAudience},
		User: authenticationv1.UserInfo{Username: user}}
	tests := []struct {
		name    string
		status  func(*authenticationv1.TokenReviewStatus)
		failed  bool
		wantErr bool
	}{
		{"a token of the controller", func(*authenticationv1.TokenReviewStatus) {}, false, false},
		{"not authenticated", func(s *authenticationv1.TokenReviewStatus) { s.Authenticated = false }, false, true},
		{"another user", func(s *authenticationv1.TokenReviewStatus) { s.User.Username = "system:anonymous" }, false, true},
		{"another audience", func(s *authenticationv1.TokenReviewStatus) { s.Audiences = []string{"https://kubernetes.default.svc"} }, false, true},
		{"a review error", func(s *authenticationv1.TokenReviewStatus) { s.Error = "expired" }, false, true},
		{"a failed review", func(*authenticationv1.TokenReviewStatus) {}, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewClientset()
			var got *authenticationv1.TokenReview
			cs.PrependReactor("create", "tokenreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
				got = a.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
				if tc.failed {
					return true, nil, errors.New("the API server has the token secret-token")
				}
				r := got.DeepCopy()
				r.Status = *ok.DeepCopy()
				tc.status(&r.Status)
				return true, r, nil
			})
			v := TokenReviewer{Reviews: cs.AuthenticationV1().TokenReviews(), Audience: TotalsAudience, User: user}
			err := v.Authorize(context.Background(), "secret-token")
			if (err != nil) != tc.wantErr {
				t.Fatalf("got %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "secret-token") {
				t.Fatal("the error has the token")
			}
			if got == nil || got.Spec.Token != "secret-token" || len(got.Spec.Audiences) != 1 || got.Spec.Audiences[0] != TotalsAudience {
				t.Fatalf("the review is %+v", got)
			}
		})
	}
	if err := (TokenReviewer{}).Authorize(context.Background(), "t"); err == nil {
		t.Fatal("a reviewer with no configuration accepts a token")
	}
}

func TestRunEnv(t *testing.T) {
	env := func(vals ...string) []corev1.EnvVar {
		var out []corev1.EnvVar
		for i := 0; i+1 < len(vals); i += 2 {
			out = append(out, corev1.EnvVar{Name: vals[i], Value: vals[i+1]})
		}
		return out
	}
	tests := []struct {
		name       string
		containers []corev1.Container
		runID      string
		runCap     int64
		capped     bool
	}{
		{"a cap", []corev1.Container{{Name: agentContainer, Env: env(RunIDEnv, "u1", RunCapEnv, "500")}}, "u1", 500, true},
		{"the last value applies", []corev1.Container{{Name: agentContainer,
			Env: env(RunCapEnv, "9", RunIDEnv, "fake", RunIDEnv, "u1", RunCapEnv, "500")}}, "u1", 500, true},
		{"a cap of 0", []corev1.Container{{Name: agentContainer, Env: env(RunIDEnv, "u1", RunCapEnv, "0")}}, "u1", 0, true},
		{"no cap", []corev1.Container{{Name: agentContainer, Env: env(RunIDEnv, "u1")}}, "u1", 0, false},
		{"a negative cap", []corev1.Container{{Name: agentContainer, Env: env(RunIDEnv, "u1", RunCapEnv, "-1")}}, "u1", 0, false},
		{"a cap that is not a number", []corev1.Container{{Name: agentContainer, Env: env(RunIDEnv, "u1", RunCapEnv, "1Gi")}}, "u1", 0, false},
		{"no run ID", []corev1.Container{{Name: agentContainer, Env: env(RunCapEnv, "500")}}, "", 0, false},
		{"another container", []corev1.Container{{Name: "sidecar", Env: env(RunIDEnv, "u1", RunCapEnv, "500")}}, "", 0, false},
	}
	for _, tc := range tests {
		p := agentPod(pod1, podA)
		p.Spec.Containers = tc.containers
		id, c, capped, atCap, split := runEnv(p)
		if id != tc.runID || c != tc.runCap || capped != tc.capped || atCap || split {
			t.Errorf("%s: got %q, %d, %v, %v, %v", tc.name, id, c, capped, atCap, split)
		}
	}
	// Only the last value Close of a run with a cap closes at the cap. Only the last value Replicas
	// of a run with a cap divides the cap between the replicas.
	for _, tc := range []struct {
		name         string
		env          []corev1.EnvVar
		close, split bool
	}{
		{"close", env(RunIDEnv, "u1", RunCapEnv, "500", RunAtCapEnv, AtCapClose), true, false},
		{"the last close value applies",
			env(RunIDEnv, "u1", RunCapEnv, "500", RunAtCapEnv, AtCapClose, RunAtCapEnv, "Refuse"), false, false},
		{"a different case", env(RunIDEnv, "u1", RunCapEnv, "500", RunAtCapEnv, "close"), false, false},
		{"close with no cap", env(RunIDEnv, "u1", RunAtCapEnv, AtCapClose), false, false},
		{"split", env(RunIDEnv, "u1", RunCapEnv, "500", RunCapSplitEnv, CapSplitReplicas), false, true},
		{"the last split value applies",
			env(RunIDEnv, "u1", RunCapEnv, "500", RunCapSplitEnv, "None", RunCapSplitEnv, CapSplitReplicas), false, true},
		{"split with no cap", env(RunIDEnv, "u1", RunCapSplitEnv, CapSplitReplicas), false, false},
		{"close and split", env(RunIDEnv, "u1", RunCapEnv, "500", RunAtCapEnv, AtCapClose, RunCapSplitEnv,
			CapSplitReplicas), true, true},
	} {
		p := agentPod(pod1, podA)
		p.Spec.Containers = []corev1.Container{{Name: agentContainer, Env: tc.env}}
		if _, _, _, atCap, split := runEnv(p); atCap != tc.close || split != tc.split {
			t.Errorf("%s: got %v and %v, want %v and %v", tc.name, atCap, split, tc.close, tc.split)
		}
	}

	// Identify gives the run of an Agent pod, and no run for a Workspace pod.
	x := NewPodIndex()
	p := agentPod(pod1, podA)
	p.Spec.Containers = []corev1.Container{{Name: agentContainer, Env: env(RunIDEnv, "u1", RunCapEnv, "500")}}
	x.Set(p)
	w := pod("ws-0", podB, map[string]string{AgentLabel: "a1", WorkspaceLabel: "w1", UserLabel: alice})
	w.Spec.Containers = p.Spec.Containers
	x.Set(w)
	if sp, err := identify(t, x, podA, nil); err != nil || sp.RunID != "u1" || sp.runCap != 500 || !sp.capped {
		t.Fatalf("span %+v, %v", sp, err)
	}
	if sp, err := identify(t, x, podB, nil); err != nil || sp.RunID != "" || sp.capped {
		t.Fatalf("span %+v, %v", sp, err)
	}
}

// A run with no ended connection for more than the TTL keeps its total and its cap while its pod is
// in the index. After its last pod leaves, the meter keeps the total for the TTL.
func TestRunMeterKeepsActiveRun(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	x := NewPodIndex()
	m := NewRunMeter()
	m.TTL, m.Now = time.Hour, func() time.Time { return now }
	m.Active, x.RunGone = x.HasRun, m.Gone
	p := agentPod(pod1, podA)
	p.Spec.Containers = []corev1.Container{{Name: agentContainer,
		Env: []corev1.EnvVar{{Name: RunIDEnv, Value: testRunID}, {Name: RunCapEnv, Value: "100"}}}}
	x.Set(p)
	add(m, &Span{RunID: testRunID, BytesIn: 60, BytesOut: 40})
	other := func() { add(m, &Span{RunID: otherRun, BytesIn: 1}) }

	// 2 prunes, each after more than the TTL with no connection of the run.
	for range 2 {
		now = now.Add(3 * time.Hour)
		other()
	}
	sp, err := identify(t, x, podA, nil)
	if err != nil || m.Total(testRunID) != 100 || admit(m, &sp) {
		t.Fatalf("the total is %d, the span is %+v, %v: want the total and the cap", m.Total(testRunID), sp, err)
	}

	// The pod leaves after a long time with no prune. The TTL starts then.
	now = now.Add(3 * time.Hour)
	x.Set(func() *corev1.Pod { q := p.DeepCopy(); q.Status.Phase = corev1.PodSucceeded; return q }())
	if x.HasRun(testRunID) {
		t.Fatal("an ended pod keeps its run in the index")
	}
	now = now.Add(2 * time.Minute)
	other()
	if m.Total(testRunID) != 100 {
		t.Fatalf("the total is %d after the pod left, want 100", m.Total(testRunID))
	}
	now = now.Add(time.Hour)
	other()
	if m.Total(testRunID) != 0 {
		t.Fatalf("the total is %d after the TTL, want 0", m.Total(testRunID))
	}
}

// The index counts the pods of each run, also a pod with no IP, until the last pod leaves.
func TestPodIndexRuns(t *testing.T) {
	x := NewPodIndex()
	var gone []string
	x.RunGone = func(id string) { gone = append(gone, id) }
	withRun := func(name, ip string) *corev1.Pod {
		p := agentPod(name, ip)
		p.Spec.Containers = []corev1.Container{{Name: agentContainer, Env: []corev1.EnvVar{{Name: RunIDEnv, Value: testRunID}}}}
		return p
	}
	pending := withRun("a1-run-pending", "")
	pending.Status.Phase = corev1.PodPending
	x.Set(pending)
	x.Set(withRun(pod1, podA))
	x.Set(withRun(pod1, podA))
	if !x.HasRun(testRunID) || x.HasRun(otherRun) {
		t.Fatal("the index does not have the run")
	}
	x.Delete(ns, pod1)
	if !x.HasRun(testRunID) || len(gone) != 0 {
		t.Fatalf("the run left with a pod in the index: %v", gone)
	}
	x.Delete(ns, "a1-run-pending")
	if x.HasRun(testRunID) || len(gone) != 1 || gone[0] != testRunID {
		t.Fatalf("got %v, want the run to leave one time", gone)
	}
}
