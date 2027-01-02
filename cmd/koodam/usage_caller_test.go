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

package main

import (
	"slices"
	"strings"
	"testing"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

func callerQuota(name, tenant string, ready bool, count int64,
	uses ...corev1beta1.TenantCallerUse) *corev1beta1.TenantQuota {
	q := tenantQuota(name, tenant, "", "1", 9, ready, false)
	q.Spec.Callers = &corev1beta1.TenantCallerLimits{}
	q.Status.Callers, q.Status.CallerCount = uses, count
	return q
}

func TestUsageByCaller(t *testing.T) {
	use := func(caller, spend string, requests int64, exceeded bool) corev1beta1.TenantCallerUse {
		return corev1beta1.TenantCallerUse{Caller: caller, Spend: spend, Requests: requests, Exceeded: exceeded}
	}
	other := callerQuota("other-namespace", "zeta", true, 1, use("outside", "9", 9, false))
	other.Namespace = otherName
	noEnd := callerQuota("no-end", "gamma", true, 1, use("u-5", "0", 1, false))
	noEnd.Status.PeriodEnd = nil
	kube := newKube(t, nil,
		callerQuota("b", "beta", true, 1, use("u-3\n\x1b[2J", "0.01", 2, false)),
		callerQuota("a", "alpha", true, 5, use("u-2", "0.2", 3, true),
			use("u-1", "0.1", 1, false), use("bad", "x", 1, false)),
		callerQuota("old", "delta", false, 1, use("u-4", "0.5", 5, false)),
		tenantQuota("plain", "epsilon", "", "1", 1, true, false), noEnd, other)
	conn := func() (*env, error) { return &env{kube: kube, namespace: testNS}, nil }
	out, errOut, err := runUsageBy(conn, byFlag, byCaller)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"TENANT CALLER REQUESTS SPEND EXCEEDED PERIOD-END SOURCE",
		"alpha u-2 3 0.2000 USD yes 2026-11-26T00:00:00Z source: gateway",
		"alpha u-1 1 0.1000 USD no 2026-11-26T00:00:00Z source: gateway",
		// A caller label with a line break and an escape sequence goes into quotes.
		`beta "u-3\n\x1b[2J" 2 0.0100 USD no 2026-11-26T00:00:00Z source: gateway`,
		"gamma u-5 1 0.0000 USD no - source: gateway",
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := range lines {
		lines[i] = strings.Join(strings.Fields(lines[i]), " ")
	}
	if !slices.Equal(lines, want) {
		t.Errorf("table:\n%s\nwant:\n%s", out, strings.Join(want, "\n"))
	}
	wantNote := "note: TenantQuotas with callers that are not Ready: 1. The condition Ready has the cause. " +
		"They are not in the table.\n" +
		"note: callers with a spend that is not a number: 1. They are not in the table.\n" +
		"note: callers that are not in the status: 2. The status has the callers with the highest spend.\n"
	if errOut != wantNote {
		t.Errorf("stderr: got %q, want %q", errOut, wantNote)
	}
}

func TestUsageByCallerWithNoUsage(t *testing.T) {
	kube := newKube(t, nil, tenantQuota("plain", "alpha", "", "1", 1, true, false))
	out, errOut, err := runUsageBy(func() (*env, error) {
		return &env{kube: kube, namespace: testNS}, nil
	}, byFlag, byCaller)
	if err != nil || errOut != "" || out != "No caller usage in the TenantQuotas of namespace "+testNS+".\n" {
		t.Errorf("got out %q, stderr %q, error %v", out, errOut, err)
	}
}
