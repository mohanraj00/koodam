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
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func TestCallers(t *testing.T) {
	const id = "library/branch north&x=1"
	status, answer, got := http.StatusOK, "{}", ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/koodam/callers" || r.URL.Query().Get("customer") != id || len(r.URL.Query()) != 1 {
			t.Errorf("the URL is %s", r.URL)
		}
		got = r.Method + " " + string(b)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	l := &LiteLLM{BaseURL: srv.URL, HTTP: srv.Client()}
	ctx := t.Context()

	for want, c := range map[string]CallerLimits{
		`PUT {"period":"Day"}`:                            {Period: 24 * time.Hour},
		`PUT {"period":"Hour","requests":3,"spend":0.25}`: {Period: time.Hour, Requests: 3, Spend: 0.25},
	} {
		if err := l.SetCallers(ctx, id, c); err != nil || got != want {
			t.Errorf("SetCallers: %v, request %q, want %q", err, got, want)
		}
	}
	got = ""
	for _, c := range []CallerLimits{{}, {Period: time.Minute}, {Period: time.Hour, Requests: -1},
		{Period: time.Hour, Spend: math.NaN()}, {Period: time.Hour, Spend: math.Inf(1)}} {
		if l.SetCallers(ctx, id, c) == nil || got != "" {
			t.Errorf("SetCallers accepts %+v", c)
		}
	}

	answer = `{"periodEnd":1798848000,"count":3,"callers":[{"caller":"reader-1","requests":3,"spend":0.5},` +
		`{"caller":"reader-2","requests":1,"spend":0}],"exceeded":["reader-1","reader-3"]}`
	want := CallersUsage{PeriodEnd: time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC), Count: 3,
		Callers: []CallerUse{{"reader-1", 3, 0.5, true}, {"reader-2", 1, 0, false}}}
	if u, err := l.CallersUsage(ctx, id); err != nil || !reflect.DeepEqual(u, want) {
		t.Errorf("CallersUsage: %+v, %v", u, err)
	}
	for _, answer = range []string{"{}", `{"periodEnd":1,"count":0,"callers":[{"caller":"reader-1"}]}`} {
		if _, err := l.CallersUsage(ctx, id); err == nil {
			t.Errorf("CallersUsage accepts %s", answer)
		}
	}

	status = http.StatusNotFound
	if err := l.SetCallers(ctx, id, CallerLimits{Period: time.Hour}); !errors.Is(err, ErrNoCallerHook) {
		t.Errorf("SetCallers with no hook: %v", err)
	}
	if _, err := l.CallersUsage(ctx, id); !errors.Is(err, ErrCallersNotFound) {
		t.Errorf("CallersUsage with no limits: %v", err)
	}
	if err := l.DeleteCallers(ctx, id); err != nil || got != "DELETE " {
		t.Errorf("DeleteCallers with no limits: %v, request %q", err, got)
	}
	status = http.StatusForbidden
	if l.DeleteCallers(ctx, id) == nil {
		t.Error("DeleteCallers hides an error")
	}
}
