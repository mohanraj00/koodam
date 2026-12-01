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
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testRunID  = "0b5d2a51-run"
	otherRun   = "7c1e9f04-run"
	goodBearer = "Bearer good"
)

// withRun gives the proxy the meter m, and pods of the run testRunID with the egress byte cap runCap.
func withRun(m *RunMeter, runCap int64) func(*Proxy) {
	return func(p *Proxy) {
		p.Meter = m
		p.Identify = func(_ *http.Request, sp *Span) error {
			sp.Namespace, sp.Agent, sp.RunID, sp.runCap, sp.capped = ns, "a1", testRunID, runCap, true
			return nil
		}
	}
}

// get sends one HTTP/1.1 request on the TLS connection c and reads the full answer.
func get(t *testing.T, c *tls.Conn) {
	t.Helper()
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: "+testHost+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// At the cap, the proxy refuses a new CONNECT of the run. A tunnel that was open before continues.
func TestConnectEgressBytesCap(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "hello")
	}))
	defer up.Close()
	m := NewRunMeter()
	pu, sink := start(t, false, port(t, up.URL), nil, withRun(m, 100))
	target := net.JoinHostPort(testHost, port(t, up.URL))

	// The first tunnel stays open. It counts only when it ends.
	c1, code := connect(t, pu, target)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	//nolint:gosec // The test server has a self-signed certificate.
	open := tls.Client(c1, &tls.Config{ServerName: testHost, InsecureSkipVerify: true})
	get(t, open)

	// The second tunnel ends, and the run total passes the cap.
	c2, code := connect(t, pu, target)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	//nolint:gosec // The test server has a self-signed certificate.
	tc2 := tls.Client(c2, &tls.Config{ServerName: testHost, InsecureSkipVerify: true})
	get(t, tc2)
	_ = tc2.Close()
	sp := sink.next(t)
	if sp.Result != ResultOK || sp.RunID != testRunID || sp.RunBytes != sp.BytesIn+sp.BytesOut || sp.RunBytes <= 100 {
		t.Fatalf("span %+v", sp)
	}
	if got := m.Total(testRunID); got != sp.RunBytes {
		t.Fatalf("the meter has %d, the span has %d", got, sp.RunBytes)
	}

	// The proxy refuses the next tunnel.
	if _, code := connect(t, pu, target); code != http.StatusForbidden {
		t.Fatalf("got the status %d, want 403", code)
	}
	if sp := sink.next(t); sp.Result != ResultDenied || sp.Reason != ReasonEgressBytesCap || sp.RunID != testRunID {
		t.Fatalf("span %+v", sp)
	}

	// The open tunnel continues. Its bytes count when it ends.
	before := m.Total(testRunID)
	get(t, open)
	_ = open.Close()
	sp = sink.next(t)
	if sp.Result != ResultOK || sp.RunBytes != before+sp.BytesIn+sp.BytesOut {
		t.Fatalf("span %+v, the total before is %d", sp, before)
	}
}

// At the cap, the proxy refuses a new transparent TLS connection of the run.
func TestTransparentTLSEgressBytesCap(t *testing.T) {
	up := httptest.NewTLSServer(http.NotFoundHandler())
	defer up.Close()
	m := NewRunMeter()
	m.Add(&Span{RunID: testRunID, BytesIn: 60, BytesOut: 40})
	addr, sink := startTLS(t, false, port(t, up.URL), withRun(m, 100))
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	//nolint:gosec // The test server has a self-signed certificate.
	if err := tls.Client(c, &tls.Config{ServerName: testHost, InsecureSkipVerify: true}).Handshake(); err == nil {
		t.Fatal("the handshake passed")
	}
	if sp := sink.next(t); sp.Kind != KindTLS || sp.Result != ResultDenied || sp.Reason != ReasonEgressBytesCap {
		t.Fatalf("span %+v", sp)
	}
}

// A run with no cap, or a pod with no run, is never refused.
func TestRunMeterAdmit(t *testing.T) {
	m := NewRunMeter()
	m.Add(&Span{RunID: testRunID, BytesIn: 10})
	tests := []struct {
		name string
		sp   Span
		want bool
	}{
		{"under the cap", Span{RunID: testRunID, runCap: 11, capped: true}, true},
		{"at the cap", Span{RunID: testRunID, runCap: 10, capped: true}, false},
		{"a cap of 0", Span{RunID: otherRun, runCap: 0, capped: true}, false},
		{"no cap", Span{RunID: testRunID}, true},
		{"no run", Span{runCap: 0, capped: true}, true},
	}
	for _, tc := range tests {
		if got := m.Admit(&tc.sp); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	var none *RunMeter
	none.Add(&Span{RunID: testRunID, BytesIn: 10})
	if !none.Admit(&Span{RunID: testRunID, capped: true}) || none.Total(testRunID) != 0 {
		t.Fatal("a nil meter counts or refuses")
	}
}

// The meter adds the 2 directions, ignores a negative count, and removes old totals.
func TestRunMeterAdd(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	m := NewRunMeter()
	m.TTL, m.Now = time.Hour, func() time.Time { return now }
	sp := Span{RunID: testRunID, BytesIn: 7, BytesOut: 5}
	m.Add(&sp)
	sp2 := Span{RunID: testRunID, BytesIn: -1, BytesOut: 3}
	m.Add(&sp2)
	if sp.RunBytes != 12 || sp2.RunBytes != 15 || m.Total(testRunID) != 15 {
		t.Fatalf("got %d, %d and %d", sp.RunBytes, sp2.RunBytes, m.Total(testRunID))
	}
	m.Add(&Span{BytesIn: 9})
	if m.Total("") != 0 {
		t.Fatal("the meter counts a span with no run")
	}
	now = now.Add(2 * time.Hour)
	m.Add(&Span{RunID: otherRun, BytesIn: 1})
	if m.Total(testRunID) != 0 || m.Total(otherRun) != 1 {
		t.Fatalf("got %d and %d after the TTL", m.Total(testRunID), m.Total(otherRun))
	}
}

func TestTotalsHandler(t *testing.T) {
	m := NewRunMeter()
	m.Add(&Span{RunID: testRunID, BytesIn: 30, BytesOut: 12})
	h := m.Handler(func(_ context.Context, token string) error {
		if token != "good" {
			return errTokenRefused
		}
		return nil
	})
	tests := []struct {
		name, method, path, auth string
		want                     int
	}{
		{"no token", http.MethodGet, TotalsPath + testRunID, "", http.StatusUnauthorized},
		{"not a bearer token", http.MethodGet, TotalsPath + testRunID, "Basic good", http.StatusUnauthorized},
		{"an empty token", http.MethodGet, TotalsPath + testRunID, "Bearer  ", http.StatusUnauthorized},
		{"a refused token", http.MethodGet, TotalsPath + testRunID, "Bearer bad", http.StatusForbidden},
		{"a refused token and a bad path", http.MethodGet, "/x", "Bearer bad", http.StatusForbidden},
		{"POST", http.MethodPost, TotalsPath + testRunID, goodBearer, http.StatusMethodNotAllowed},
		{"no run", http.MethodGet, TotalsPath, goodBearer, http.StatusNotFound},
		{"a nested path", http.MethodGet, TotalsPath + "a/b", goodBearer, http.StatusNotFound},
		{"a long run ID", http.MethodGet, TotalsPath + strings.Repeat("a", 64), goodBearer, http.StatusNotFound},
		{"another path", http.MethodGet, "/metrics", goodBearer, http.StatusNotFound},
		{"a valid token", http.MethodGet, TotalsPath + testRunID, goodBearer, http.StatusOK},
	}
	for _, tc := range tests {
		r := httptest.NewRequest(tc.method, "http://proxy"+tc.path, nil)
		if tc.auth != "" {
			r.Header.Set("Authorization", tc.auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, w.Code, tc.want)
		}
		if strings.Contains(w.Body.String(), "good") || strings.Contains(w.Body.String(), "bad") {
			t.Errorf("%s: the answer has the token", tc.name)
		}
		if tc.want != http.StatusOK {
			continue
		}
		var got RunTotal
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got != (RunTotal{RunID: testRunID, EgressBytes: 42}) {
			t.Errorf("got %q, %v", w.Body.String(), err)
		}
	}
}

func TestTokenReviewer(t *testing.T) {
	const user = "system:serviceaccount:koodam-system:koodam-controller-manager"
	ok := authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{TotalsAudience},
		User: authenticationv1.UserInfo{Username: user}}
	tests := []struct {
		name    string
		status  func(*authenticationv1.TokenReviewStatus)
		failed  bool
		wantErr bool
	}{
		{"a token of the controller", func(*authenticationv1.TokenReviewStatus) {}, false, false},
		{"not authenticated", func(s *authenticationv1.TokenReviewStatus) { s.Authenticated = false }, false, true},
		{"another user", func(s *authenticationv1.TokenReviewStatus) { s.User.Username = "system:anonymous" }, false, true},
		{"another audience", func(s *authenticationv1.TokenReviewStatus) { s.Audiences = []string{"https://kubernetes.default.svc"} }, false, true},
		{"a review error", func(s *authenticationv1.TokenReviewStatus) { s.Error = "expired" }, false, true},
		{"a failed review", func(*authenticationv1.TokenReviewStatus) {}, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cs := fake.NewClientset()
			var got *authenticationv1.TokenReview
			cs.PrependReactor("create", "tokenreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
				got = a.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
				if tc.failed {
					return true, nil, errors.New("the API server has the token secret-token")
				}
				r := got.DeepCopy()
				r.Status = *ok.DeepCopy()
				tc.status(&r.Status)
				return true, r, nil
			})
			v := TokenReviewer{Reviews: cs.AuthenticationV1().TokenReviews(), Audience: TotalsAudience, User: user}
			err := v.Authorize(context.Background(), "secret-token")
			if (err != nil) != tc.wantErr {
				t.Fatalf("got %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "secret-token") {
				t.Fatal("the error has the token")
			}
			if got == nil || got.Spec.Token != "secret-token" || len(got.Spec.Audiences) != 1 || got.Spec.Audiences[0] != TotalsAudience {
				t.Fatalf("the review is %+v", got)
			}
		})
	}
	if err := (TokenReviewer{}).Authorize(context.Background(), "t"); err == nil {
		t.Fatal("a reviewer with no configuration accepts a token")
	}
}

func TestRunEnv(t *testing.T) {
	env := func(vals ...string) []corev1.EnvVar {
		var out []corev1.EnvVar
		for i := 0; i+1 < len(vals); i += 2 {
			out = append(out, corev1.EnvVar{Name: vals[i], Value: vals[i+1]})
		}
		return out
	}
	tests := []struct {
		name       string
		containers []corev1.Container
		runID      string
		runCap     int64
		capped     bool
	}{
		{"a cap", []corev1.Container{{Name: agentContainer, Env: env(RunIDEnv, "u1", RunCapEnv, "500")}}, "u1", 500, true},
		{"the last value applies", []corev1.Container{{Name: agentContainer,
			Env: env(RunCapEnv, "9", RunIDEnv, "fake", RunIDEnv, "u1", RunCapEnv, "500")}}, "u1", 500, true},
		{"a cap of 0", []corev1.Container{{Name: agentContainer, Env: env(RunIDEnv, "u1", RunCapEnv, "0")}}, "u1", 0, true},
		{"no cap", []corev1.Container{{Name: agentContainer, Env: env(RunIDEnv, "u1")}}, "u1", 0, false},
		{"a negative cap", []corev1.Container{{Name: agentContainer, Env: env(RunIDEnv, "u1", RunCapEnv, "-1")}}, "u1", 0, false},
		{"a cap that is not a number", []corev1.Container{{Name: agentContainer, Env: env(RunIDEnv, "u1", RunCapEnv, "1Gi")}}, "u1", 0, false},
		{"no run ID", []corev1.Container{{Name: agentContainer, Env: env(RunCapEnv, "500")}}, "", 0, false},
		{"another container", []corev1.Container{{Name: "sidecar", Env: env(RunIDEnv, "u1", RunCapEnv, "500")}}, "", 0, false},
	}
	for _, tc := range tests {
		p := agentPod(pod1, podA)
		p.Spec.Containers = tc.containers
		id, c, capped := runEnv(p)
		if id != tc.runID || c != tc.runCap || capped != tc.capped {
			t.Errorf("%s: got %q, %d, %v", tc.name, id, c, capped)
		}
	}

	// Identify gives the run of an Agent pod, and no run for a Workspace pod.
	x := NewPodIndex()
	p := agentPod(pod1, podA)
	p.Spec.Containers = []corev1.Container{{Name: agentContainer, Env: env(RunIDEnv, "u1", RunCapEnv, "500")}}
	x.Set(p)
	w := pod("ws-0", podB, map[string]string{AgentLabel: "a1", WorkspaceLabel: "w1", UserLabel: alice})
	w.Spec.Containers = p.Spec.Containers
	x.Set(w)
	if sp, err := identify(t, x, podA, nil); err != nil || sp.RunID != "u1" || sp.runCap != 500 || !sp.capped {
		t.Fatalf("span %+v, %v", sp, err)
	}
	if sp, err := identify(t, x, podB, nil); err != nil || sp.RunID != "" || sp.capped {
		t.Fatalf("span %+v, %v", sp, err)
	}
}

// A run with no ended connection for more than the TTL keeps its total and its cap while its pod is
// in the index. After its last pod leaves, the meter keeps the total for the TTL.
func TestRunMeterKeepsActiveRun(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	x := NewPodIndex()
	m := NewRunMeter()
	m.TTL, m.Now = time.Hour, func() time.Time { return now }
	m.Active, x.RunGone = x.HasRun, m.Gone
	p := agentPod(pod1, podA)
	p.Spec.Containers = []corev1.Container{{Name: agentContainer,
		Env: []corev1.EnvVar{{Name: RunIDEnv, Value: testRunID}, {Name: RunCapEnv, Value: "100"}}}}
	x.Set(p)
	m.Add(&Span{RunID: testRunID, BytesIn: 60, BytesOut: 40})
	other := func() { m.Add(&Span{RunID: otherRun, BytesIn: 1}) }

	// 2 prunes, each after more than the TTL with no connection of the run.
	for range 2 {
		now = now.Add(3 * time.Hour)
		other()
	}
	sp, err := identify(t, x, podA, nil)
	if err != nil || m.Total(testRunID) != 100 || m.Admit(&sp) {
		t.Fatalf("the total is %d, the span is %+v, %v: want the total and the cap", m.Total(testRunID), sp, err)
	}

	// The pod leaves after a long time with no prune. The TTL starts then.
	now = now.Add(3 * time.Hour)
	x.Set(func() *corev1.Pod { q := p.DeepCopy(); q.Status.Phase = corev1.PodSucceeded; return q }())
	if x.HasRun(testRunID) {
		t.Fatal("an ended pod keeps its run in the index")
	}
	now = now.Add(2 * time.Minute)
	other()
	if m.Total(testRunID) != 100 {
		t.Fatalf("the total is %d after the pod left, want 100", m.Total(testRunID))
	}
	now = now.Add(time.Hour)
	other()
	if m.Total(testRunID) != 0 {
		t.Fatalf("the total is %d after the TTL, want 0", m.Total(testRunID))
	}
}

// The index counts the pods of each run, also a pod with no IP, until the last pod leaves.
func TestPodIndexRuns(t *testing.T) {
	x := NewPodIndex()
	var gone []string
	x.RunGone = func(id string) { gone = append(gone, id) }
	withRun := func(name, ip string) *corev1.Pod {
		p := agentPod(name, ip)
		p.Spec.Containers = []corev1.Container{{Name: agentContainer, Env: []corev1.EnvVar{{Name: RunIDEnv, Value: testRunID}}}}
		return p
	}
	pending := withRun("a1-run-pending", "")
	pending.Status.Phase = corev1.PodPending
	x.Set(pending)
	x.Set(withRun(pod1, podA))
	x.Set(withRun(pod1, podA))
	if !x.HasRun(testRunID) || x.HasRun(otherRun) {
		t.Fatal("the index does not have the run")
	}
	x.Delete(ns, pod1)
	if !x.HasRun(testRunID) || len(gone) != 0 {
		t.Fatalf("the run left with a pod in the index: %v", gone)
	}
	x.Delete(ns, "a1-run-pending")
	if x.HasRun(testRunID) || len(gone) != 1 || gone[0] != testRunID {
		t.Fatalf("got %v, want the run to leave one time", gone)
	}
}
