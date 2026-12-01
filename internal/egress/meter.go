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
	"sync/atomic"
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
	// RunAtCapEnv has the action of the proxy at the cap of the run. With the value AtCapClose, the
	// proxy closes the open connections of the run at the cap. With each other value, and with no
	// value, the open connections continue.
	RunAtCapEnv = "KOODAM_EGRESS_AT_CAP"
	// AtCapClose is the value of RunAtCapEnv that closes the open connections of a run at its cap.
	AtCapClose = "Close"
	// RunCapSplitEnv says how the proxy replicas apply the cap of the run. With the value
	// CapSplitReplicas, each replica applies the cap divided by the count of the replicas. With each
	// other value, and with no value, each replica applies the full cap.
	RunCapSplitEnv = "KOODAM_EGRESS_CAP_SPLIT"
	// CapSplitReplicas is the value of RunCapSplitEnv that divides the cap of a run between the
	// proxy replicas.
	CapSplitReplicas = "Replicas"
	// agentContainer is the name of the agent container of a run pod.
	agentContainer = "agent"
)

// ReasonEgressBytesCap is the reason of a connection that the proxy refuses or closes, because the
// egress bytes of the run are at the cap of the run or more.
const ReasonEgressBytesCap = "EgressBytesCap"

// DefaultTotalTTL is the time that the meter keeps the total of a run after its last change.
const DefaultTotalTTL = 24 * time.Hour

// copyChunk is the maximum of the bytes that the proxy moves for a connection of a run in one
// step of a copy: the buffer of io.Copy and of httputil.ReverseProxy. The meter counts a step
// after the step, and no step starts after the meter stopped the connection. Thus a run can go
// above its cap by at most copyChunk for each direction of each open connection.
const copyChunk = 32 << 10

// RunMeter counts the egress bytes of each Agent run, by the run ID of the identified pod. It
// counts the bytes of a connection during the copy. Its methods are safe for concurrent use. A nil
// meter counts nothing and refuses nothing.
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
	// Replicas is the count of the proxy replicas. Each replica counts only its own connections.
	// For a run that divides its cap between the replicas, each replica applies the cap divided by
	// Replicas. Then the sum of the replicas is not more than the cap. For each other run, each
	// replica applies the full cap. A value less than 1 is 1.
	Replicas int

	mu     sync.Mutex
	totals map[string]*runTotal
	pruned time.Time
}

type runTotal struct {
	bytes int64
	seen  time.Time
	// open are the open connections of the run on this proxy.
	open map[*runConn]struct{}
}

// errEgressCap is the error of a copy step after the meter stopped the connection at the cap.
var errEgressCap = errors.New("the egress bytes of the run are at the cap")

// runConn is one open connection of a run. The meter mutex guards counted.
type runConn struct {
	m *RunMeter
	t *runTotal
	// limit is the part of the cap of the run for this proxy. It is -1 for a run with no cap.
	limit int64
	// closeAtCap is true if the proxy closes the connection when the total of the run is at limit.
	closeAtCap bool
	// stop ends the connection.
	stop func()
	// counted are the bytes of the connection that are in the total of the run.
	counted int64
	// cut is true after the meter stopped the connection at the cap.
	cut atomic.Bool
}

// stopped is true after the meter stopped the connection at the cap. The proxy then moves no more
// bytes of the connection: a copy step that starts after the stop fails with errEgressCap. The
// close of the connection comes later, in a different goroutine.
func (c *runConn) stopped() bool { return c != nil && c.cut.Load() }

// NewRunMeter returns an empty meter.
func NewRunMeter() *RunMeter { return &RunMeter{totals: map[string]*runTotal{}} }

func (m *RunMeter) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Limit is the part of the cap of the run of sp for this proxy. For a run that divides its cap
// between the replicas, it is the cap divided by Replicas. For each other run, it is the full cap.
// It is -1 if the run has no cap.
func (m *RunMeter) Limit(sp *Span) int64 {
	switch {
	case !sp.capped:
		return -1
	case sp.splitCap:
		return sp.runCap / int64(max(m.Replicas, 1))
	}
	return sp.runCap
}

// Open starts the count of a new connection of the run of sp. If ok is false, the total of the run
// is at Limit or more, and the proxy must refuse the connection. If not, the proxy counts the bytes
// with sp.count during the copy, and calls end when the connection ends, before it writes the
// span. If the run closes its connections at the cap, the meter calls stop when the total of the
// run comes to Limit. Then end gives the span the result denied and the reason
// ReasonEgressBytesCap. With each result, sp.RunBytes gets the total of the run, so that the span
// log has the totals after a restart of the proxy.
func (m *RunMeter) Open(sp *Span, stop func()) (end func(), ok bool) {
	if m == nil || sp.RunID == "" {
		return func() {}, true
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prune(now)
	t := m.totals[sp.RunID]
	if t == nil {
		t = &runTotal{open: map[*runConn]struct{}{}}
		m.totals[sp.RunID] = t
	}
	t.seen = now
	limit := m.Limit(sp)
	if limit >= 0 && t.bytes >= limit {
		sp.RunBytes = t.bytes
		return func() {}, false
	}
	c := &runConn{m: m, t: t, limit: limit, closeAtCap: sp.closeAtCap && limit >= 0, stop: stop}
	t.open[c] = struct{}{}
	sp.conn = c
	return func() { c.end(sp) }, true
}

// count adds n bytes of the connection to the total of its run. If the total is then at the limit
// of a connection of the run that closes at the cap, count stops that connection.
func (c *runConn) count(n int) {
	if c == nil || n <= 0 {
		return
	}
	c.m.mu.Lock()
	c.t.bytes += int64(n)
	c.counted += int64(n)
	var stops []func()
	for o := range c.t.open {
		if o.closeAtCap && !o.cut.Load() && c.t.bytes >= o.limit {
			o.cut.Store(true)
			stops = append(stops, o.stop)
		}
	}
	c.m.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
}

// end removes the connection from the meter. It sets the part of the connection in the total to
// the bytes of sp, and writes the total of the run to sp.RunBytes. Thus after end, the total of
// the run is the sum of the bytes of its spans, also for bytes that count did not get.
func (c *runConn) end(sp *Span) {
	now := c.m.now()
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	d := max(sp.BytesIn, 0) + max(sp.BytesOut, 0) - c.counted
	c.t.bytes = max(c.t.bytes+d, 0)
	c.counted += d
	delete(c.t.open, c)
	c.t.seen = now
	sp.RunBytes = c.t.bytes
	if c.cut.Load() {
		sp.Result, sp.Reason = ResultDenied, ReasonEgressBytesCap
	}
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
// active run or of a run with an open connection stays, and its TTL starts again. The caller holds m.mu.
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
		if len(t.open) > 0 || m.Active != nil && m.Active(id) {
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
