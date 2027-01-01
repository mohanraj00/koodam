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
	"net/http"
	"slices"
	"strings"

	"github.com/mohanraj00/koodam/internal/callerkey"
)

// The typed reasons of a model call that the proxy refuses because of the provider key of a caller.
const (
	// ReasonCallerKeyNotAllowed tells that the install, the pod or the path cannot use such a key.
	ReasonCallerKeyNotAllowed = "CallerKeyNotAllowed"
	// ReasonCallerKeyInvalid tells that the header does not have one provider name and one key.
	ReasonCallerKeyInvalid = "CallerKeyInvalid"
	// ReasonCallerKeyRelayDown tells that the proxy cannot get the public key of the relay.
	ReasonCallerKeyRelayDown = "CallerKeyRelayDown"
)

// keySourceCaller is the KeySource of a model call with the provider key of a caller.
const keySourceCaller = "caller"

// callerKeyPaths are the gateway paths on which the gateway hook selects the relay. On a
// different path, for example a pass-through path, the gateway would use the key of the operator.
var callerKeyPaths = []string{"/v1/chat/completions", "/v1/responses", "/v1/embeddings", "/v1/messages"}

// callerKey seals the provider key of a caller, if the model call has one. A refusal returns
// false. The error of the seal is not in the span, and no reason has data of the key.
func (p *Proxy) callerKey(w http.ResponseWriter, r *http.Request, sp *Span) (sealed, provider string, ok bool) {
	values := r.Header.Values(callerkey.Header)
	if len(values) == 0 {
		return "", "", true
	}
	refuse := func(reason string) (string, string, bool) {
		w.Header().Set(ReasonHeader, reason)
		p.deny(w, sp, reason)
		return "", "", false
	}
	path := strings.TrimPrefix(r.URL.Path, strings.TrimSuffix(LLMPrefix, "/"))
	if p.SealKey == nil || sp.App == "" || r.Method != http.MethodPost || !slices.Contains(callerKeyPaths, path) {
		return refuse(ReasonCallerKeyNotAllowed)
	}
	if len(values) != 1 {
		return refuse(ReasonCallerKeyInvalid)
	}
	provider, key, ok := callerkey.ParseHeader(values[0])
	if !ok {
		return refuse(ReasonCallerKeyInvalid)
	}
	sealed, err := p.SealKey(r.Context(), provider, key)
	if err != nil {
		return refuse(ReasonCallerKeyRelayDown)
	}
	sp.KeySource, sp.KeyProvider = keySourceCaller, provider
	return sealed, provider, true
}

// setCallerKey removes the key and each header that the pod can use in its place. Then it sets
// the sealed key, if there is one. Call it after ReverseProxy removed the hop-by-hop headers.
func setCallerKey(h http.Header, sealed, provider string) {
	for _, name := range []string{callerkey.Header, callerkey.SealedHeader, callerkey.ProviderHeader} {
		h.Del(name)
	}
	if sealed != "" {
		h.Set(callerkey.SealedHeader, sealed)
		h.Set(callerkey.ProviderHeader, provider)
	}
}
