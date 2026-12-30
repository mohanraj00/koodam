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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestRequestMetrics(t *testing.T) {
	f := newFixture(t)
	keys := &Keys{}
	set, err := ParseKeySet(f.jwks)
	if err != nil {
		t.Fatal(err)
	}
	keys.set.Store(set)
	metrics := NewMetrics("library", "catalogue", "v1")
	check := &Check{Config: testCfg, Keys: keys, Metrics: metrics}
	check.Now = func() time.Time { return now }
	token := f.sign(t, header(algES256, "e1"), claims(nil))
	for _, request := range []struct {
		status int
		valid  bool
	}{{200, true}, {404, true}, {500, true}, {401, false}} {
		check.Next = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(request.status) })
		r := httptest.NewRequest(http.MethodGet, "/synthetic-path?marker=query", nil)
		if request.valid {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		check.ServeHTTP(w, r)
		if w.Code != request.status {
			t.Fatalf("HTTP status %d, want %d", w.Code, request.status)
		}
	}
	for class, count := range map[string]float64{"1xx": 0, "2xx": 1, "3xx": 0, "4xx": 2, "5xx": 1, "unknown": 0} {
		if got := testutil.ToFloat64(metrics.requests.WithLabelValues(class)); got != count {
			t.Errorf("class %s: got %g, want %g", class, got, count)
		}
	}
	if got := testutil.ToFloat64(metrics.decisions.WithLabelValues("ok")); got != 3 {
		t.Errorf("accepted claims: got %g, want 3", got)
	}
	if got := testutil.ToFloat64(metrics.decisions.WithLabelValues("syntax")); got != 1 {
		t.Errorf("syntax refusals: got %g, want 1", got)
	}
	// An aborted handler does not produce a completed HTTP answer.
	check.Next = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	func() {
		defer func() {
			if recover() != http.ErrAbortHandler {
				t.Error("the abort did not reach the HTTP server")
			}
		}()
		r := httptest.NewRequest(http.MethodGet, "/abort", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		check.ServeHTTP(httptest.NewRecorder(), r)
	}()
	if got := testutil.ToFloat64(metrics.requests.WithLabelValues("unknown")); got != 1 {
		t.Errorf("aborted: got %g, want 1", got)
	}
	w := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, field := range []string{token, testCaller, testTenant, "synthetic-path", "marker=query"} {
		if strings.Contains(w.Body.String(), field) {
			t.Error("a request field is in the metrics")
		}
	}
	if w.Code != 200 || !strings.Contains(w.Body.String(), `koodam_app_request_duration_seconds_count{app="catalogue",namespace="library",status_class="5xx",version="v1"} 1`) {
		t.Error("the histogram does not count the failed HTTP answer")
	}
}
