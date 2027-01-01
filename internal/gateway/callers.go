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
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"time"
)

// CallerLimits gives the limits for each caller of one customer.
type CallerLimits struct {
	// Period is the length of one period: 1 hour or 24 hours.
	Period time.Duration
	// Requests is the maximum count of model calls of one caller in one period. 0 gives no limit.
	Requests int64
	// Spend is the maximum spend of one caller in one period. 0 gives no limit.
	Spend float64
}

// CallerUse is the use of one caller in the current period.
type CallerUse struct {
	Caller   string
	Requests int64
	Spend    float64
	// Exceeded shows that the caller is at a limit, and that the gateway refuses its model calls.
	Exceeded bool
}

// CallersUsage is the use of the callers of one customer in the current period.
type CallersUsage struct {
	// PeriodEnd is the time when the gateway starts the next period.
	PeriodEnd time.Time
	// Count is the number of all callers with a model call in the period.
	Count int64
	// Callers has the callers with the highest spend, and the highest spend is first. The gateway
	// has a maximum for this list, so it can be shorter than Count.
	Callers []CallerUse
}

// ErrNoCallerHook is the error when the gateway has no hook that counts the callers.
var ErrNoCallerHook = errors.New("gateway: the gateway has no caller hook")

// ErrCallersNotFound is the CallersUsage error when the gateway has no limits for the callers of the
// customer.
var ErrCallersNotFound = errors.New("gateway: the customer has no limits for its callers")

func callersPath(id string) string {
	return "/koodam/callers?customer=" + url.QueryEscape(id)
}

// SetCallers implements Customers.
func (l *LiteLLM) SetCallers(ctx context.Context, id string, c CallerLimits) error {
	body := map[string]any{}
	switch c.Period {
	case time.Hour:
		body["period"] = "Hour"
	case 24 * time.Hour:
		body["period"] = "Day"
	}
	if id == "" || len(body) == 0 || c.Requests < 0 || c.Spend < 0 || math.IsNaN(c.Spend) || math.IsInf(c.Spend, 0) {
		return errors.New("litellm: a customer ID, a period of 1h or 24h and caller limits of 0 or more are required")
	}
	if c.Requests > 0 {
		body["requests"] = c.Requests
	}
	if c.Spend > 0 {
		body["spend"] = c.Spend
	}
	err := l.do(ctx, http.MethodPut, callersPath(id), body, "", nil)
	// The hook has no 404 for this call. Thus a 404 shows that the gateway does not have the route.
	if isStatus(err, http.StatusNotFound) {
		return ErrNoCallerHook
	}
	return err
}

// CallersUsage implements Customers.
func (l *LiteLLM) CallersUsage(ctx context.Context, id string) (CallersUsage, error) {
	var out struct {
		PeriodEnd int64 `json:"periodEnd"`
		Count     int64 `json:"count"`
		Callers   []struct {
			Caller   string  `json:"caller"`
			Requests int64   `json:"requests"`
			Spend    float64 `json:"spend"`
		} `json:"callers"`
		Exceeded []string `json:"exceeded"`
	}
	err := l.do(ctx, http.MethodGet, callersPath(id), nil, "", &out)
	if isStatus(err, http.StatusNotFound) {
		return CallersUsage{}, ErrCallersNotFound
	}
	if err != nil {
		return CallersUsage{}, err
	}
	if out.PeriodEnd <= 0 || out.Count < int64(len(out.Callers)) {
		return CallersUsage{}, errors.New("litellm: the answer of the caller hook is not valid")
	}
	exceeded := make(map[string]bool, len(out.Exceeded))
	for _, c := range out.Exceeded {
		exceeded[c] = true
	}
	u := CallersUsage{PeriodEnd: time.Unix(out.PeriodEnd, 0).UTC(), Count: out.Count}
	for _, c := range out.Callers {
		u.Callers = append(u.Callers, CallerUse{Caller: c.Caller, Requests: c.Requests, Spend: c.Spend, Exceeded: exceeded[c.Caller]})
	}
	return u, nil
}

// DeleteCallers implements Customers. A gateway with no caller hook has no limits to delete.
func (l *LiteLLM) DeleteCallers(ctx context.Context, id string) error {
	err := l.do(ctx, http.MethodDelete, callersPath(id), nil, "", nil)
	if isStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}
