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

package startguard

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const proxyAddr, healthAddr = "10.0.0.1:3128", "10.0.0.1:8081"

// run runs the guard with a clock of the test. state gives the result of the two connections at a
// time after the start: proxy is true if the proxy port answers, and open is true if the health
// port answers. It gives back the error and the time of the end.
func run(t *testing.T, limit time.Duration, state func(time.Duration) (proxy, open bool)) (time.Duration, string, error) {
	t.Helper()
	var took time.Duration
	var out strings.Builder
	var err error
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		connect := func(ctx context.Context, addr string) error {
			proxy, open := state(time.Since(start))
			if (addr == proxyAddr && proxy) || (addr == healthAddr && open) {
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		}
		err = Wait(ctx, Config{Permitted: proxyAddr, Forbidden: healthAddr, Connect: connect, Log: &out})
		took = time.Since(start)
	})
	return took, out.String(), err
}

// The container ends only after the policy blocks the health port for the full quiet time.
func TestWaitEndsAfterThePolicyIsActive(t *testing.T) {
	for _, active := range []time.Duration{0, 300 * time.Millisecond, 5 * time.Second, 40 * time.Second} {
		took, _, err := run(t, time.Minute, func(at time.Duration) (bool, bool) { return true, at < active })
		if err != nil {
			t.Fatalf("active at %s: got the error %v", active, err)
		}
		if took < active+Quiet || took > active+Quiet+2*time.Second {
			t.Errorf("active at %s: the guard ended after %s, want %s plus at most 2 s", active, took, active+Quiet)
		}
	}
}

// One open connection starts the quiet time again.
func TestWaitStartsTheQuietTimeAgain(t *testing.T) {
	const last = 1500 * time.Millisecond
	took, _, err := run(t, time.Minute, func(at time.Duration) (bool, bool) { return true, at >= time.Second && at < last })
	if err != nil || took < last+Quiet {
		t.Fatalf("the guard ended after %s with %v, want %s or more", took, err, last+Quiet)
	}
}

// A blocked health port shows nothing while the proxy port is also not reachable.
func TestWaitForTheProxy(t *testing.T) {
	const up = 10 * time.Minute
	took, out, err := run(t, time.Hour, func(at time.Duration) (bool, bool) { return at >= up, false })
	if err != nil || took < up+Quiet || took > up+Quiet+2*time.Second {
		t.Fatalf("the guard ended after %s with %v, want %s", took, err, up+Quiet)
	}
	if !strings.Contains(out, "cannot connect to the egress proxy") || strings.Count(out, "\n") > 30 {
		t.Errorf("the log is wrong: %d lines, %q", strings.Count(out, "\n"), out)
	}
}

// With no policy that blocks the health port, the guard ends with an error that names the causes.
func TestWaitWithNoActivePolicy(t *testing.T) {
	took, _, err := run(t, time.Hour, func(time.Duration) (bool, bool) { return true, true })
	if !errors.Is(err, ErrOpen) || took < OpenLimit || took > OpenLimit+2*time.Second {
		t.Fatalf("the guard ended after %s with %v, want ErrOpen after %s", took, err, OpenLimit)
	}
	for _, want := range []string{"network plugin", "extraEgress", "ended pod", "egressProxy.startGuard.enabled"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error %q does not name %s", err, want)
		}
	}
}

// The time with no proxy is not a part of the limit, so the reason stays correct.
func TestOpenLimitNeedsTheProxy(t *testing.T) {
	const down = 5 * time.Minute
	took, _, err := run(t, time.Hour, func(at time.Duration) (bool, bool) { return at >= down, at >= down })
	if !errors.Is(err, ErrOpen) || took < down+OpenLimit {
		t.Fatalf("the guard ended after %s with %v, want ErrOpen after %s", took, err, down+OpenLimit)
	}
}

// An answer of the health port shows that the proxy is alive. If the proxy port does not answer at
// the same time, then the pod has a wrong policy, and the proxy is not the cause.
func TestOpenLimitWithABlockedProxyPort(t *testing.T) {
	took, out, err := run(t, time.Hour, func(time.Duration) (bool, bool) { return false, true })
	if !errors.Is(err, ErrOpen) || took < OpenLimit || took > OpenLimit+2*time.Second || strings.Contains(out, "cannot connect") {
		t.Fatalf("the guard ended after %s with %v and the log %q, want ErrOpen after %s", took, err, out, OpenLimit)
	}
}

// Only the time in which the health port answers counts for the limit. A proxy port that answers with
// breaks is not a sign of an open policy.
func TestOpenLimitCountsOnlyAnOpenPort(t *testing.T) {
	_, out, err := run(t, 10*time.Minute, func(at time.Duration) (bool, bool) { return at%(2*time.Second) < time.Second, false })
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(out, "cannot connect") {
		t.Fatalf("the guard ended with %v and the log %q, want no ErrOpen", err, out)
	}
}

func TestWaitStopsWithTheContext(t *testing.T) {
	if took, _, err := run(t, 3*time.Second, func(time.Duration) (bool, bool) { return false, false }); !errors.Is(err,
		context.DeadlineExceeded) || took > 4*time.Second {
		t.Fatalf("the guard ended after %s with %v", took, err)
	}
}
