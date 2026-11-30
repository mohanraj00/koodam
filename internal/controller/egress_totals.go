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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// egressCapEnv is the env variable of the agent container with the egress byte cap of the run. It
// must agree with internal/egress.
const egressCapEnv = "KOODAM_EGRESS_BYTES_CAP"

// EgressTotals reads the egress bytes of a run from the egress proxy.
type EgressTotals interface {
	RunBytes(ctx context.Context, runID string) (int64, error)
}

// maxTotalBody is the maximum size of the body of a totals answer.
const maxTotalBody = 4096

// ProxyTotals reads the total of a run from each ready egress proxy pod, and adds them. Each proxy
// pod counts only the connections that it received. A proxy pod that restarted lost its totals; its
// span log keeps them. The controller lists the pods with its pods list rule.
type ProxyTotals struct {
	// Reader lists the proxy pods. It is the API reader, because the cache has no pods.
	Reader client.Reader
	// Namespace and PodLabels select the proxy pods.
	Namespace string
	PodLabels map[string]string
	// Port is the private totals port of the proxy pods.
	Port int
	// TokenFile has the projected ServiceAccount token of the controller for the audience of the
	// proxy. The kubelet changes the file before the token expires, so each read uses the file.
	TokenFile string
	// Client sends the requests. The default has a time limit of 10 seconds.
	Client *http.Client
}

// errTotals is the error of a totals read that failed, with no text of the answer.
var errTotals = errors.New("the egress proxy did not give the run total")

// RunBytes returns the sum of the totals of the run on each ready proxy pod.
func (t ProxyTotals) RunBytes(ctx context.Context, runID string) (int64, error) {
	pods := &corev1.PodList{}
	if err := t.Reader.List(ctx, pods, client.InNamespace(t.Namespace), client.MatchingLabels(t.PodLabels)); err != nil {
		return 0, err
	}
	raw, err := os.ReadFile(t.TokenFile)
	if err != nil {
		return 0, fmt.Errorf("the controller cannot read its token for the egress proxy: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	hc := t.Client
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	var sum int64
	for i := range pods.Items {
		p := &pods.Items[i]
		if !podReady(p) {
			continue
		}
		u := url.URL{Scheme: "http", Host: net.JoinHostPort(p.Status.PodIP, strconv.Itoa(t.Port)),
			Path: "/runs/" + runID}
		n, err := readTotal(ctx, hc, u.String(), token, runID)
		if err != nil {
			return 0, fmt.Errorf("%w: pod %s: %w", errTotals, p.Name, err)
		}
		sum += n
	}
	return sum, nil
}

// podReady is true for a running pod with an IP, no deletion timestamp and the condition Ready.
func podReady(p *corev1.Pod) bool {
	if p.Status.Phase != corev1.PodRunning || p.Status.PodIP == "" || p.DeletionTimestamp != nil {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// readTotal reads one totals answer. The error never has the token or the body of the answer.
func readTotal(ctx context.Context, hc *http.Client, target, token, runID string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := hc.Do(req)
	if err != nil {
		return 0, errors.New("the request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("the status is %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTotalBody+1))
	if err != nil || len(body) > maxTotalBody {
		return 0, errors.New("the answer cannot be read")
	}
	var total struct {
		RunID       string `json:"runID"`
		EgressBytes int64  `json:"egressBytes"`
	}
	if err := json.Unmarshal(body, &total); err != nil || total.RunID != runID || total.EgressBytes < 0 {
		return 0, errors.New("the answer is not valid")
	}
	return total.EgressBytes, nil
}
