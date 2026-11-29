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
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	allowedHost = "api.example.test"
	otherHost   = "other.example.test"
	metadataIP  = "169.254.169.254"
)

func setAllowHosts(t *testing.T, p *unstructured.Unstructured, entries []string) {
	t.Helper()
	if err := unstructured.SetNestedStringSlice(p.Object, entries, "spec", "egress", "allowHosts"); err != nil {
		t.Fatal(err)
	}
}

func TestProfileHostRules(t *testing.T) {
	q := NewQuarantines()
	p := profile(qProfile, ns)
	setAllowHosts(t, p, []string{"API.example.test.:443", "*.cdn.example.test", "*.edge.example.test:443",
		"192.0.2.1", "[2001:db8::1]:443", "*.0.2.2"})
	q.setProfile(p)
	q.setProfile(profile("without-list", otherNS))
	for _, tc := range []struct {
		namespace, host, port string
		allowed               bool
	}{
		{ns, "api.EXAMPLE.test.", "443", true},
		{ns, "ap\u0130.example.test", "443", false},
		{ns, allowedHost, "80", false},
		{ns, "deep.a.cdn.example.test", "80", true},
		{ns, "cdn.example.test", "443", false},
		{ns, "wrongcdn.example.test", "443", false},
		{ns, "a.edge.example.test", "443", true},
		{ns, "a.edge.example.test", "80", false},
		{ns, "192.0.2.1", "80", true},
		{ns, "192.0.2.2", "80", false},
		{ns, "2001:DB8::1", "443", true},
		{ns, "2001:db8:0::1", "443", false},
		{otherNS, otherHost, "80", true},
		{"unbound", otherHost, "80", true},
	} {
		if got := q.AllowsHost(tc.namespace, tc.host, tc.port); got != tc.allowed {
			t.Errorf("%s %s:%s allowed = %t, want %t", tc.namespace, tc.host, tc.port, got, tc.allowed)
		}
	}
	setAllowHosts(t, p, []string{})
	q.setProfile(p)
	if q.AllowsHost(ns, allowedHost, "443") {
		t.Fatal("an empty list permits a host")
	}
}

type hostTestTransport struct{}

func (hostTestTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
}

func TestProxyProfileHostRules(t *testing.T) {
	const upPort = "443"
	q := NewQuarantines()
	profileObj := profile(qProfile, ns)
	setAllowHosts(t, profileObj, []string{allowedHost, loopback, metadataIP, "foreign.example.test"})
	q.setProfile(profileObj)
	var lookupCount atomic.Int32
	configure := func(p *Proxy) {
		withQuarantine(q)(p)
		p.AllowsHost = q.AllowsHost
		p.Zone = zoneHere
		p.HostZones = mustHostZones(t, "foreign.example.test="+zoneFar)
		p.Resolve = func(context.Context, string) ([]netip.Addr, error) {
			lookupCount.Add(1)
			return []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr(loopback)}, nil
		}
	}
	sink := make(chanSink, 1)
	p := &Proxy{Sink: sink, HTTPPorts: []string{upPort}}
	configure(p)
	p.init()
	p.direct = hostTestTransport{}
	check := func(handler http.Handler, method, target, host string, code int, reason string) {
		t.Helper()
		r := httptest.NewRequest(method, target, nil)
		if host != "" {
			r.Host = net.JoinHostPort(host, upPort)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		sp := sink.next(t)
		if w.Code != code || sp.Reason != reason {
			t.Fatalf("status %d, span %+v", w.Code, sp)
		}
		if code == http.StatusForbidden && (sp.Result != ResultDenied || w.Body.String() != "egress denied: "+reason+"\n") {
			t.Fatalf("refusal text %q, span %+v", w.Body.String(), sp)
		}
	}
	target := func(host string) string { return "http://" + net.JoinHostPort(host, upPort) + "/" }
	check(p, http.MethodGet, target(allowedHost), otherHost, http.StatusNoContent, "")
	check(p, http.MethodGet, target(otherHost), allowedHost, http.StatusForbidden, ReasonHostNotAllowed)
	check(p, http.MethodConnect, net.JoinHostPort(otherHost, upPort), allowedHost, http.StatusForbidden, ReasonHostNotAllowed)
	check(p.Transparent(), http.MethodGet, "/", otherHost, http.StatusForbidden, ReasonHostNotAllowed)
	check(p, http.MethodGet, target("foreign.example.test"), "", http.StatusForbidden, ReasonOutOfZone)

	setAllowHosts(t, profileObj, []string{loopback, metadataIP})
	q.setProfile(profileObj)
	check(p, http.MethodGet, target(allowedHost), "", http.StatusForbidden, ReasonHostNotAllowed)
	p = &Proxy{Sink: sink, HTTPPorts: []string{upPort}, HelloTimeout: time.Second}
	configure(p)
	p.Zone = ""
	for _, addr := range []string{loopback, metadataIP} {
		check(p, http.MethodGet, target(addr), "", http.StatusForbidden, reasonAddress)
	}

	setAllowHosts(t, profileObj, []string{allowedHost})
	q.setProfile(profileObj)
	check(p, http.MethodGet, target(allowedHost), "", http.StatusForbidden, reasonAddress)

	client, proxy := net.Pipe()
	defer func() { _ = client.Close() }()
	go p.transparentTLS(t.Context(), proxy)
	if err := tls.Client(client, &tls.Config{ServerName: otherHost, MinVersion: tls.VersionTLS12}).Handshake(); err == nil {
		t.Fatal("the TLS handshake to a refused host passed")
	}
	if sp := sink.next(t); sp.Kind != KindTLS || sp.Result != ResultDenied || sp.Reason != ReasonHostNotAllowed {
		t.Fatalf("span %+v", sp)
	}
	if got := lookupCount.Load(); got != 1 {
		t.Fatalf("got %d name lookups, want 1", got)
	}
}
