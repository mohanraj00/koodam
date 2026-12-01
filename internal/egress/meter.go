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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authenticationclient "k8s.io/client-go/kubernetes/typed/authentication/v1"
)

// The env variables of the agent container of an Agent run. The controller sets them, and the
// values must agree with internal/controller. The proxy reads the last value of each name, as the
// kubelet does.
const (
	// RunIDEnv has the run ID of the Agent, which is its UID.
	RunIDEnv = "KOODAM_RUN_ID"
	// RunCapEnv has the egress byte cap of the run, as a decimal integer.
	RunCapEnv = "KOODAM_EGRESS_BYTES_CAP"
	// agentContainer is the name of the agent container of a run pod.
	agentContainer = "agent"
)

// ReasonEgressBytesCap is the reason of a connection that the proxy refuses, because the egress
// bytes of the run are at the cap of the run or more.
const ReasonEgressBytesCap = "EgressBytesCap"

// DefaultTotalTTL is the time that the meter keeps the total of a run after its last change.
const DefaultTotalTTL = 24 * time.Hour

// RunMeter counts the egress bytes of each Agent run, by the run ID of the identified pod. A
// connection counts when it ends. Its methods are safe for concurrent use. A nil meter counts
// nothing and refuses nothing.
type RunMeter struct {
	// TTL is the time that the meter keeps a total after its last change. The default is
	// DefaultTotalTTL.
	TTL time.Duration
	// Now gives the time. The default is time.Now.
	Now func() time.Time
	// Active is true if a pod of the run is still in the pod index. The meter keeps the total of an
	// active run, because a run can have no connection for longer than the TTL. Gone starts the
	// TTL when the run has no pod. If Active is nil, the TTL starts at the last change of the total.
	Active func(runID string) bool

	mu     sync.Mutex
	totals map[string]*runTotal
	pruned time.Time
}

type runTotal struct {
	bytes int64
	seen  time.Time
}

// NewRunMeter returns an empty meter.
func NewRunMeter() *RunMeter { return &RunMeter{totals: map[string]*runTotal{}} }

func (m *RunMeter) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Admit is false if the run of sp has a cap, and the total of the run is at the cap or more. The
// proxy then refuses the new connection. An open connection of the run continues.
func (m *RunMeter) Admit(sp *Span) bool {
	if m == nil || sp.RunID == "" || !sp.capped {
		return true
	}
	return m.Total(sp.RunID) < sp.runCap
}

// Add adds the bytes of sp in the two directions to the total of its run. It writes the new total
// of the run to sp.RunBytes, so that the span log has the totals after a restart of the proxy.
func (m *RunMeter) Add(sp *Span) {
	if m == nil || sp.RunID == "" {
		return
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prune(now)
	t := m.totals[sp.RunID]
	if t == nil {
		t = &runTotal{}
		m.totals[sp.RunID] = t
	}
	t.bytes += max(sp.BytesIn, 0) + max(sp.BytesOut, 0)
	t.seen = now
	sp.RunBytes = t.bytes
}

// Gone starts the TTL of the total of the run again. The pod index calls it when the last pod of
// the run leaves the index, so the controller can read the total at the revoke.
func (m *RunMeter) Gone(runID string) {
	if m == nil {
		return
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if t := m.totals[runID]; t != nil {
		t.seen = now
	}
}

// Total returns the egress bytes of the run on this proxy. A run with no connection has 0.
func (m *RunMeter) Total(runID string) int64 {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if t := m.totals[runID]; t != nil {
		return t.bytes
	}
	return 0
}

// prune removes the totals with no change in the TTL, at most one time each minute. A total of an
// active run stays, and its TTL starts again. The caller holds m.mu.
func (m *RunMeter) prune(now time.Time) {
	if now.Sub(m.pruned) < time.Minute {
		return
	}
	m.pruned = now
	ttl := m.TTL
	if ttl <= 0 {
		ttl = DefaultTotalTTL
	}
	for id, t := range m.totals {
		if m.Active != nil && m.Active(id) {
			t.seen = now
			continue
		}
		if now.Sub(t.seen) > ttl {
			delete(m.totals, id)
		}
	}
}

// RunTotal is the answer of the totals handler.
type RunTotal struct {
	RunID       string `json:"runID"`
	EgressBytes int64  `json:"egressBytes"`
}

// TotalsAudience is the default audience of the token of a totals request.
const TotalsAudience = "koodam-egress-proxy"

// TotalsPath is the path prefix of the totals handler. The path of a run is TotalsPath + run ID.
const TotalsPath = "/runs/"

// Handler serves GET TotalsPath + run ID with the RunTotal of the run. Each request needs a bearer
// token that authorize accepts. Without a token, the answer is 401. If authorize refuses the token,
// the answer is 403. The handler never writes the token to an answer or a log.
func (m *RunMeter) Handler(authorize func(ctx context.Context, token string) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || strings.TrimSpace(token) == "" {
			http.Error(w, "a bearer token is necessary", http.StatusUnauthorized)
			return
		}
		if err := authorize(r.Context(), strings.TrimSpace(token)); err != nil {
			http.Error(w, "the token is not permitted", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "only GET is permitted", http.StatusMethodNotAllowed)
			return
		}
		id, ok := strings.CutPrefix(r.URL.Path, TotalsPath)
		if !ok || id == "" || strings.Contains(id, "/") || len(id) > 63 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(RunTotal{RunID: id, EgressBytes: m.Total(id)})
	})
}

// errTokenRefused is the error of a token that the token review does not accept. It has no text
// of the token or of the review.
var errTokenRefused = errors.New("the token review refused the token")

// TokenReviewer accepts only a token of User for Audience. The API server checks the token with a
// TokenReview. The proxy needs create on tokenreviews.
type TokenReviewer struct {
	Reviews authenticationclient.TokenReviewInterface
	// Audience is the audience that the token must have. A token for the API server does not have
	// it, so the proxy never gets a token that the API server accepts.
	Audience string
	// User is the user name that the token must have, for example
	// system:serviceaccount:koodam-system:koodam-controller-manager.
	User string
}

// Authorize returns nil if the API server accepts the token for Audience, and the token is a token
// of User.
func (v TokenReviewer) Authorize(ctx context.Context, token string) error {
	if v.Reviews == nil || v.Audience == "" || v.User == "" {
		return errTokenRefused
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	review, err := v.Reviews.Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{v.Audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return errors.New("the token review failed")
	}
	s := review.Status
	if !s.Authenticated || s.Error != "" || s.User.Username != v.User || !slices.Contains(s.Audiences, v.Audience) {
		return errTokenRefused
	}
	return nil
}
