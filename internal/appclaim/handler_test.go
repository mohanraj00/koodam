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
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mohanraj00/koodam/internal/tenanttoken"
)

func TestCheckHandler(t *testing.T) {
	f := newFixture(t)
	path := filepath.Join(t.TempDir(), "jwks.json")
	if err := os.WriteFile(path, f.jwks, 0o600); err != nil {
		t.Fatal(err)
	}
	keys := &Keys{}
	if err := keys.Load(path); err != nil {
		t.Fatal(err)
	}
	// A file that is not valid keeps the last valid keys.
	_ = os.WriteFile(path, []byte("{"), 0o600)
	if keys.Load(path) == nil || keys.Load(path+".none") == nil || keys.set.Load() == nil {
		t.Fatal("A reload that fails must give an error and keep the keys.")
	}
	var got http.Header
	spans := &bytes.Buffer{}
	check := &Check{Config: testCfg, Keys: keys, Spans: NewSpanWriter(spans), App: testAud, Version: "shop-v1",
		Now: func() time.Time { return now },
		Next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.Header.Clone()
			w.WriteHeader(http.StatusAccepted)
		})}
	token := f.sign(t, header(algES256, "e1"), claims(nil))
	call := func(method string, set func(*http.Request)) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/orders?secret=1", nil)
		r.Header.Set(CallerHeader, forged)
		r.Header.Set(TenantHeader, forged)
		set(r)
		w := httptest.NewRecorder()
		check.ServeHTTP(w, r)
		return w
	}

	w := call(http.MethodPost, func(r *http.Request) { r.Header.Set("Authorization", "bearer "+token) })
	if w.Code != http.StatusAccepted || got.Get(CallerHeader) != testCaller || got.Get(TenantHeader) != testTenant ||
		got.Get("Authorization") != "" {
		t.Errorf("valid claim: status %d, headers %v", w.Code, got)
	}
	got = nil
	for name, set := range map[string]func(*http.Request){
		"no header":    func(*http.Request) {},
		"basic scheme": func(r *http.Request) { r.Header.Set("Authorization", "Basic "+token) },
		"2 headers":    func(r *http.Request) { r.Header["Authorization"] = []string{"Bearer " + token, "Bearer " + token} },
		"bad token":    func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token+"x") },
	} {
		w := call("PROPFIND", set)
		if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "Bearer" || got != nil {
			t.Errorf("%s: status %d, the app got the request: %v", name, w.Code, got != nil)
		}
	}
	lines := strings.Split(strings.TrimSpace(spans.String()), "\n")
	var first Span
	if len(lines) != 5 || json.Unmarshal([]byte(lines[0]), &first) != nil {
		t.Fatalf("spans: %q", spans.String())
	}
	want := Span{V: SpanVersion, Time: now.UTC(), Kind: KindIngress, App: testAud, Version: "shop-v1",
		Method: http.MethodPost, Status: http.StatusAccepted, Outcome: outcomeOK, Caller: testCaller, Tenant: testTenant}
	if first != want {
		t.Errorf("span: %+v", first)
	}
	for _, secret := range []string{token, strings.Split(token, ".")[2], forged, "secret=1", "PROPFIND"} {
		if strings.Contains(spans.String(), secret) {
			t.Errorf("A span has %q.", secret)
		}
	}
	if !strings.Contains(spans.String(), `"method":"OTHER","status":401,"outcome":"signature"`) {
		t.Errorf("The span of a refusal is not correct: %s", spans.String())
	}
}

func TestUpstreamAndStatus(t *testing.T) {
	var host, forwarded, caller, token string
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, forwarded, caller = r.Host, r.Header.Get("X-Forwarded-For"), r.Header.Get(CallerHeader)
		token = r.Header.Get(tenanttoken.Header)
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("tea"))
	}))
	defer app.Close()
	_, port, _ := net.SplitHostPort(app.Listener.Addr().String())
	n, _ := strconv.Atoi(port)
	r := httptest.NewRequest(http.MethodGet, "http://shop.example.com/", nil)
	r.Header.Set("X-Forwarded-For", "203.0.113.7")
	// A Connection header that names the label or the tenant token does not remove them.
	r.Header.Set("Connection", CallerHeader+", "+tenanttoken.Header)
	r.Header.Set(CallerHeader, "alice")
	r.Header.Set(tenanttoken.Header, "signed")
	rec := httptest.NewRecorder()
	w := &statusWriter{ResponseWriter: rec, status: http.StatusOK}
	Upstream("127.0.0.1", n, false).ServeHTTP(w, r)
	if w.status != http.StatusTeapot || rec.Body.String() != "tea" || host != "shop.example.com" ||
		!strings.HasPrefix(forwarded, "203.0.113.7, ") || w.Unwrap() != rec || caller != "alice" || token != "signed" {
		t.Errorf("status %d, body %q, host %q, forwarded %q, caller %q, token %q", w.status, rec.Body.String(), host,
			forwarded, caller, token)
	}

	// With no app, the answer has a fixed text and no detail of the error.
	app.Close()
	rec = httptest.NewRecorder()
	Upstream("127.0.0.1", n, false).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://shop.example.com/", nil))
	if rec.Code != http.StatusBadGateway || rec.Body.String() != "The app did not answer.\n" {
		t.Errorf("status %d, body %q", rec.Code, rec.Body.String())
	}
}

// The check uses a connection to the app again, also with more callers than the idle connections
// that Go keeps by default.
func TestUpstreamKeepsConnections(t *testing.T) {
	const callers = 8
	var started atomic.Int32
	arrived := make(chan struct{}, callers)
	release := make(chan struct{})
	app := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		arrived <- struct{}{}
		<-release
	}))
	app.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			started.Add(1)
		}
	}
	app.Start()
	defer app.Close()
	_, port, _ := net.SplitHostPort(app.Listener.Addr().String())
	n, _ := strconv.Atoi(port)
	check := httptest.NewServer(Upstream("127.0.0.1", n, false))
	defer check.Close()
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: callers}}
	// In each round, all callers have an open request at the same time.
	for range 3 {
		var wg sync.WaitGroup
		for range callers {
			wg.Go(func() {
				res, err := client.Get(check.URL)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
				if res.StatusCode != http.StatusOK {
					t.Errorf("status %d", res.StatusCode)
				}
			})
		}
		for range callers {
			select {
			case <-arrived:
			case <-time.After(5 * time.Second):
				t.Fatal("a request did not get to the app")
			}
		}
		for range callers {
			release <- struct{}{}
		}
		wg.Wait()
	}
	if got := started.Load(); got > callers {
		t.Errorf("%d connections to the app for %d callers", got, callers)
	}
}

func TestValidUpstreamHost(t *testing.T) {
	for _, h := range []string{"127.0.0.1", "::1", "kd-shop-v1.team-a.svc.cluster.local"} {
		if err := ValidUpstreamHost(h); err != nil {
			t.Errorf("%q: %v", h, err)
		}
	}
	for _, h := range []string{"", "shop:8080", "http://shop", "user@shop", "shop/path", "a b"} {
		if ValidUpstreamHost(h) == nil {
			t.Errorf("%q is accepted", h)
		}
	}
}

// An aborted answer stops the handler with a panic. The request still has a span.
func TestCheckWritesSpanOnAbort(t *testing.T) {
	f := newFixture(t)
	keys := &Keys{}
	keys.set.Store(f.keys)
	spans := &bytes.Buffer{}
	check := &Check{Config: testCfg, Keys: keys, Spans: NewSpanWriter(spans),
		Next: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusPartialContent)
			panic(http.ErrAbortHandler)
		})}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer "+f.sign(t, header(algES256, "e1"), claims(nil)))
	func() {
		defer func() {
			if recover() != http.ErrAbortHandler { //nolint:errorlint // The panic value is the sentinel itself.
				t.Error("The abort did not go to the server.")
			}
		}()
		check.ServeHTTP(httptest.NewRecorder(), r)
	}()
	if !strings.Contains(spans.String(), `"status":206,"outcome":"ok"`) {
		t.Errorf("The span of an aborted answer is not correct: %q", spans.String())
	}
}

func TestCheckGivesTheTenantToken(t *testing.T) {
	f := newFixture(t)
	path := filepath.Join(t.TempDir(), "jwks.json")
	keys := &Keys{}
	if err := errors.Join(os.WriteFile(path, f.jwks, 0o600), keys.Load(path)); err != nil {
		t.Fatal(err)
	}
	key, err := tenanttoken.PrivateKey(bytes.Repeat([]byte{7}, tenanttoken.SeedSize))
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := tenanttoken.PublicKey(tenanttoken.PublicText(key))
	var got http.Header
	spans := &bytes.Buffer{}
	check := &Check{Config: testCfg, Keys: keys, Spans: NewSpanWriter(spans), Now: func() time.Time { return now },
		TokenKey: key, TokenLife: time.Minute, SignCaller: true,
		Next: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() })}
	call := func(claim string) {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Authorization", "Bearer "+claim)
		// A caller cannot give a token to the app.
		r.Header.Set(tenanttoken.Header, forged)
		got = nil
		check.ServeHTTP(httptest.NewRecorder(), r)
	}

	call(f.sign(t, header(algES256, "e1"), claims(nil)))
	token := got.Get(tenanttoken.Header)
	if tenant, caller, err := tenanttoken.Verify(pub, token, now.Add(59*time.Second)); err != nil ||
		tenant != testTenant || caller != got.Get(CallerHeader) || caller == "" {
		t.Fatalf("The token of the app: tenant %q, caller %q, %v", tenant, caller, err)
	}
	if _, _, err := tenanttoken.Verify(pub, token, now.Add(time.Minute)); !errors.Is(err, tenanttoken.ErrExpired) {
		t.Errorf("The token must end after TokenLife: %v", err)
	}
	if strings.Contains(spans.String(), token) || strings.Contains(spans.String(), strings.Split(token, ".")[2]) {
		t.Error("A span has the tenant token.")
	}

	// Without SignCaller, the token is the same as before the caller label. An old proxy accepts it.
	check.SignCaller = false
	call(f.sign(t, header(algES256, "e1"), claims(nil)))
	if got.Get(tenanttoken.Header) != tenanttoken.Sign(key, testTenant, "", now.Add(time.Minute)) {
		t.Error("Without SignCaller, the token must have the tenant label only.")
	}

	// A claim with no tenant label gets no token, and a check with no key gives no token.
	check.Config.TenantClaim = ""
	call(f.sign(t, header(algES256, "e1"), claims(nil)))
	if got == nil || got.Get(tenanttoken.Header) != "" {
		t.Errorf("A request with no tenant label must have no token: %v", got)
	}
	check.Config, check.TokenKey = testCfg, nil
	call(f.sign(t, header(algES256, "e1"), claims(nil)))
	if got == nil || got.Get(TenantHeader) != testTenant || got.Get(tenanttoken.Header) != "" {
		t.Errorf("A check with no key must give no token: %v", got)
	}
}
