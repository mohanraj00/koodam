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
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mohanraj00/koodam/internal/protect"
)

// The protected App of these tests is appName in protectedNS.
const protectedNS, unlistedNS, podIP = "team-shop", "team-other", "10.0.0.9"

func protectedApps(t *testing.T) protect.Apps {
	t.Helper()
	apps, err := protect.Parse(protectedNS + "/" + appName)
	if err != nil {
		t.Fatal(err)
	}
	return apps
}

// fill puts a marker in each text field of a span.
func fill() Span {
	sp := Span{}
	v := reflect.ValueOf(&sp).Elem()
	for i := range v.NumField() {
		if f := v.Field(i); v.Type().Field(i).IsExported() && f.Kind() == reflect.String {
			f.SetString("marker-" + v.Type().Field(i).Name)
		}
	}
	return sp
}

func TestProtectedRecordFields(t *testing.T) {
	// The permitted text fields get their values from a fixed set or from the operator.
	sp := fill()
	sp.Namespace, sp.App, sp.AppVersion, sp.Agent, sp.Workspace = protectedNS, appName, appV1, "", ""
	sp.Kind, sp.Method, sp.Path, sp.Result, sp.Reason, sp.Zone = KindHTTP, "GET", "/llm/", ResultDenied, reasonPort, "zone-a"
	sp.Claimed, sp.RunBytes = true, 7
	var out bytes.Buffer
	sink := NewJSONSink(&out)
	sink.Protected = protectedApps(t)
	sink.Write(sp)
	got := map[string]any{}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || strings.Contains(out.String(), "marker") {
		t.Fatalf("%v: %s", err, out.String())
	}
	if got["v"] != float64(ProtectedSpanVersion) || got["profile"] != protect.Profile || got["app"] != appName ||
		got["reason"] != reasonPort {
		t.Errorf("the record is not correct: %v", got)
	}
}

func TestProtectedSelection(t *testing.T) {
	apps := protectedApps(t)
	for _, c := range []struct {
		name string
		sp   Span
		want bool
	}{
		{"the App", Span{Namespace: protectedNS, App: appName}, true},
		{"an App with the name in a different namespace", Span{Namespace: unlistedNS, App: appName}, false},
		{"a different App", Span{Namespace: protectedNS, App: "books"}, false},
		{"an Agent", Span{Namespace: protectedNS, Agent: "a"}, false},
		{"a Workspace", Span{Namespace: protectedNS, Workspace: "w"}, false},
		{"no identity", Span{Source: podIP}, true},
		{"a connection limit in the namespace", Span{Source: podIP, Namespace: protectedNS}, true},
		{"a connection limit in a different namespace", Span{Source: podIP, Namespace: unlistedNS}, false},
		{"a version with no App in a different namespace", Span{Namespace: unlistedNS, AppVersion: appV1}, false},
		{"a version with no App", Span{Namespace: protectedNS, AppVersion: appV1, Kind: KindControl}, true},
	} {
		if got := protects(apps, &c.sp); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
		if protects(protect.Apps{}, &c.sp) {
			t.Errorf("%s: an empty list protects it", c.name)
		}
	}
	// The user and the reason of a Hold are text of a person.
	control := fill()
	control.Kind, control.App, control.Namespace, control.AppVersion = KindControl, appName, protectedNS, ""
	control.Method, control.Path, control.Result, control.Zone = "", "", ResultQuarantined, ""
	if text, _ := json.Marshal(protectedSpan(&control)); strings.Contains(string(text), "marker") {
		t.Errorf("the control record has a marker: %s", text)
	}
}

// A real proxy with markers in each place that a pod controls: an accepted call, a refused call
// and a call with no identity. The sink fails, and the calls do not change.
func TestProtectedProxyHasNoMarker(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "marker-response")
	}))
	defer up.Close()
	for _, c := range []struct {
		name     string
		identify func(*http.Request, *Span) error
		port     string
		status   int
		result   string
	}{
		{"accepted", nil, port(t, up.URL), http.StatusOK, ResultOK},
		{"refused port", nil, "1", http.StatusForbidden, ResultDenied},
		{"no identity", func(*http.Request, *Span) error { return errors.New("marker-identity") }, port(t, up.URL),
			http.StatusForbidden, ResultDenied},
	} {
		for _, fails := range []bool{false, true} {
			records := make(chan []byte, 1)
			sink := NewJSONSink(writerFunc(func(b []byte) (int, error) {
				records <- bytes.Clone(b)
				if fails {
					return 0, errors.New("the export failed")
				}
				return len(b), nil
			}))
			sink.Protected = protectedApps(t)
			pu, _ := start(t, false, port(t, up.URL), nil, func(p *Proxy) {
				p.Sink, p.Identify = sink, c.identify
				if c.identify == nil {
					p.Identify = func(_ *http.Request, sp *Span) error {
						sp.Namespace, sp.App, sp.AppVersion, sp.Pod, sp.User = protectedNS, appName, appV1, "marker-pod", "marker-user"
						return nil
					}
				}
			})
			r, _ := http.NewRequest(http.MethodGet, "http://marker.test:"+c.port+"/marker-path?q=marker-query", nil)
			for _, name := range []string{"traceparent", "baggage", "X-Koodam-App", "X-Koodam-User", "Koodam-Profile"} {
				r.Header.Set(name, "marker-header")
			}
			client := &http.Client{Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) { return pu, nil }}}
			resp, err := client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != c.status {
				t.Errorf("%s: status %d with a sink that fails: %v", c.name, resp.StatusCode, fails)
			}
			select {
			case line := <-records:
				var got ProtectedSpan
				if json.Unmarshal(line, &got) != nil || got.Result != c.result || got.Status != c.status ||
					got.V != ProtectedSpanVersion {
					t.Errorf("%s: the record is not correct: %s", c.name, line)
				}
				if strings.Contains(string(line), "marker") || strings.Contains(string(line), "127.0.0.1") {
					t.Errorf("%s: the record has a marker: %s", c.name, line)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: no record", c.name)
			}
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }
