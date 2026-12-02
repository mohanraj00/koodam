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
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The status values of a spend log.
const (
	logSuccess = "success"
	logFailure = "failure"
)

// fake is a small LiteLLM: keys by hash, a spend that settles after some reads, and call logs.
type fake struct {
	mu       sync.Mutex
	keys     map[string]map[string]any // hash -> generate body
	blocked  map[string]bool
	spend    []float64 // values returned by successive /key/info reads
	reads    int
	logs     []spendLog
	rawInURL bool
	echoKey  bool
	// routeBody, if set, makes /key/block and /key/info return this 404 body, as a
	// wrong route or a proxy in front of LiteLLM can.
	routeBody string
	// deleted holds the hashes that /key/info gives from the archive of deleted keys.
	deleted map[string]bool
	// blockNotFound makes /key/block return 404 for all keys.
	blockNotFound bool
	// echoMaster makes each response an error that contains the Authorization header.
	echoMaster bool
	// updateStatus, if set, makes /key/update return this status and updateBody.
	updateStatus int
	updateBody   string
	// infoCalls is the count of /key/info requests.
	infoCalls int
}

const testModel = "local-agent"

// routeNotFound is the 404 body of a wrong route.
const routeNotFound = `{"detail":"Not Found"}`

// notFoundBody is the LiteLLM v1.104.2 body for a missing key. The long message
// makes it longer than the 300 bytes that an error message keeps.
var notFoundBody = `{"error":{"message":"Key not found.` + strings.Repeat(" More detail.", 30) +
	`","type":"not_found_error","param":"key","code":"404"}}`

func newFake() *fake {
	return &fake{keys: map[string]map[string]any{}, blocked: map[string]bool{}, deleted: map[string]bool{}}
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer master" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if f.echoMaster {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"bad token ` + r.Header.Get("Authorization") + `"}`))
		return
	}
	if strings.Contains(r.URL.RawQuery, "sk-kd-") {
		f.rawInURL = true
	}
	switch r.URL.Path {
	case "/key/generate":
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		h := HashKey(b["key"].(string))
		if _, ok := f.keys[h]; ok || f.echoKey {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"duplicate key ` + b["key"].(string) + `"}`))
			return
		}
		f.keys[h] = b
		_, _ = w.Write([]byte(`{}`))
	case "/key/update":
		if f.updateStatus != 0 {
			w.WriteHeader(f.updateStatus)
			_, _ = w.Write([]byte(f.updateBody))
			return
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		k, ok := b["key"].(string)
		if !ok {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		h := HashKey(k)
		if _, ok := f.keys[h]; !ok {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"no key ` + k + `"}`))
			return
		}
		maps.Copy(f.keys[h], b)
		_, _ = w.Write([]byte(`{}`))
	case "/key/block":
		if f.routeBody != "" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(f.routeBody))
			return
		}
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		h := hashOf(b["key"])
		if _, ok := f.keys[h]; !ok || f.blockNotFound {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(notFoundBody))
			return
		}
		f.blocked[h] = true
		_, _ = w.Write([]byte(`{}`))
	case "/key/info":
		f.infoCalls++
		if f.routeBody != "" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(f.routeBody))
			return
		}
		h := r.URL.Query().Get("key")
		if f.deleted[h] {
			_ = json.NewEncoder(w).Encode(map[string]any{"info": map[string]any{"status": "deleted", "spend": 0.0}})
			return
		}
		if _, ok := f.keys[h]; !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(notFoundBody))
			return
		}
		s := 0.0
		if len(f.spend) > 0 {
			i := f.reads
			if i >= len(f.spend) {
				i = len(f.spend) - 1
			}
			s = f.spend[i]
		}
		f.reads++
		_ = json.NewEncoder(w).Encode(map[string]any{"info": map[string]any{
			"spend": s, "blocked": f.blocked[h], "models": f.keys[h]["models"]}})
	case "/spend/logs":
		_ = json.NewEncoder(w).Encode(f.logs)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(routeNotFound))
	}
}

func client(f *fake) (*LiteLLM, func()) {
	srv := httptest.NewServer(f)
	l := NewLiteLLM(srv.URL+"/", "master")
	l.RetryDelay, l.SpendPoll, l.SpendSettle, l.SpendWait = time.Millisecond, time.Millisecond, 3*time.Millisecond, time.Second
	return l, srv.Close
}

func spec(t *testing.T) KeySpec {
	v, err := NewKeyValue()
	if err != nil {
		t.Fatal(err)
	}
	return KeySpec{Value: v, Alias: "kd-uid", Model: testModel, Budget: 0.5, TTL: 960 * time.Second,
		Metadata: map[string]string{"agent": "a"}}
}

func TestCreateKeySendsBudgetModelAndTTL(t *testing.T) {
	f := newFake()
	l, stop := client(f)
	defer stop()
	s := spec(t)
	if err := l.CreateKey(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	b := f.keys[HashKey(s.Value)]
	if b["duration"] != "960s" || b["max_budget"] != 0.5 || b["key_alias"] != "kd-uid" {
		t.Fatalf("body %v", b)
	}
	if m := b["models"].([]any); len(m) != 1 || m[0] != testModel {
		t.Fatalf("models %v", m)
	}
}

// A key with a list of models permits each model one time, with Model first. A renew sends the
// same list.
func TestKeyPermitsEachModelOfTheList(t *testing.T) {
	const large = "model-large"
	f := newFake()
	l, stop := client(f)
	defer stop()
	s := spec(t)
	s.Models = []string{large, testModel, "", large}
	if err := l.CreateKey(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	want := []any{testModel, large}
	if m := f.keys[HashKey(s.Value)]["models"].([]any); !slices.Equal(m, want) {
		t.Fatalf("models %v, want %v", m, want)
	}
	if err := l.RenewKey(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if m := f.keys[HashKey(s.Value)]["models"].([]any); !slices.Equal(m, want) {
		t.Fatalf("models after the renew %v, want %v", m, want)
	}
}

func TestRenewKeySetsTTLBudgetAndPeriod(t *testing.T) {
	f := newFake()
	l, stop := client(f)
	defer stop()
	ctx := context.Background()
	s := spec(t)
	if err := l.CreateKey(ctx, s); err != nil {
		t.Fatal(err)
	}
	s.TTL, s.Budget, s.BudgetPeriod = 2*time.Hour, 5, 24*time.Hour
	if err := l.RenewKey(ctx, s); err != nil {
		t.Fatal(err)
	}
	b := f.keys[HashKey(s.Value)]
	if b["duration"] != "7200s" || b["max_budget"] != 5.0 || b["budget_duration"] != "86400s" {
		t.Fatalf("body %v", b)
	}
}

// SetKeyModels changes only the models of the key. It refuses an empty list, because the
// gateway reads an empty list as each model.
func TestSetKeyModelsChangesOnlyTheModels(t *testing.T) {
	f := newFake()
	l, stop := client(f)
	defer stop()
	ctx := context.Background()
	s := spec(t)
	const other = "model-other"
	s.Models = []string{other}
	if err := l.CreateKey(ctx, s); err != nil {
		t.Fatal(err)
	}
	before := maps.Clone(f.keys[HashKey(s.Value)])
	if err := l.SetKeyModels(ctx, s.Value, []string{other}); err != nil {
		t.Fatal(err)
	}
	if m, err := l.KeyModels(ctx, s.Value); err != nil || !slices.Equal(m, []string{other}) {
		t.Fatalf("KeyModels gave %v, %v, want [%s]", m, err, other)
	}
	if _, err := l.KeyModels(ctx, "sk-kd-missing"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("KeyModels of a missing key gave %v", err)
	}
	b := f.keys[HashKey(s.Value)]
	if m := b["models"].([]any); !slices.Equal(m, []any{other}) {
		t.Fatalf("models %v, want [%s]", m, other)
	}
	for _, k := range []string{"duration", "max_budget", "key_alias"} {
		if b[k] != before[k] {
			t.Errorf("%s changed from %v to %v", k, before[k], b[k])
		}
	}
	for _, models := range [][]string{nil, {}, {""}} {
		if err := l.SetKeyModels(ctx, s.Value, models); err == nil {
			t.Errorf("the models %q are accepted", models)
		}
	}
	err := l.SetKeyModels(ctx, "sk-kd-missing", []string{other})
	if !errors.Is(err, ErrKeyNotFound) || strings.Contains(err.Error(), "sk-kd-missing") {
		t.Fatalf("want ErrKeyNotFound with no key, got %v", err)
	}
}

func TestRenewKeyReportsAMissingKeyWithoutTheKey(t *testing.T) {
	l, stop := client(newFake())
	defer stop()
	s := spec(t)
	err := l.RenewKey(context.Background(), s)
	if !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("want ErrKeyNotFound, got %v", err)
	}
	if strings.Contains(err.Error(), s.Value) {
		t.Fatalf("error not redacted: %v", err)
	}
}

func TestRenewKeyRefusesATTLUnder1s(t *testing.T) {
	f := newFake()
	l, stop := client(f)
	defer stop()
	s := spec(t)
	s.TTL = 500 * time.Millisecond
	if err := l.RenewKey(context.Background(), s); err == nil {
		t.Fatal("a TTL under 1s formats to 0s and must fail")
	}
}

func TestRenewKeyDoesNotAskInfoOnAServerError(t *testing.T) {
	f := newFake()
	f.updateStatus, f.updateBody = http.StatusInternalServerError, `{"error":"db down"}`
	l, stop := client(f)
	defer stop()
	err := l.RenewKey(context.Background(), spec(t))
	if err == nil || errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("want a server error, got %v", err)
	}
	if f.infoCalls != 0 {
		t.Fatalf("a 500 must not call /key/info, got %d calls", f.infoCalls)
	}
}

func TestRenewKeyOnARoute404IsNotAMissingKey(t *testing.T) {
	f := newFake()
	f.updateStatus, f.updateBody = http.StatusNotFound, routeNotFound
	f.routeBody = routeNotFound
	l, stop := client(f)
	defer stop()
	err := l.RenewKey(context.Background(), spec(t))
	if err == nil || errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("a route 404 must not count as a missing key, got %v", err)
	}
}

func TestCreateKeyIsIdempotent(t *testing.T) {
	f := newFake()
	l, stop := client(f)
	defer stop()
	s := spec(t)
	for i := range 2 {
		if err := l.CreateKey(context.Background(), s); err != nil {
			t.Fatalf("try %d: %v", i, err)
		}
	}
}

func TestErrorsDoNotContainTheKey(t *testing.T) {
	f := newFake()
	f.echoKey = true
	l, stop := client(f)
	defer stop()
	s := spec(t)
	err := l.CreateKey(context.Background(), s)
	if err == nil {
		t.Fatal("want an error")
	}
	if strings.Contains(err.Error(), s.Value) || !strings.Contains(err.Error(), "[key]") {
		t.Fatalf("error not redacted: %v", err)
	}
}

func TestErrorsDoNotContainTheMasterKey(t *testing.T) {
	f := newFake()
	f.echoMaster = true
	l, stop := client(f)
	defer stop()
	err := l.CreateKey(context.Background(), spec(t))
	if err == nil {
		t.Fatal("want an error")
	}
	if strings.Contains(strings.ReplaceAll(err.Error(), "[master key]", ""), "master") {
		t.Fatalf("error not redacted: %v", err)
	}
}

func TestBlockKeyFailsOn404WhenTheKeyExists(t *testing.T) {
	f := newFake()
	f.blockNotFound = true
	l, stop := client(f)
	defer stop()
	s := spec(t)
	ctx := context.Background()
	if err := l.CreateKey(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := l.BlockKey(ctx, s.Value); err == nil {
		t.Fatal("a 404 for a key that exists must fail")
	}
}

func TestBlockKeyFailsOnARoute404(t *testing.T) {
	for _, body := range []string{routeNotFound, `{"error":"route not found"}`, `<html>404</html>`} {
		f := newFake()
		f.routeBody = body
		l, stop := client(f)
		if err := l.BlockKey(context.Background(), "sk-kd-missing"); err == nil {
			t.Errorf("a route 404 with the body %s must not count as a revoke", body)
		}
		stop()
	}
}

func TestBlockKeySucceedsForAMissingKey(t *testing.T) {
	l, stop := client(newFake())
	defer stop()
	if err := l.BlockKey(context.Background(), "sk-kd-missing"); err != nil {
		t.Fatalf("a missing key is revoked: %v", err)
	}
}

func TestBlockKeySucceedsForADeletedKey(t *testing.T) {
	f := newFake()
	f.deleted[HashKey("sk-kd-deleted")] = true
	l, stop := client(f)
	defer stop()
	if err := l.BlockKey(context.Background(), "sk-kd-deleted"); err != nil {
		t.Fatalf("a deleted key is revoked: %v", err)
	}
}

func TestUsageReportsSpendNotSettled(t *testing.T) {
	f := newFake()
	f.spend = []float64{0.01, 0.02, 0.03, 0.04, 0.05}
	l, stop := client(f)
	defer stop()
	l.SpendWait = 2 * time.Millisecond
	s := spec(t)
	ctx := context.Background()
	if err := l.CreateKey(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Usage(ctx, s.Value); !errors.Is(err, ErrSpendNotSettled) {
		t.Fatalf("got %v, want ErrSpendNotSettled", err)
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var hits int
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer dst.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dst.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer src.Close()
	l := NewLiteLLM(src.URL, "master")
	l.Retries = 0
	if err := l.BlockKey(context.Background(), "sk-kd-x"); err == nil {
		t.Fatal("want an error for a redirect")
	}
	if hits != 0 {
		t.Fatal("the redirect was followed")
	}
}

func TestUsageWaitsForSettleAfterLateBatch(t *testing.T) {
	f := newFake()
	f.spend = []float64{0, 0, 0.03, 0.03}
	l, stop := client(f)
	defer stop()
	s := spec(t)
	ctx := context.Background()
	if err := l.CreateKey(ctx, s); err != nil {
		t.Fatal(err)
	}
	u, err := l.Usage(ctx, s.Value)
	if err != nil {
		t.Fatal(err)
	}
	if u.Spend != 0.03 {
		t.Fatalf("got spend %v, want 0.03", u.Spend)
	}
}

func TestKeyIsNotInURLs(t *testing.T) {
	f := newFake()
	f.spend = []float64{0.1, 0.1}
	l, stop := client(f)
	defer stop()
	s := spec(t)
	ctx := context.Background()
	if err := l.CreateKey(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Usage(ctx, s.Value); err != nil {
		t.Fatal(err)
	}
	if f.rawInURL {
		t.Fatal("a key value was in a URL")
	}
}

func TestBlockKey(t *testing.T) {
	f := newFake()
	l, stop := client(f)
	defer stop()
	s := spec(t)
	ctx := context.Background()
	if err := l.CreateKey(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := l.BlockKey(ctx, s.Value); err != nil {
		t.Fatal(err)
	}
	if !f.blocked[HashKey(s.Value)] {
		t.Fatal("key not blocked")
	}
	if err := l.BlockKey(ctx, "sk-kd-missing"); err != nil {
		t.Fatalf("a missing key must not fail: %v", err)
	}
}

func TestUsageWaitsForStableSpendAndCountsSuccessOnly(t *testing.T) {
	f := newFake()
	f.spend = []float64{0.01, 0.02, 0.03, 0.03}
	f.logs = []spendLog{
		{Status: logSuccess, PromptTokens: 100, CompletionTokens: 10},
		{Status: logSuccess, PromptTokens: 200, CompletionTokens: 20},
		{Status: logFailure},
	}
	l, stop := client(f)
	defer stop()
	s := spec(t)
	ctx := context.Background()
	if err := l.CreateKey(ctx, s); err != nil {
		t.Fatal(err)
	}
	u, err := l.Usage(ctx, s.Value)
	if err != nil {
		t.Fatal(err)
	}
	// The logs name no model, so the count has no model items.
	want := Usage{Spend: 0.03, Calls: 2, FailedCalls: 1, InputTokens: 300, OutputTokens: 30}
	if !reflect.DeepEqual(u, want) {
		t.Fatalf("got %+v, want %+v", u, want)
	}
}

// The count has one item for each model of the key that has a call, in the order of the key.
// A caller selects the model name of a refused call, so a name outside the key gets no item.
func TestUsageCountsEachModelOfTheKey(t *testing.T) {
	const second, unused = "model-b", "model-c"
	f := newFake()
	f.spend = []float64{0.07, 0.07}
	f.logs = []spendLog{
		{Status: logSuccess, ModelGroup: second, Model: "provider/b", PromptTokens: 5, CompletionTokens: 1, Spend: 0.02},
		{Status: logSuccess, ModelGroup: testModel, PromptTokens: 100, CompletionTokens: 10, Spend: 0.04},
		// A log with no model group has the name in the model field.
		{Status: logSuccess, Model: second, PromptTokens: 7, CompletionTokens: 2, Spend: 0.01},
		{Status: logFailure, ModelGroup: second},
		{Status: logFailure, Model: "model-outside"},
	}
	l, stop := client(f)
	defer stop()
	s := spec(t)
	s.Models = []string{second, unused}
	ctx := context.Background()
	if err := l.CreateKey(ctx, s); err != nil {
		t.Fatal(err)
	}
	u, err := l.Usage(ctx, s.Value)
	if err != nil {
		t.Fatal(err)
	}
	want := Usage{Spend: 0.07, Calls: 3, FailedCalls: 2, InputTokens: 112, OutputTokens: 13, Models: []ModelUsage{
		{Model: testModel, Spend: 0.04, Calls: 1, InputTokens: 100, OutputTokens: 10},
		{Model: second, Spend: 0.03, Calls: 2, FailedCalls: 1, InputTokens: 12, OutputTokens: 3},
	}}
	if !reflect.DeepEqual(u, want) {
		t.Fatalf("got %+v, want %+v", u, want)
	}
}

func TestRetryOnConnectionErrorOnly(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens: each try is a connection error
	l := NewLiteLLM("http://"+addr, "master")
	l.Retries, l.RetryDelay = 2, time.Millisecond
	err = l.BlockKey(context.Background(), "sk-kd-x")
	var he *HTTPError
	if err == nil || errors.As(err, &he) {
		t.Fatalf("want a connection error, got %v", err)
	}

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	l = NewLiteLLM(srv.URL, "master")
	l.RetryDelay = time.Millisecond
	if err := l.BlockKey(context.Background(), "sk-kd-x"); !errors.As(err, &he) || he.Status != 500 {
		t.Fatalf("want HTTP 500, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("an HTTP error was retried: %d calls", calls)
	}
}

func TestBlockKeyAndUsageByHash(t *testing.T) {
	f := newFake()
	f.spend = []float64{0.1, 0.1}
	l, stop := client(f)
	defer stop()
	s := spec(t)
	ctx := context.Background()
	if err := l.CreateKey(ctx, s); err != nil {
		t.Fatal(err)
	}
	h := HashKey(s.Value)
	if err := l.BlockKey(ctx, h); err != nil {
		t.Fatal(err)
	}
	if !f.blocked[h] {
		t.Fatal("key not blocked by its hash")
	}
	if _, err := l.Usage(ctx, h); err != nil {
		t.Fatal(err)
	}
}

func TestUsageReportsAMissingKey(t *testing.T) {
	l, stop := client(newFake())
	defer stop()
	if _, err := l.Usage(context.Background(), HashKey("sk-kd-missing")); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("got %v, want ErrKeyNotFound", err)
	}
}

func TestUsageReportsTheBlockedState(t *testing.T) {
	f := newFake()
	l, stop := client(f)
	defer stop()
	s := spec(t)
	ctx := context.Background()
	if err := l.CreateKey(ctx, s); err != nil {
		t.Fatal(err)
	}
	if u, err := l.Usage(ctx, s.Value); err != nil || u.Blocked {
		t.Fatalf("an active key: Blocked=%v, err=%v", u.Blocked, err)
	}
	if err := l.BlockKey(ctx, s.Value); err != nil {
		t.Fatal(err)
	}
	if u, err := l.Usage(ctx, s.Value); err != nil || !u.Blocked {
		t.Fatalf("a blocked key: Blocked=%v, err=%v", u.Blocked, err)
	}
}
