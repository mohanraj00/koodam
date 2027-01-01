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
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// keyAge is the time in which a Source uses a public key again. After a restart of the relay, a
// call can have the old key for this time, and the relay refuses it.
const keyAge = 2 * time.Second

// Source reads the public key from the relay.
type Source struct {
	url    string
	client *http.Client

	mu   sync.Mutex
	key  PublicKey
	read time.Time
}

// NewSource makes a source for the relay at the base URL.
func NewSource(base string) *Source {
	return &Source{url: strings.TrimSuffix(base, "/") + KeyPath, client: &http.Client{Timeout: 2 * time.Second}}
}

// Seal seals the provider key with the current public key of the relay.
func (s *Source) Seal(ctx context.Context, provider, key string) (string, error) {
	public, err := s.public(ctx)
	if err != nil {
		return "", err
	}
	return public.Seal(provider, key, time.Now())
}

func (s *Source) public(ctx context.Context) (PublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.read.IsZero() && time.Since(s.read) < keyAge {
		return s.key, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return PublicKey{}, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return PublicKey{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	if err != nil {
		return PublicKey{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return PublicKey{}, errors.New("callerkey: the relay gave no public key")
	}
	key, err := ParsePublicKey(string(text))
	if err != nil {
		return PublicKey{}, err
	}
	s.key, s.read = key, time.Now()
	return key, nil
}
