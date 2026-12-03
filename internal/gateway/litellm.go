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

package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// LiteLLM is a Gateway for the LiteLLM proxy (tested with v1.104.2).
// The key value goes only in POST bodies. GET URLs use the SHA-256 hash of the key,
// which LiteLLM accepts, so the key is not in access logs.
type LiteLLM struct {
	BaseURL   string
	MasterKey string
	HTTP      *http.Client

	// Retries is the count of tries again after a connection error. HTTP errors are not retried.
	Retries    int
	RetryDelay time.Duration
	// SpendPoll, SpendSettle and SpendWait control the wait for a stable spend.
	// LiteLLM writes the spend in batches, so the first reads can be low or 0.
	// The spend is stable when it does not change for SpendSettle. SpendSettle must be
	// longer than proxy_batch_write_at on the gateway. SpendWait is the maximum wait.
	SpendPoll   time.Duration
	SpendSettle time.Duration
	SpendWait   time.Duration
}

// NewLiteLLM returns a client with the defaults from the stage 2 spike.
func NewLiteLLM(baseURL, masterKey string) *LiteLLM {
	return &LiteLLM{
		BaseURL: strings.TrimRight(baseURL, "/"), MasterKey: masterKey,
		// Do not follow redirects: a 307 or 308 sends the POST body with the key to the new URL.
		HTTP: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		Retries: 4, RetryDelay: 2 * time.Second,
		SpendPoll: 3 * time.Second, SpendSettle: 12 * time.Second, SpendWait: 40 * time.Second,
	}
}

// HTTPError is a response with a status other than 2xx. Body has the key value removed.
type HTTPError struct {
	Path   string
	Status int
	Body   string
	// keyNotFound is true if the full body is the LiteLLM error for a missing key.
	keyNotFound bool
	// customerNotFound is true if the full body is the LiteLLM error for a missing customer.
	customerNotFound bool
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("litellm %s: HTTP %d: %s", e.Path, e.Status, e.Body)
}

// HashKey returns the SHA-256 hash of a key value. LiteLLM accepts the hash to find, block and
// count a key, but it refuses the hash for model calls.
func HashKey(value string) string {
	h := sha256.Sum256([]byte(value))
	return hex.EncodeToString(h[:])
}

// hashOf returns the hash of a key value. A hash stays the same.
func hashOf(key string) string {
	if strings.HasPrefix(key, "sk-") {
		return HashKey(key)
	}
	return key
}

// do sends one request. secret and the master key are removed from any error text.
func (l *LiteLLM) do(ctx context.Context, method, path string, body any, secret string, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	redact := func(s string) string {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[key]")
		}
		if l.MasterKey != "" {
			s = strings.ReplaceAll(s, l.MasterKey, "[master key]")
		}
		return s
	}
	var lastErr error
	for try := 0; try <= l.Retries; try++ {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(l.RetryDelay * time.Duration(try)):
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, l.BaseURL+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+l.MasterKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := l.HTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = errors.New(redact(err.Error()))
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		_ = resp.Body.Close()
		if err != nil {
			lastErr = errors.New(redact(err.Error()))
			continue
		}
		if resp.StatusCode/100 != 2 {
			b := redact(string(data))
			if len(b) > 300 {
				b = b[:300]
			}
			return &HTTPError{Path: strings.SplitN(path, "?", 2)[0], Status: resp.StatusCode, Body: b,
				keyNotFound:      resp.StatusCode == http.StatusNotFound && isKeyNotFound(data),
				customerNotFound: resp.StatusCode == http.StatusNotFound && isCustomerNotFound(data)}
		}
		if out != nil {
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("litellm %s: decode: %w", strings.SplitN(path, "?", 2)[0], err)
			}
		}
		return nil
	}
	return fmt.Errorf("litellm %s: %w", strings.SplitN(path, "?", 2)[0], lastErr)
}

// keyField is the name of the key field in LiteLLM requests and errors.
const keyField = "key"

func (l *LiteLLM) exists(ctx context.Context, key string) (bool, error) {
	var ki keyInfo
	err := l.do(ctx, http.MethodGet, "/key/info?key="+url.QueryEscape(hashOf(key)), nil, key, &ki)
	if keyMissing(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// LiteLLM gives a deleted key from its archive with the status "deleted".
	return ki.Info.Status != "deleted", nil
}

// keyMissing is true only for the LiteLLM error for a missing key: HTTP 404 with
// error.type "not_found_error" and error.param "key". A wrong route or a proxy in front
// of LiteLLM can give a different 404. That is not proof that the key is missing, so a
// revoke fails closed.
func keyMissing(err error) bool {
	he, ok := errors.AsType[*HTTPError](err)
	return ok && he.keyNotFound
}

// isKeyNotFound reads the full body, before do cuts it for the error message.
func isKeyNotFound(data []byte) bool {
	var body struct {
		Error *struct {
			Type  string `json:"type"`
			Param string `json:"param"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &body) != nil || body.Error == nil {
		return false
	}
	return body.Error.Type == "not_found_error" && body.Error.Param == keyField
}

// CreateKey implements Gateway.
func (l *LiteLLM) CreateKey(ctx context.Context, s KeySpec) error {
	if s.Value == "" || s.Model == "" || s.TTL < time.Second {
		return errors.New("litellm: key value, model and a TTL of 1s or more are required")
	}
	md := map[string]any{"koodam": true}
	for k, v := range s.Metadata {
		md[k] = v
	}
	body := keyBody(s)
	body["key_alias"], body["metadata"] = s.Alias, md
	err := l.do(ctx, http.MethodPost, "/key/generate", body, s.Value, nil)
	if err == nil {
		return nil
	}
	// A retry after a crash: the key can already exist.
	if _, ok := errors.AsType[*HTTPError](err); ok {
		if ok, e := l.exists(ctx, s.Value); e == nil && ok {
			return nil
		}
	}
	return err
}

// keyBody has the fields that CreateKey and RenewKey both send.
func keyBody(s KeySpec) map[string]any {
	models := []string{s.Model}
	for _, m := range s.Models {
		if m != "" && !slices.Contains(models, m) {
			models = append(models, m)
		}
	}
	body := map[string]any{keyField: s.Value, "models": models, "max_budget": s.Budget,
		"duration": fmt.Sprintf("%ds", int64(s.TTL/time.Second))}
	if s.BudgetPeriod > 0 {
		body["budget_duration"] = fmt.Sprintf("%ds", int64(s.BudgetPeriod/time.Second))
	}
	return body
}

// RenewKey implements Gateway. LiteLLM sets the end of the key to the duration from now.
func (l *LiteLLM) RenewKey(ctx context.Context, s KeySpec) error {
	if s.Value == "" || s.Model == "" || s.TTL < time.Second {
		return errors.New("litellm: key value, model and a TTL of 1s or more are required")
	}
	return l.update(ctx, s.Value, keyBody(s))
}

// SetKeyModels implements Gateway.
func (l *LiteLLM) SetKeyModels(ctx context.Context, key string, models []string) error {
	if key == "" || len(models) == 0 || slices.Contains(models, "") {
		return errors.New("litellm: key value and one model or more are required")
	}
	return l.update(ctx, key, map[string]any{keyField: key, "models": models})
}

// KeyModels implements Gateway.
func (l *LiteLLM) KeyModels(ctx context.Context, key string) ([]string, error) {
	var ki keyInfo
	err := l.do(ctx, http.MethodGet, "/key/info?key="+url.QueryEscape(hashOf(key)), nil, key, &ki)
	if keyMissing(err) || (err == nil && ki.Info.Status == "deleted") {
		return nil, ErrKeyNotFound
	}
	if err != nil {
		return nil, err
	}
	return ki.Info.Models, nil
}

// update sends body to /key/update. LiteLLM changes only the fields of the body.
func (l *LiteLLM) update(ctx context.Context, key string, body map[string]any) error {
	err := l.do(ctx, http.MethodPost, "/key/update", body, key, nil)
	if he, ok := errors.AsType[*HTTPError](err); ok &&
		(he.Status == http.StatusBadRequest || he.Status == http.StatusNotFound) {
		// LiteLLM gives 400 or 404 for a missing key, and the error body is not stable. Ask
		// /key/info only for these codes. A 401, a 429 or a 5xx is not proof of a missing key.
		if found, e := l.exists(ctx, key); e == nil && !found {
			return fmt.Errorf("%w: %w", ErrKeyNotFound, err)
		}
	}
	return err
}

// BlockKey implements Gateway.
func (l *LiteLLM) BlockKey(ctx context.Context, key string) error {
	err := l.do(ctx, http.MethodPost, "/key/block", map[string]string{keyField: hashOf(key)}, key, nil)
	if keyMissing(err) {
		// Success only if /key/info also says that the key is not there.
		found, e := l.exists(ctx, key)
		if e != nil {
			return e
		}
		if found {
			return err
		}
		return nil
	}
	return err
}

type keyInfo struct {
	Info struct {
		Status  string   `json:"status"`
		Spend   *float64 `json:"spend"`
		Blocked *bool    `json:"blocked"`
		Models  []string `json:"models"`
	} `json:"info"`
}

type spendLog struct {
	Status           string  `json:"status"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	Spend            float64 `json:"spend"`
	// ModelGroup is the model name of the call, as the key permits it. Model is the name that
	// the gateway sends to the provider.
	ModelGroup string `json:"model_group"`
	Model      string `json:"model"`
}

// Usage implements Gateway.
func (l *LiteLLM) Usage(ctx context.Context, key string) (Usage, error) {
	q := url.QueryEscape(hashOf(key))
	var last *float64
	blocked := false
	var models []string
	// need is the count of equal reads after the first read that cover SpendSettle.
	need := max(1, int((l.SpendSettle+l.SpendPoll-1)/max(l.SpendPoll, 1)))
	stable, settled := 0, true
	deadline := time.Now().Add(l.SpendWait)
	for {
		var ki keyInfo
		err := l.do(ctx, http.MethodGet, "/key/info?key="+q, nil, key, &ki)
		if keyMissing(err) {
			return Usage{}, fmt.Errorf("%w: %w", ErrKeyNotFound, err)
		}
		if err != nil {
			return Usage{}, err
		}
		blocked = ki.Info.Blocked != nil && *ki.Info.Blocked
		models = ki.Info.Models
		s := ki.Info.Spend
		if s != nil && last != nil && *s == *last {
			stable++
		} else {
			stable = 0
		}
		last = s
		if stable >= need {
			break
		}
		if time.Now().After(deadline) {
			settled = false
			break
		}
		select {
		case <-ctx.Done():
			return Usage{}, ctx.Err()
		case <-time.After(l.SpendPoll):
		}
	}
	var logs []spendLog
	if err := l.do(ctx, http.MethodGet, "/spend/logs?api_key="+q, nil, key, &logs); err != nil {
		return Usage{}, err
	}
	u := Usage{Blocked: blocked}
	if last != nil {
		u.Spend = *last
	}
	byModel := make(map[string]*ModelUsage, len(models))
	for _, m := range models {
		byModel[m] = &ModelUsage{Model: m}
	}
	for _, x := range logs {
		name := x.ModelGroup
		if name == "" {
			name = x.Model
		}
		// m is nil for a model that the key does not permit.
		m := byModel[name]
		if x.Status != "success" {
			u.FailedCalls++
			if m != nil {
				m.FailedCalls++
			}
			continue
		}
		u.Calls++
		u.InputTokens += x.PromptTokens
		u.OutputTokens += x.CompletionTokens
		if m != nil {
			m.Calls++
			m.Spend += x.Spend
			m.InputTokens += x.PromptTokens
			m.OutputTokens += x.CompletionTokens
		}
	}
	for _, name := range models {
		if m := byModel[name]; m.Calls+m.FailedCalls > 0 {
			u.Models = append(u.Models, *m)
			m.Calls, m.FailedCalls = 0, 0 // A name that is in the key list 2 times gets one item.
		}
	}
	if !settled {
		return u, ErrSpendNotSettled
	}
	return u, nil
}
