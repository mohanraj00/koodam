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

// Package startguard waits until the NetworkPolicy of a pod is active. The Kubernetes API
// does not show when the network plugin applies a policy. Thus the first init container of the pod
// makes two connections to the egress proxy again and again: one that the policy permits and one
// that the policy forbids.
package startguard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	// Quiet is the time without a break in which the permitted connection works and the forbidden
	// connection does not.
	Quiet = 2 * time.Second
	// OpenLimit is the limit of the time in which the forbidden connection works.
	OpenLimit = time.Minute
	// ExitOpen is the exit code of the command for ErrOpen. The controller reads it.
	ExitOpen = 3

	// The permitted connection has the shorter limit. Thus a slow network does not look like a
	// policy that blocks the forbidden connection.
	permittedLimit = 250 * time.Millisecond
	forbiddenLimit = 500 * time.Millisecond
	pause          = 100 * time.Millisecond
	logPeriod      = 30 * time.Second
)

// ErrOpen is the result if the policy is not active at OpenLimit.
var ErrOpen = errors.New("the NetworkPolicy of this pod does not block the health port of the egress proxy. " +
	"Possible causes: the network plugin does not enforce NetworkPolicy, extraEgress or a different NetworkPolicy " +
	"permits this port, or the plugin uses the policy of a different pod, for example of an ended pod that had the " +
	"same IP address. If no policy is intended, set egressProxy.startGuard.enabled to false in the chart")

// Config has the two addresses and the connection function. Connect opens and closes one
// connection before ctx ends.
type Config struct {
	Permitted, Forbidden string
	Connect              func(ctx context.Context, addr string) error
	Log                  io.Writer
}

// Wait returns nil after Permitted answered and Forbidden did not for the time Quiet. While
// Permitted does not answer, it waits until ctx ends, because the test shows nothing. Only the time in
// which Forbidden answers counts for OpenLimit. It counts also if Permitted does not answer, because the
// answer shows that the proxy is alive.
func Wait(ctx context.Context, c Config) error {
	var quiet, logged time.Time
	var open time.Duration
	for {
		start := time.Now()
		permitted, forbidden := c.round(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
		switch {
		case !permitted:
			quiet = time.Time{}
			if forbidden {
				break
			}
			if logged.IsZero() || start.Sub(logged) >= logPeriod {
				logged = start
				_, _ = fmt.Fprintf(c.Log, "The guard cannot connect to the egress proxy at %s. It tries again.\n", c.Permitted)
			}
		case forbidden:
			quiet = time.Time{}
		case quiet.IsZero():
			quiet = start
		}
		if !quiet.IsZero() && time.Since(quiet) >= Quiet {
			_, _ = fmt.Fprintln(c.Log, "The NetworkPolicy of the pod is active.")
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
		if forbidden {
			if open += time.Since(start); open >= OpenLimit {
				return ErrOpen
			}
		}
	}
}

// round makes the two connections at the same time.
func (c Config) round(ctx context.Context) (permitted, forbidden bool) {
	try := func(addr string, limit time.Duration) bool {
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		return c.Connect(ctx, addr) == nil
	}
	done := make(chan bool, 1)
	go func() { done <- try(c.Permitted, permittedLimit) }()
	forbidden = try(c.Forbidden, forbiddenLimit)
	return <-done, forbidden
}
