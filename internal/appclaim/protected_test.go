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
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mohanraj00/koodam/internal/protect"
)

// Each untrusted field has its own marker. No record and no metric can have one of them.
func TestProtectedSpanHasNoMarker(t *testing.T) {
	f := newFixture(t)
	path := filepath.Join(t.TempDir(), "jwks.json")
	if err := os.WriteFile(path, f.jwks, 0o600); err != nil {
		t.Fatal(err)
	}
	keys := &Keys{}
	if err := keys.Load(path); err != nil {
		t.Fatal(err)
	}
	const caller, app, version = "marker-caller", "books", "books-v1"
	refuse := &Tenants{}
	limits := filepath.Join(t.TempDir(), "limits.json")
	if err := os.WriteFile(limits, []byte(`{"refuseUnknown":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := refuse.Load(limits); err != nil {
		t.Fatal(err)
	}
	valid := f.sign(t, header(algES256, "e1"), claims(func(c map[string]any) {
		c[testCfg.CallerClaim], c[testCfg.TenantClaim], c["extra"] = caller, "marker-tenant", "marker-claim"
	}))
	refused := f.sign(t, header(algES256, "e1"), claims(func(c map[string]any) {
		c[testCfg.CallerClaim], c["iss"] = caller, "marker-issuer"
	}))
	for _, c := range []struct {
		name, token, method string
		tenants             *Tenants
		status              int
		outcome             string
	}{
		{"accepted", valid, http.MethodPost, nil, http.StatusInternalServerError, outcomeOK},
		{"refused tenant", valid, http.MethodGet, refuse, http.StatusForbidden, "UnknownTenant"},
		{"refused issuer", refused, http.MethodGet, nil, http.StatusUnauthorized, string(RefusedIssuer)},
		{"malformed", "marker-token", "MARKER-METHOD", nil, http.StatusUnauthorized, string(RefusedSyntax)},
	} {
		for _, protected := range []bool{true, false} {
			out, metrics := &bytes.Buffer{}, NewMetrics("dev", app, version)
			check := &Check{Config: testCfg, Keys: keys, Spans: NewSpanWriter(out), Metrics: metrics, Tenants: c.tenants,
				App: app, Version: version, Protected: protected, Now: func() time.Time { return now },
				Next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					// The App gets the labels of the claim in the two cases.
					if r.Header.Get(CallerHeader) != caller || r.Header.Get(TenantHeader) != "marker-tenant" {
						t.Errorf("%s: the App did not get the labels", c.name)
					}
					http.Error(w, "marker-response", http.StatusInternalServerError)
				})}
			r := httptest.NewRequest(c.method, "/marker-path?q=marker-query", strings.NewReader("marker-body"))
			r.Header.Set("Authorization", "Bearer "+c.token)
			r.RemoteAddr = "203.0.113.77:1234"
			for name, value := range map[string]string{"traceparent": "00-marker-trace", "baggage": "k=marker-baggage",
				"X-Forwarded-For": "marker-address", "Koodam-Profile": "marker-off", CallerHeader: "marker-forged"} {
				r.Header.Set(name, value)
			}
			w := httptest.NewRecorder()
			check.ServeHTTP(w, r)
			page := httptest.NewRecorder()
			metrics.Handler().ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			var span Span
			if err := json.Unmarshal(out.Bytes(), &span); err != nil {
				t.Fatal(err)
			}
			if w.Code != c.status || span.Status != c.status || span.Outcome != c.outcome || span.App != app {
				t.Errorf("%s: status %d, span %+v", c.name, w.Code, span)
			}
			text := out.String() + page.Body.String()
			if !protected {
				// The default record does not change, so the search for the markers can find one.
				if span.Profile != "" || (c.token == valid) != strings.Contains(text, caller) {
					t.Errorf("%s: the default record changed: %s", c.name, out)
				}
				continue
			}
			if span.Profile != protect.Profile {
				t.Errorf("%s: the span has no profile", c.name)
			}
			for _, bad := range []string{"marker", "MARKER", "203.0.113.77"} {
				if strings.Contains(text, bad) {
					t.Errorf("%s: a record has %q", c.name, bad)
				}
			}
		}
	}
}

// failingWriter is an export that is not available.
type failingWriter struct{ writes int }

func (f *failingWriter) Write([]byte) (int, error) {
	f.writes++
	return 0, errors.New("the export failed")
}

func TestFailedSpanDoesNotChangeTheCall(t *testing.T) {
	for _, protected := range []bool{true, false} {
		out := &failingWriter{}
		check := &Check{Config: testCfg, Keys: &Keys{}, Spans: NewSpanWriter(out), Protected: protected}
		w := httptest.NewRecorder()
		check.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		if w.Code != http.StatusUnauthorized || out.writes != 1 {
			t.Errorf("protected %v: status %d, %d writes", protected, w.Code, out.writes)
		}
	}
}
