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

package appclaim

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	anonymousMarker = "192.0.2.77"
	anonymousBody   = 8
	// anonymousWide is a limits file that refuses no request of a test.
	anonymousWide = `{"app":{"rate":1000,"burst":1000}}`
)

func TestParseAnonymousApps(t *testing.T) {
	got, err := ParseAnonymousApps(`[{"app":"dev/counts","maxBodyBytes":9,"requestsPerSecond":0.5},` +
		`{"app":"dev/beats.v2","maxBodyBytes":1,"requestsPerSecond":2,"burst":3}]`)
	if err != nil || len(got) != 2 || got["dev/counts"].RequestsPerSecond != 0.5 || *got["dev/beats.v2"].Burst != 3 {
		t.Errorf("valid list: %v, %v", got, err)
	}
	if got, err := ParseAnonymousApps(""); err != nil || got != nil {
		t.Errorf("empty list: %v, %v", got, err)
	}
	for name, list := range map[string]string{
		"no list":            `{}`,
		"more data":          `[] []`,
		"unknown field":      `[{"app":"dev/a","maxBodyBytes":9,"requestsPerSecond":1,"x":1}]`,
		"no namespace":       `[{"app":"a","maxBodyBytes":9,"requestsPerSecond":1}]`,
		"bad name":           `[{"app":"dev/a/b","maxBodyBytes":9,"requestsPerSecond":1}]`,
		"no body limit":      `[{"app":"dev/a","requestsPerSecond":1}]`,
		"no rate":            `[{"app":"dev/a","maxBodyBytes":9}]`,
		"a negative rate":    `[{"app":"dev/a","maxBodyBytes":9,"requestsPerSecond":-1}]`,
		"a too large rate":   `[{"app":"dev/a","maxBodyBytes":9,"requestsPerSecond":1000001}]`,
		"a burst of 0":       `[{"app":"dev/a","maxBodyBytes":9,"requestsPerSecond":1,"burst":0}]`,
		"the same App twice": `[{"app":"dev/a","maxBodyBytes":9,"requestsPerSecond":1},{"app":"dev/a","maxBodyBytes":9,"requestsPerSecond":1}]`,
	} {
		if _, err := ParseAnonymousApps(list); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// anonymousCheck gives a server of an anonymous App in front of app, and its spans.
func anonymousCheck(t *testing.T, limits string, app http.HandlerFunc) (*httptest.Server, *bytes.Buffer) {
	t.Helper()
	backend := httptest.NewServer(app)
	t.Cleanup(backend.Close)
	_, port, err := net.SplitHostPort(backend.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(port)
	tenants := &Tenants{NeedApp: true}
	path := filepath.Join(t.TempDir(), "limits.json")
	if err := os.WriteFile(path, []byte(limits), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tenants.Load(path); err != nil {
		t.Fatal(err)
	}
	spans := &bytes.Buffer{}
	check := &Check{Config: testCfg, Keys: &Keys{}, Spans: NewSpanWriter(spans), Tenants: tenants, Anonymous: true,
		MaxBody: anonymousBody, Next: Upstream("127.0.0.1", n, true)}
	srv := httptest.NewServer(check)
	t.Cleanup(srv.Close)
	return srv, spans
}

// The App gets no address, no token and no label, in each spelling of the headers.
func TestAnonymousAppGetsNoSender(t *testing.T) {
	var got http.Header
	var trailer http.Header
	srv, spans := anonymousCheck(t, anonymousWide, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		got, trailer = r.Header.Clone(), r.Trailer.Clone()
		w.WriteHeader(http.StatusAccepted)
	})
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/?q="+anonymousMarker,
		io.NopCloser(strings.NewReader("12345678")))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"X-Forwarded-For", "X_Forwarded_For", "X-Original-Forwarded-For", "Forwarded", "X-Real-Ip",
		"X-Client-Ip", "X-Cluster-Client-Ip", "X-Envoy-External-Address", "True-Client-Ip", "Cf-Connecting-Ip",
		"Cf-Connecting-Ipv6", "Fastly-Client-Ip", "Via", "Authorization", CallerHeader, "Koodam_Tenant",
		"Koodam-Tenant-Token", ClaimHeaderPrefix + "Team"} {
		r.Header[name] = []string{anonymousMarker}
	}
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	r.Header.Set("X-Batch", "7")
	r.Trailer = http.Header{"X-Real-Ip": {anonymousMarker}}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || got.Get("X-Batch") != "7" {
		t.Errorf("status %d, headers %v, trailers %v", resp.StatusCode, got, trailer)
	}
	if len(trailer) != 0 {
		t.Errorf("the App gets the trailers %v", trailer)
	}
	for _, h := range []http.Header{got, trailer} {
		text, _ := json.Marshal(h)
		for _, no := range []string{anonymousMarker, "127.0.0.1\"]", "Upgrade"} {
			if strings.Contains(string(text), no) {
				t.Errorf("the App gets %s: %s", no, text)
			}
		}
	}
	srv.Close()
	if s := spans.String(); strings.Contains(s, anonymousMarker) || strings.Contains(s, "127.0.0.1") ||
		!strings.Contains(s, `"status":202,"outcome":"anonymous"`) || strings.Contains(s, "caller") {
		t.Errorf("span: %s", s)
	}
}

func TestAnonymousLimits(t *testing.T) {
	calls := 0
	srv, spans := anonymousCheck(t, `{"app":{"rate":0.001,"burst":4}}`, func(_ http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.Copy(io.Discard, r.Body)
	})
	for i, c := range []struct {
		body    io.Reader
		status  int
		reason  string
		started int
	}{
		{strings.NewReader("12345678"), http.StatusOK, "", 1},
		// The length is known, so the App gets nothing.
		{strings.NewReader("123456789"), http.StatusRequestEntityTooLarge, ReasonBodyTooLarge, 1},
		// With no length, the check counts the bytes.
		{io.NopCloser(strings.NewReader("12345678")), http.StatusOK, "", 2},
		{io.NopCloser(strings.NewReader(strings.Repeat("x", 100_000))), http.StatusRequestEntityTooLarge, ReasonBodyTooLarge, -1},
		{strings.NewReader("1"), http.StatusTooManyRequests, ReasonAppRateLimited, -1},
	} {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL, c.body)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		text, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != c.status || resp.Header.Get(ReasonHeader) != c.reason ||
			strings.TrimSpace(string(text)) != c.reason || (c.started >= 0 && calls != c.started) {
			t.Errorf("request %d: status %d, reason %q, body %q, %d calls", i, resp.StatusCode,
				resp.Header.Get(ReasonHeader), text, calls)
		}
		if limited := c.status == http.StatusTooManyRequests; (resp.Header.Get("Retry-After") != "") != limited {
			t.Errorf("request %d: Retry-After is %q", i, resp.Header.Get("Retry-After"))
		}
	}
	srv.Close()
	for outcome, want := range map[string]int{OutcomeAnonymous: 2, ReasonBodyTooLarge: 2, ReasonAppRateLimited: 1} {
		if n := strings.Count(spans.String(), `"outcome":"`+outcome+`"`); n != want {
			t.Errorf("%d spans with %s, want %d", n, outcome, want)
		}
	}
}

// With no limit of the App, the check loads no file and permits no request.
func TestAnonymousNeedsTheLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits.json")
	tenants := &Tenants{NeedApp: true}
	for _, text := range []string{`{}`, `{"app":{}}`, `{"app":{"rate":1}}`, `{"app":{"rate":-1,"burst":1}}`} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if tenants.Load(path) == nil {
			t.Errorf("%s: no error", text)
		}
	}
	for _, none := range []*Tenants{nil, tenants} {
		if ok, wait := none.AllowApp(now); ok || wait <= 0 {
			t.Errorf("no limit: ok %v, wait %s", ok, wait)
		}
	}
	// A later file that is not valid keeps the limit and the bucket.
	_ = os.WriteFile(path, []byte(`{"app":{"rate":1,"burst":1}}`), 0o600)
	if err := tenants.Load(path); err != nil {
		t.Fatal(err)
	}
	if ok, _ := tenants.AllowApp(now); !ok {
		t.Error("the first request is refused")
	}
	_ = os.WriteFile(path, []byte(`{}`), 0o600)
	if tenants.Load(path) == nil {
		t.Error("a file with no limit of the App replaces the limit")
	}
	if ok, _ := tenants.AllowApp(now); ok {
		t.Error("the second request is permitted")
	}
	if ok, _ := tenants.AllowApp(now.Add(time.Second)); !ok {
		t.Error("the bucket gets no token")
	}
}

// A sender that does not end its body, or does not read the answer, cannot keep a request open.
func TestAnonymousRequestEnds(t *testing.T) {
	const long = 300 * time.Millisecond
	ended := make(chan struct{}, 3)
	srv, spans := anonymousCheck(t, anonymousWide, func(w http.ResponseWriter, r *http.Request) {
		defer func() { ended <- struct{}{} }()
		switch r.URL.Path {
		case "/body":
			_, _ = io.Copy(io.Discard, r.Body)
		case "/answer":
			data := make([]byte, 1<<20)
			for r.Context().Err() == nil {
				if _, err := w.Write(data); err != nil {
					return
				}
			}
		default:
			<-r.Context().Done()
		}
	})
	check := srv.Config.Handler.(*Check)
	check.maxTime = long
	for path, request := range map[string]string{
		"/body":   "POST /body HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n1\r\nx\r\n",
		"/answer": "GET /answer HTTP/1.1\r\nHost: a\r\n\r\n",
		"/app":    "GET /app HTTP/1.1\r\nHost: a\r\n\r\n",
	} {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(conn, request); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ended:
		case <-time.After(10 * time.Second):
			t.Errorf("%s: the request did not end", path)
		}
		for i := 0; check.active.Load() != 0; i++ {
			if i == 1000 {
				t.Fatalf("%s: %d open requests", path, check.active.Load())
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = conn.Close()
	}
	srv.Close()
	if n := strings.Count(spans.String(), `"outcome":"anonymous"`); n != 3 {
		t.Errorf("%d spans, want 3: %s", n, spans)
	}
}

func TestAnonymousOpenRequests(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	srv, spans := anonymousCheck(t, anonymousWide, func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/wait" {
			started <- struct{}{}
			<-release
		}
	})
	srv.Config.Handler.(*Check).maxActive = 1
	get := func(path string) (int, string) {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Error(err)
			return 0, ""
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Error(err)
			return 0, ""
		}
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header.Get(ReasonHeader)
	}
	first := make(chan int)
	go func() {
		status, _ := get("/wait")
		first <- status
	}()
	<-started
	if status, reason := get("/"); status != http.StatusServiceUnavailable || reason != ReasonAppBusy {
		t.Errorf("one more request: status %d, reason %q", status, reason)
	}
	close(release)
	if status := <-first; status != http.StatusOK {
		t.Errorf("the open request: status %d", status)
	}
	srv.Close()
	if !strings.Contains(spans.String(), `"outcome":"AppBusy"`) {
		t.Errorf("spans: %s", spans)
	}
}

// After an answer, a body with no end does not keep the connection open.
func TestAnonymousConnectionEnds(t *testing.T) {
	const chunked = "POST / HTTP/1.1\r\nHost: a\r\nTransfer-Encoding: chunked\r\n\r\n1\r\nx\r\n"
	for name, c := range map[string]struct {
		limits, request, want string
		active                int64
	}{
		"rate":   {`{"app":{"rate":0.001,"burst":1}}`, chunked, "429", 0},
		"busy":   {anonymousWide, chunked, "503", 1},
		"length": {anonymousWide, "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 99\r\n\r\nx", "413", 0},
		"app":    {anonymousWide, chunked, "202", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv, _ := anonymousCheck(t, c.limits, func(w http.ResponseWriter, _ *http.Request) {
				// The App answers before it gets the full body.
				_ = http.NewResponseController(w).EnableFullDuplex()
				w.WriteHeader(http.StatusAccepted)
			})
			check := srv.Config.Handler.(*Check)
			check.maxActive = 1
			check.active.Add(c.active)
			if name == "rate" {
				check.Tenants.AllowApp(time.Now())
			}
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if _, err := io.WriteString(conn, c.request); err != nil {
				t.Fatal(err)
			}
			// The limit of the request is 1 minute, so the answer and the end must come before it.
			_ = conn.SetReadDeadline(time.Now().Add(20 * time.Second))
			answer, err := io.ReadAll(conn)
			if err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 "+c.want) {
				t.Errorf("error %v, answer %q", err, answer)
			}
		})
	}
}
