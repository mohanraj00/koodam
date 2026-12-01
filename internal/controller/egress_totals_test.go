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

package controller

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestProxyTotals(t *testing.T) {
	const (
		token    = "controller-token"
		runID    = "0b5d2a51-run"
		totalsNS = "proxy-ns"
	)
	answer := `{"runID":"` + runID + `","egressBytes":21}`
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token || r.URL.Path != "/runs/"+runID {
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	host, p, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	srvPort, _ := strconv.Atoi(p)
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"koodam.test/proxy": "totals"}
	proxyPod := func(name string, phase corev1.PodPhase, ready corev1.ConditionStatus, l map[string]string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: totalsNS, Labels: l},
			Status: corev1.PodStatus{Phase: phase, PodIP: host,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}}}
	}
	rd := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(
		proxyPod("proxy-a", corev1.PodRunning, corev1.ConditionTrue, labels),
		proxyPod("proxy-b", corev1.PodRunning, corev1.ConditionTrue, labels),
		proxyPod("proxy-not-ready", corev1.PodRunning, corev1.ConditionFalse, labels),
		proxyPod("proxy-pending", corev1.PodPending, corev1.ConditionTrue, labels),
		proxyPod("other", corev1.PodRunning, corev1.ConditionTrue, map[string]string{"koodam.test/proxy": "no"}),
	).Build()
	totals := ProxyTotals{Reader: rd, Namespace: totalsNS, PodLabels: labels, Port: srvPort, TokenFile: tokenFile}
	ctx := context.Background()

	// The 2 ready proxy pods have the same address in this test. Each gives 21. A pod that is not
	// ready and not ended can have counts, so the read gives the sum and a retry error.
	n, err := totals.RunBytes(ctx, runID)
	var partial *PartialTotalsError
	if !errors.As(err, &partial) || n != 42 {
		t.Fatalf("got %d, %v, want 42 and a partial error", n, err)
	}
	slices.Sort(partial.Pods)
	if !slices.Equal(partial.Pods, []string{"proxy-not-ready", "proxy-pending"}) {
		t.Fatalf("got the pods %v that are not ready", partial.Pods)
	}

	// A deleted or ended proxy pod lost its totals. The read skips it.
	deleted := proxyPod("proxy-deleted", corev1.PodRunning, corev1.ConditionFalse, labels)
	deleted.DeletionTimestamp, deleted.Finalizers = &metav1.Time{Time: time.Now()}, []string{"test/hold"}
	readyOnly := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(
		proxyPod("proxy-a", corev1.PodRunning, corev1.ConditionTrue, labels),
		proxyPod("proxy-b", corev1.PodRunning, corev1.ConditionTrue, labels),
		proxyPod("proxy-failed", corev1.PodFailed, corev1.ConditionFalse, labels),
		proxyPod("proxy-succeeded", corev1.PodSucceeded, corev1.ConditionFalse, labels),
		deleted,
	).Build()
	ready := totals
	ready.Reader = readyOnly
	if n, err := ready.RunBytes(ctx, runID); err != nil || n != 42 {
		t.Fatalf("got %d, %v, want 42 with the deleted and ended pods skipped", n, err)
	}

	tests := []struct {
		name   string
		status int
		answer string
		runID  string
		token  string
	}{
		{"a refused token", http.StatusOK, answer, runID, "other-token"},
		{"an error status", http.StatusInternalServerError, answer, runID, token},
		{"another run", http.StatusOK, `{"runID":"run-2","egressBytes":21}`, runID, token},
		{"a negative total", http.StatusOK, `{"runID":"` + runID + `","egressBytes":-1}`, runID, token},
		{"a body that is too large", http.StatusOK, answer + strings.Repeat(" ", maxTotalBody), runID, token},
		{"a body that is not JSON", http.StatusOK, "controller-token", runID, token},
	}
	for _, tc := range tests {
		status, answer = tc.status, tc.answer
		if err := os.WriteFile(tokenFile, []byte(tc.token), 0o600); err != nil {
			t.Fatal(err)
		}
		n, err := ready.RunBytes(ctx, tc.runID)
		if err == nil || n != 0 {
			t.Errorf("%s: got %d, %v, want an error", tc.name, n, err)
			continue
		}
		if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "other-token") {
			t.Errorf("%s: the error has the token: %v", tc.name, err)
		}
	}

	if err := os.Remove(tokenFile); err != nil {
		t.Fatal(err)
	}
	if _, err := ready.RunBytes(ctx, runID); err == nil {
		t.Fatal("a read with no token file passed")
	}
}
