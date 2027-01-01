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

package callerkey

import (
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type seen struct {
	path, query, body string
	header            http.Header
}

// relay starts a provider and a relay with one provider for each API type.
func relay(t *testing.T, answer http.HandlerFunc) (*Relay, *httptest.Server, *[]seen) {
	t.Helper()
	var calls []seen
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, seen{r.URL.Path, r.URL.RawQuery, string(body), r.Header})
		answer(w, r)
	}))
	t.Cleanup(provider.Close)
	providers, err := ParseProviders([]byte(`[{"name":"chat","api":"openai","url":"` + provider.URL + `/v1","allowHTTP":true},
		{"name":"other","api":"anthropic","url":"` + provider.URL + `","allowHTTP":true}]`))
	if err != nil {
		t.Fatal(err)
	}
	l, err := NewRelay(providers)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(l)
	t.Cleanup(server.Close)
	return l, server, &calls
}

func seal(t *testing.T, l *Relay, provider, key string, at time.Time) string {
	t.Helper()
	public, err := ParsePublicKey(l.key.Public())
	if err != nil {
		t.Fatal(err)
	}
	text, err := public.Seal(provider, key, at)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func post(t *testing.T, url string, sealed ...string) (int, string) {
	t.Helper()
	r, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"model":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer placeholder")
	r.Header.Set("Koodam-Tenant-Token", "tenant")
	r.Header.Set("Anthropic-Version", "2023-06-01")
	for _, s := range sealed {
		r.Header.Add(SealedHeader, s)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func ok(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "answer") }

func marker() string { return "marker-" + rand.Text() }

func TestRelaySendsTheKeyOfTheCaller(t *testing.T) {
	l, server, calls := relay(t, ok)
	for _, c := range []struct{ provider, path, want, header, prefix string }{
		{"chat", "/chat/completions", "/v1/chat/completions", "Authorization", "Bearer "},
		{"other", "/v1/messages", "/v1/messages", "X-Api-Key", ""},
	} {
		key := marker()
		status, body := post(t, server.URL+ProviderPath+c.provider+c.path+"?beta=true", seal(t, l, c.provider, key, time.Now()))
		if status != http.StatusOK || body != "answer" {
			t.Fatalf("%s: status %d, body %q", c.provider, status, body)
		}
		got := (*calls)[len(*calls)-1]
		if got.path != c.want || got.query != "beta=true" || got.body != `{"model":"x"}` {
			t.Errorf("%s: the provider got %s?%s with %s", c.provider, got.path, got.query, got.body)
		}
		if got.header.Get(c.header) != c.prefix+key {
			t.Errorf("%s: the provider did not get the key of the caller", c.provider)
		}
		if c.header != "Authorization" && got.header.Get("Authorization") != "" {
			t.Errorf("%s: the provider got the placeholder of the gateway", c.provider)
		}
		if got.header.Get("Anthropic-Version") == "" {
			t.Errorf("%s: the version header did not go to the provider", c.provider)
		}
		for _, name := range []string{SealedHeader, "Koodam-Tenant-Token"} {
			if got.header.Get(name) != "" {
				t.Errorf("%s: the header %s went to the provider", c.provider, name)
			}
		}
	}
}

func TestRelayRefusesASealedKey(t *testing.T) {
	l, server, calls := relay(t, ok)
	now, chat := time.Now(), server.URL+ProviderPath+"chat/chat/completions"
	strange, err := NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	good := func() string { return seal(t, l, "chat", marker(), now) }
	used := good()
	if status, _ := post(t, chat, used); status != http.StatusOK {
		t.Fatalf("the first use has the status %d", status)
	}
	changed := []byte(good())
	changed[60] ^= 1
	for name, values := range map[string][]string{
		"no value":           nil,
		"2 values":           {good(), good()},
		"used":               {used},
		"old":                {seal(t, l, "chat", marker(), now.Add(-2*SealedLife))},
		"too long a life":    {seal(t, l, "chat", marker(), now.Add(3*SealedLife))},
		"different provider": {seal(t, l, "other", marker(), now)},
		"different relay":    {seal(t, &Relay{key: strange}, "chat", marker(), now)},
		"changed":            {string(changed)},
		"not sealed":         {marker()},
	} {
		status, body := post(t, chat, values...)
		if status != http.StatusBadRequest || !strings.Contains(body, ReasonSealRefused) {
			t.Errorf("%s: status %d, body %s", name, status, body)
		}
	}
	if len(*calls) != 1 {
		t.Errorf("the provider got %d calls, want 1", len(*calls))
	}
}

func TestRelayHidesTheProviderError(t *testing.T) {
	var status int
	l, server, calls := relay(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "incorrect key: "+r.Header.Get("Authorization"))
	})
	for code, reason := range map[int]string{
		401: ReasonProviderRefused, 403: ReasonProviderRefused, 402: ReasonProviderLimited, 429: ReasonProviderLimited,
		307: ReasonProviderFailed, 400: ReasonProviderFailed, 500: ReasonProviderFailed,
	} {
		status = code
		key, before := marker(), len(*calls)
		got, body := post(t, server.URL+ProviderPath+"chat/responses", seal(t, l, "chat", key, time.Now()))
		if got != http.StatusBadRequest || !strings.Contains(body, reason) {
			t.Errorf("provider status %d: status %d, body %s", code, got, body)
		}
		if strings.Contains(body, key) || strings.Contains(body, "incorrect") {
			t.Errorf("provider status %d: the answer has the text of the provider", code)
		}
		if len(*calls) != before+1 {
			t.Errorf("provider status %d: the provider got %d calls, want 1", code, len(*calls)-before)
		}
	}
}

func TestRelayStreams(t *testing.T) {
	next := make(chan struct{})
	l, server, _ := relay(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "first")
		w.(http.Flusher).Flush()
		<-next
		_, _ = io.WriteString(w, "second")
	})
	r, _ := http.NewRequest(http.MethodPost, server.URL+ProviderPath+"chat/responses", nil)
	r.Header.Set(SealedHeader, seal(t, l, "chat", marker(), time.Now()))
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		close(next)
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	first := make([]byte, 5)
	_, err = io.ReadFull(resp.Body, first)
	close(next)
	if err != nil || string(first) != "first" {
		t.Fatalf("the first part is %q, %v", first, err)
	}
	if rest, err := io.ReadAll(resp.Body); err != nil || string(rest) != "second" {
		t.Fatalf("the second part is %q, %v", rest, err)
	}
}

func TestRelayPaths(t *testing.T) {
	l, server, calls := relay(t, ok)
	for _, path := range []string{"nothing/x", "chat/%2e%2e/admin", "chat/a%2Fb", ""} {
		if status, _ := post(t, server.URL+ProviderPath+path, seal(t, l, "chat", marker(), time.Now())); status != http.StatusNotFound {
			t.Errorf("%q: status %d", path, status)
		}
	}
	if len(*calls) != 0 {
		t.Errorf("the provider got %d calls", len(*calls))
	}
}

func TestRelayUsedKeysHaveALimit(t *testing.T) {
	l, _, _ := relay(t, ok)
	now := time.Now()
	for i := range maxUsed {
		l.used[[32]byte{byte(i), byte(i >> 8), byte(i >> 16)}] = now.Add(SealedLife)
	}
	take := func() bool {
		_, ok := l.take(l.providers["chat"], []string{seal(t, l, "chat", marker(), l.now())})
		return ok
	}
	if take() {
		t.Error("the relay accepted a key that it cannot record")
	}
	l.now = func() time.Time { return now.Add(2 * SealedLife) }
	if !take() || len(l.used) != 1 {
		t.Errorf("the relay kept %d old records", len(l.used))
	}
}

func TestParseProviders(t *testing.T) {
	for name, text := range map[string]string{
		"not a list": `{}`,
		"http":       `[{"name":"a","api":"openai","url":"http://x"}]`,
		"user":       `[{"name":"a","api":"openai","url":"https://u:p@x"}]`,
		"query":      `[{"name":"a","api":"openai","url":"https://x?a=b"}]`,
		"API":        `[{"name":"a","api":"x","url":"https://x"}]`,
		"name":       `[{"name":"a/b","api":"openai","url":"https://x"}]`,
		"2 times":    `[{"name":"a","api":"openai","url":"https://x"},{"name":"a","api":"openai","url":"https://y"}]`,
	} {
		if _, err := ParseProviders([]byte(text)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestSealLimits(t *testing.T) {
	private, err := NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	public, err := ParsePublicKey(private.Public())
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"", strings.Repeat("k", MaxKeyBytes+1)} {
		if _, err := public.Seal("chat", key, time.Now()); err == nil {
			t.Errorf("a key of %d bytes gives no error", len(key))
		}
	}
	for _, text := range []string{"", "%", "AAAA"} {
		if _, err := ParsePublicKey(text); err == nil {
			t.Errorf("the public key %q gives no error", text)
		}
	}
}

func TestSourceFollowsARestartOfTheRelay(t *testing.T) {
	l, server, _ := relay(t, ok)
	s := NewSource(server.URL + "/")
	open := func() error {
		text, err := s.Seal(t.Context(), "chat", "marker-key")
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = l.key.open("chat", text, time.Now())
		return err
	}
	if err := open(); err != nil {
		t.Fatal(err)
	}
	next, err := NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	l.key = next
	if open() == nil {
		t.Error("the source did not use its key again")
	}
	s.read = s.read.Add(-keyAge)
	if err := open(); err != nil {
		t.Errorf("the source did not read the new key: %v", err)
	}
	server.Close()
	s.read = time.Time{}
	if _, err := s.Seal(t.Context(), "chat", "marker-key"); err == nil || strings.Contains(err.Error(), "marker-key") {
		t.Errorf("with no relay, the error is %v", err)
	}
}
