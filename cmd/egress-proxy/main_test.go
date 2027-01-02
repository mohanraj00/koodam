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

package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mohanraj00/koodam/internal/egress"
)

func TestList(t *testing.T) {
	if got := list(" 443, ,8443,"); !slices.Equal(got, []string{"443", "8443"}) {
		t.Fatalf("got %q", got)
	}
	if got := list(""); got != nil {
		t.Fatalf("got %q", got)
	}
}

func TestPermitPublic(t *testing.T) {
	permit := permitPublic(netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.0.2.1"))
	for addr, want := range map[string]bool{
		"192.0.2.1": false, "::ffff:192.0.2.1": false, "2001:db8::1": false,
		"2001:db8::1%test": false, "169.254.169.254": false, "127.0.0.1": false,
		"192.0.2.2": true,
	} {
		if got := permit(netip.MustParseAddr(addr)); got != want {
			t.Errorf("%s permitted = %t, want %t", addr, got, want)
		}
	}
}

func TestProbes(t *testing.T) {
	var ready atomic.Bool
	m := probeMux(&ready)
	code := func(path string) int {
		w := httptest.NewRecorder()
		m.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code
	}
	if code("/healthz") != http.StatusOK || code("/readyz") != http.StatusServiceUnavailable {
		t.Fatal("the probes before the pod caches sync are wrong")
	}
	ready.Store(true)
	if code("/readyz") != http.StatusOK {
		t.Fatal("/readyz is not ready after the sync")
	}
}

// A pod cannot hold a connection to a test port, so it cannot stop the test of a different pod and
// cannot use the memory of the proxy. While the proxy stops, the forbidden port stays open after the
// permitted port closes. If it closed first, a guard could end with no active policy.
func TestPolicyTestPortsCloseEachConnection(t *testing.T) {
	free := func() string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		return ln.Addr().String()
	}
	permitted, forbidden := free(), free()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	closeTests, err := servePolicyTests(ctx, permitted, forbidden)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTests()
	for _, addr := range []string{permitted, forbidden} {
		for range 200 {
			c, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Fatalf("the port does not accept a connection: %v", err)
			}
			defer func() { _ = c.Close() }()
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			if n, err := c.Read(make([]byte, 1)); n != 0 || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("the port sent %d bytes or did not close the connection: %v", n, err)
			}
		}
	}
	open := func(addr string) bool {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}
	closes := func(addr string) bool {
		for range 100 {
			if !open(addr) {
				return true
			}
			time.Sleep(20 * time.Millisecond)
		}
		return false
	}
	stop()
	if !closes(permitted) {
		t.Error("the permitted port accepts a connection after the stop")
	}
	if !open(forbidden) {
		t.Error("the forbidden port closes before the caller closes it")
	}
	closeTests()
	if !closes(forbidden) {
		t.Error("the forbidden port accepts a connection after the close")
	}
	const wrong = "127.0.0.1:99999"
	for _, a := range [][2]string{{wrong, ""}, {"", wrong}} {
		if _, err := servePolicyTests(context.Background(), a[0], a[1]); err == nil {
			t.Errorf("the addresses %q give no error", a)
		}
	}
}

// A pod with no policy can reach the probe port, so a proxy request to it must not go to a different host.
func TestProbesAreNotAProxy(t *testing.T) {
	var ready atomic.Bool
	s := httptest.NewServer(probeMux(&ready))
	defer s.Close()
	hits := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer other.Close()
	host := strings.TrimPrefix(other.URL, "http://")
	for req, want := range map[string]string{
		"GET /healthz HTTP/1.1\r\nHost: x\r\n\r\n":                                    "200",
		"CONNECT " + host + " HTTP/1.1\r\nHost: " + host + "\r\n\r\n":                 "404",
		"GET " + other.URL + "/ HTTP/1.1\r\nHost: " + host + "\r\n\r\n":               "404",
		"GET /llm/v1/models HTTP/1.1\r\nHost: x\r\n\r\n":                              "404",
		"GET " + other.URL + "/healthz HTTP/1.1\r\nHost: x\r\n\r\n":                   "200",
		"POST " + other.URL + "/llm HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n": "404",
	} {
		c, err := net.Dial("tcp", strings.TrimPrefix(s.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(c, req); err != nil {
			t.Fatal(err)
		}
		line, err := bufio.NewReader(c).ReadString('\n')
		_ = c.Close()
		if err != nil || !strings.HasPrefix(line, "HTTP/1.1 "+want) {
			t.Errorf("%q: got %q, %v, want %s", req, line, err, want)
		}
	}
	if hits != 0 {
		t.Errorf("the port sent %d requests to a different host", hits)
	}
}

func TestSetZone(t *testing.T) {
	const zone = "zone-a"
	plain := &egress.Proxy{Sink: egress.NewJSONSink(io.Discard)}
	if err := setZone(plain, "", ""); err != nil || plain.Zone != "" || plain.HostZones != nil {
		t.Errorf("an install with no zone: %v, %+v", err, plain)
	}
	if _, wrapped := plain.Sink.(egress.ZoneSink); wrapped {
		t.Error("an install with no zone writes a zone to its spans")
	}
	p := &egress.Proxy{Sink: egress.NewJSONSink(io.Discard)}
	if err := setZone(p, zone, "far.example.com=zone-b,*.example.net="+zone); err != nil {
		t.Fatal(err)
	}
	if sink, ok := p.Sink.(egress.ZoneSink); !ok || sink.Zone != zone || p.Zone != zone || p.HostZones.Len() != 2 {
		t.Errorf("an install with a zone: %+v", p)
	}
	for name, tc := range map[string][2]string{
		"a zone that is not a label": {"Zone_A", ""},
		"host zones with no zone":    {"", "far.example.com=zone-b"},
		"a bad host zone":            {zone, "far.example.com"},
	} {
		if err := setZone(&egress.Proxy{Sink: egress.NewJSONSink(io.Discard)}, tc[0], tc[1]); err == nil {
			t.Errorf("%s is accepted", name)
		}
	}
}

func TestParseGateway(t *testing.T) {
	const host = "koodam-litellm.koodam-system.svc:4000"
	if u, err := parseGateway("http://" + host); err != nil || u.Host != host {
		t.Fatalf("got %v %v", u, err)
	}
	for _, bad := range []string{"ftp://gw", "http:///path", "gw:4000", "http://user:pass@gw",
		"http://gw?key=x", "http://gw#x", "%"} {
		if _, err := parseGateway(bad); err == nil {
			t.Errorf("parseGateway(%q) gave no error", bad)
		} else if strings.Contains(err.Error(), "pass") {
			t.Errorf("the error of %q holds the URL: %v", bad, err)
		}
	}
}

func TestCheckLimits(t *testing.T) {
	for _, tc := range []struct {
		replicas, perNamespace int
		maxLife                time.Duration
		ok                     bool
	}{
		{1, 1, time.Second, true}, {2, maxConns, time.Hour, true},
		{0, 1, time.Second, false}, {1, 0, time.Second, false}, {1, maxConns + 1, time.Second, false}, {1, 1, 0, false},
	} {
		if err := checkLimits(tc.replicas, tc.perNamespace, tc.maxLife); (err == nil) != tc.ok {
			t.Errorf("%+v: got the error %v", tc, err)
		}
	}
}

func TestCheckCaller(t *testing.T) {
	for _, send := range []bool{false, true} {
		for _, tokens := range []bool{false, true} {
			if err := checkCaller(send, tokens); (err != nil) != (send && !tokens) {
				t.Errorf("send %v, tokens %v: got the error %v", send, tokens, err)
			}
		}
	}
}

// TestMain runs main in place of the tests if runMain is set. Then a test can start the
// binary with flags.
func TestMain(m *testing.M) {
	if os.Getenv(runMain) != "" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const runMain = "KOODAM_TEST_RUN_MAIN"

// A list that is not valid stops the proxy. Thus a wrong list never gives an App the default
// record.
func TestBadProtectedApps(t *testing.T) {
	for _, list := range []string{"shop", "dev/shop,", "dev/*", "dev/shop books"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "--protected-apps="+list)
		cmd.Env = append(os.Environ(), runMain+"=1")
		out, err := cmd.CombinedOutput()
		if _, ok := errors.AsType[*exec.ExitError](err); !ok || !strings.Contains(string(out), "is not namespace/name") {
			t.Errorf("%q: the proxy gives %v: %s", list, err, out)
		}
	}
}
