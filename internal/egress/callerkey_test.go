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
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/mohanraj00/koodam/internal/callerkey"
)

const (
	testSealed   = "sealed-value"
	testProvider = "openai"
	keyChatPath  = "/llm/v1/chat/completions"
)

// callerKeyProxy gives a function that makes one model call of an App pod, and the calls that
// the gateway got.
func callerKeyProxy(t *testing.T, change func(*Proxy)) (call func(method, path string, h http.Header) (*http.Response, Span), calls *[]http.Header) {
	t.Helper()
	sink := make(chanSink, 1)
	p := &Proxy{Gateway: &url.URL{Scheme: "https", Host: "gateway.example"}, Sink: sink,
		Identify: func(_ *http.Request, sp *Span) error {
			sp.Namespace, sp.App, sp.AppVersion = tenantNS, appName, appV1
			return nil
		},
		SealKey: func(_ context.Context, provider, key string) (string, error) {
			if provider != testProvider || !strings.HasPrefix(key, "marker-") {
				t.Errorf("the seal got the provider %q and a key of %d bytes", provider, len(key))
			}
			return testSealed, nil
		}}
	if change != nil {
		change(p)
	}
	p.init()
	calls = &[]http.Header{}
	p.toGateway = modelTransport(func(r *http.Request) (*http.Response, error) {
		*calls = append(*calls, r.Header.Clone())
		return httptest.NewRecorder().Result(), nil
	})
	return func(method, path string, h http.Header) (*http.Response, Span) {
		r := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		r.Header = h
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return w.Result(), sink.next(t)
	}, calls
}

func TestCallerKeyIsSealedBeforeTheGateway(t *testing.T) {
	call, calls := callerKeyProxy(t, nil)
	key := "marker-" + rand.Text()
	// The pod cannot give its own sealed value, and a Connection header cannot remove the header
	// of the proxy.
	header := http.Header{
		callerkey.Header: {testProvider + " " + key}, callerkey.SealedHeader: {"of-the-pod"}, callerkey.ProviderHeader: {"other"}}
	header.Set("Connection", callerkey.SealedHeader+", "+callerkey.ProviderHeader)
	resp, sp := call(http.MethodPost, keyChatPath, header)
	if resp.StatusCode != http.StatusOK || len(*calls) != 1 {
		t.Fatalf("status %d, %d gateway calls", resp.StatusCode, len(*calls))
	}
	got := (*calls)[0]
	if v := got.Values(callerkey.SealedHeader); len(v) != 1 || v[0] != testSealed {
		t.Errorf("the sealed header is %q", v)
	}
	if v := got.Values(callerkey.ProviderHeader); len(v) != 1 || v[0] != testProvider {
		t.Errorf("the provider header is %q", v)
	}
	if sp.KeySource != keySourceCaller || sp.KeyProvider != testProvider {
		t.Errorf("the span has the key source %q and the provider %q", sp.KeySource, sp.KeyProvider)
	}
	line, _ := json.Marshal(sp)
	for name, values := range got {
		line = append(line, name+strings.Join(values, " ")...)
	}
	if strings.Contains(string(line), key) {
		t.Error("the span or the gateway call has the key")
	}
}

func TestCallWithNoCallerKey(t *testing.T) {
	call, calls := callerKeyProxy(t, nil)
	_, sp := call(http.MethodPost, keyChatPath, http.Header{
		callerkey.SealedHeader: {"of-the-pod"}, callerkey.ProviderHeader: {testProvider}})
	if len(*calls) != 1 || sp.KeySource != "" {
		t.Fatalf("%d gateway calls, key source %q", len(*calls), sp.KeySource)
	}
	if got := (*calls)[0]; got.Get(callerkey.SealedHeader) != "" || got.Get(callerkey.ProviderHeader) != "" {
		t.Error("the gateway got a sealed value of the pod")
	}
}

func TestCallerKeyRefusals(t *testing.T) {
	const chat = keyChatPath
	key := "marker-" + rand.Text()
	good := []string{testProvider + " " + key}
	agent := func(p *Proxy) {
		p.Identify = func(_ *http.Request, sp *Span) error { sp.Namespace, sp.Agent = tenantNS, "a1"; return nil }
	}
	for name, c := range map[string]struct {
		change       func(*Proxy)
		method, path string
		values       []string
		reason       string
	}{
		"off":          {func(p *Proxy) { p.SealKey = nil }, http.MethodPost, chat, good, ReasonCallerKeyNotAllowed},
		"agent pod":    {agent, http.MethodPost, chat, good, ReasonCallerKeyNotAllowed},
		"pass-through": {nil, http.MethodPost, "/llm/openai/v1/chat/completions", good, ReasonCallerKeyNotAllowed},
		"websocket":    {nil, http.MethodGet, chat, good, ReasonCallerKeyNotAllowed},
		"2 values":     {nil, http.MethodPost, chat, []string{good[0], good[0]}, ReasonCallerKeyInvalid},
		"no provider":  {nil, http.MethodPost, chat, []string{key}, ReasonCallerKeyInvalid},
		"no key":       {nil, http.MethodPost, chat, []string{testProvider + " "}, ReasonCallerKeyInvalid},
		"no value":     {nil, http.MethodPost, chat, []string{""}, ReasonCallerKeyInvalid},
		"space in key": {nil, http.MethodPost, chat, []string{good[0] + " x"}, ReasonCallerKeyInvalid},
		"too long":     {nil, http.MethodPost, chat, []string{good[0] + strings.Repeat("k", callerkey.MaxKeyBytes)}, ReasonCallerKeyInvalid},
		"relay down": {func(p *Proxy) {
			p.SealKey = func(_ context.Context, _, key string) (string, error) { return "", errors.New(key) }
		}, http.MethodPost, chat, good, ReasonCallerKeyRelayDown},
	} {
		call, calls := callerKeyProxy(t, c.change)
		resp, sp := call(c.method, c.path, http.Header{callerkey.Header: c.values})
		if resp.StatusCode != http.StatusForbidden || resp.Header.Get(ReasonHeader) != c.reason || sp.Reason != c.reason {
			t.Errorf("%s: status %d, reason %q, span reason %q", name, resp.StatusCode, resp.Header.Get(ReasonHeader), sp.Reason)
		}
		if len(*calls) != 0 {
			t.Errorf("%s: the gateway got the call", name)
		}
		if line, _ := json.Marshal(sp); strings.Contains(string(line), key) {
			t.Errorf("%s: the span has the key", name)
		}
	}
}
