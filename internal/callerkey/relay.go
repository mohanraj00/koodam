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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// The reasons of the relay.
const (
	ReasonSealRefused     = "CallerKeySealRefused"
	ReasonProviderRefused = "CallerKeyProviderRefused"
	ReasonProviderLimited = "CallerKeyProviderLimited"
	ReasonProviderFailed  = "CallerKeyProviderFailed"
)

// The API types of a provider. The type selects the header that has the key.
const (
	APIOpenAI    = "openai"
	APIAnthropic = "anthropic"
)

const (
	// KeyPath gives the public key of the relay.
	KeyPath = "/public-key"
	// ProviderPath is the start of the path of each provider. The name of the provider is after it.
	ProviderPath = "/providers/"

	// maxUsed limits the memory for the sealed keys that the relay accepted.
	maxUsed = 100_000
)

// passHeaders are the only request headers that go to the provider. A different header can have a
// gateway key, a tenant token or the sealed key.
var passHeaders = []string{"Accept", "Content-Type", "Anthropic-Version", "Anthropic-Beta", "Openai-Beta"}

// Provider is one model provider that accepts the key of a caller.
type Provider struct {
	// Name is the name that the App gives with the key. A name has one URL, so a key for the name
	// goes to this URL only.
	Name string `json:"name"`
	// API is openai or anthropic.
	API string `json:"api"`
	// URL is the base URL of the provider. The path of the gateway request goes after it.
	URL string `json:"url"`
	// AllowHTTP permits a URL with no TLS.
	AllowHTTP bool `json:"allowHTTP,omitempty"`

	base *url.URL
}

// ParseProviders reads the JSON list of the providers.
func ParseProviders(data []byte) (map[string]Provider, error) {
	var list []Provider
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, errors.New("callerkey: the providers are not a JSON list")
	}
	providers := map[string]Provider{}
	for i, p := range list {
		if !providerName.MatchString(p.Name) {
			return nil, fmt.Errorf("callerkey: provider %d has a name that is not correct", i)
		}
		if _, ok := providers[p.Name]; ok {
			return nil, fmt.Errorf("callerkey: the provider %s occurs 2 times", p.Name)
		}
		if p.API != APIOpenAI && p.API != APIAnthropic {
			return nil, fmt.Errorf("callerkey: the provider %s must have the API openai or anthropic", p.Name)
		}
		base, err := url.Parse(p.URL)
		if err != nil || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" ||
			base.Scheme != "https" && (base.Scheme != "http" || !p.AllowHTTP) {
			return nil, fmt.Errorf("callerkey: the provider %s must have an https URL", p.Name)
		}
		p.base = base
		providers[p.Name] = p
	}
	return providers, nil
}

// Relay opens the sealed key of a model call and sends the call to the provider.
type Relay struct {
	providers map[string]Provider
	key       PrivateKey
	client    *http.Client
	now       func() time.Time

	mu   sync.Mutex
	used map[[sha256.Size]byte]time.Time
}

// NewRelay makes a relay with a new private key. The key is only in the memory of the process.
func NewRelay(providers map[string]Provider) (*Relay, error) {
	key, err := NewPrivateKey()
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 10 * time.Minute
	return &Relay{providers: providers, key: key, now: time.Now, used: map[[sha256.Size]byte]time.Time{},
		client: &http.Client{
			Transport: transport,
			// A redirect can send the key to a different host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}, nil
}

// ServeHTTP implements http.Handler. It writes no log, because a line can have data of a caller.
func (l *Relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/healthz":
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && r.URL.Path == KeyPath:
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, l.key.Public())
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, ProviderPath):
		l.forward(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (l *Relay) forward(w http.ResponseWriter, r *http.Request) {
	name, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, ProviderPath), "/")
	provider, ok := l.providers[name]
	// The path must stay below the base URL of the provider.
	if !ok || strings.Contains(path, "..") || r.URL.RawPath != "" {
		http.NotFound(w, r)
		return
	}
	key, ok := l.take(provider, r.Header.Values(SealedHeader))
	if !ok {
		refuse(w, ReasonSealRefused)
		return
	}
	target := provider.base.JoinPath(path)
	target.RawQuery = r.URL.RawQuery
	out, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target.String(), r.Body)
	if err != nil {
		refuse(w, ReasonProviderFailed)
		return
	}
	out.ContentLength = r.ContentLength
	for _, name := range passHeaders {
		if v := r.Header.Values(name); len(v) > 0 {
			out.Header[name] = v
		}
	}
	if provider.API == APIAnthropic {
		out.Header.Set("X-Api-Key", key)
	} else {
		out.Header.Set("Authorization", "Bearer "+key)
	}
	answer, err := l.client.Do(out)
	if err != nil {
		refuse(w, ReasonProviderFailed)
		return
	}
	defer func() { _ = answer.Body.Close() }()
	if reason := providerReason(answer.StatusCode); reason != "" {
		refuse(w, reason)
		return
	}
	w.Header().Set("Content-Type", answer.Header.Get("Content-Type"))
	w.WriteHeader(answer.StatusCode)
	stream(w, answer.Body)
}

// take opens the sealed key. It accepts each value one time.
func (l *Relay) take(provider Provider, values []string) (string, bool) {
	if len(values) != 1 {
		return "", false
	}
	now := l.now()
	key, end, err := l.key.open(provider.Name, values[0], now)
	if err != nil {
		return "", false
	}
	id := sha256.Sum256([]byte(values[0]))
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.used[id]; ok {
		return "", false
	}
	if len(l.used) >= maxUsed {
		for old, t := range l.used {
			if !now.Before(t) {
				delete(l.used, old)
			}
		}
		// Without a record of the value, a second use is possible. Thus refuse the call.
		if len(l.used) >= maxUsed {
			return "", false
		}
	}
	l.used[id] = end
	return key, true
}

func providerReason(status int) string {
	switch {
	case status >= 200 && status < 300:
		return ""
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return ReasonProviderRefused
	case status == http.StatusTooManyRequests || status == http.StatusPaymentRequired:
		return ReasonProviderLimited
	}
	return ReasonProviderFailed
}

// refuse gives each refusal as HTTP 400. With a status such as 401 or 429, the gateway stops the
// route for all callers for a time. The text of the provider can have a part of the key, so the
// answer has only the reason.
func refuse(w http.ResponseWriter, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
		"message": reason, "type": "invalid_request_error", "code": reason}})
}

// stream sends each part of the answer when it arrives.
func stream(w http.ResponseWriter, body io.Reader) {
	flush := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = flush.Flush()
		}
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			// Stop the connection, so that the gateway does not read a complete answer.
			panic(http.ErrAbortHandler)
		}
	}
}
