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

package chart

import (
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
)

// Only the manager gets the list, and the chart refuses an App with no limit or no check pods.
func TestAnonymousApps(t *testing.T) {
	const prefix = "--app-claim-anonymous="
	item := func(fields string) string {
		return protectedValues + "apps:\n  claimCheck: {jwks: '{\"keys\":[]}'}\n  anonymous:\n  - {" + fields + "}\n"
	}
	const noLimit = "needs app, maxBodyBytes and requestsPerSecond"
	claim := []string{setApps, setClaimIssuer, setClaimAud}
	const valid = "app: dev/counts, maxBodyBytes: 10485760, requestsPerSecond: 0.5"
	out := render(t, item(valid), claim...)
	const want = prefix + `[{"app":"dev/counts","maxBodyBytes":10485760,"requestsPerSecond":0.5}]`
	if d := decode[appsv1.Deployment](t, out, "Deployment", "koodam-controller-manager"); len(d) != 1 ||
		!slices.Contains(d[0].Spec.Template.Spec.Containers[0].Args, want) {
		t.Error("the manager does not get the list")
	}
	if strings.Count(out, prefix) != 1 {
		t.Error("a different container gets the list")
	}
	none := render(t, protectedValues+"apps: {claimCheck: {jwks: '{\"keys\":[]}'}}\n", claim...)
	if strings.Contains(none, prefix) {
		t.Error("the chart has the flag with no App")
	}
	for name, c := range map[string]struct {
		fields, message string
		set             []string
	}{
		"no issuer":     {valid, "apps.anonymous needs apps.enabled", claim[:1]},
		"Apps are off":  {valid, "apps.anonymous needs apps.enabled", claim[1:]},
		"no body limit": {"app: dev/counts, requestsPerSecond: 1", noLimit, claim},
		"no rate":       {"app: dev/counts, maxBodyBytes: 9", noLimit, claim},
		"no App name":   {"maxBodyBytes: 9, requestsPerSecond: 1", noLimit, claim},
	} {
		if out, err := helmTemplate(t, item(c.fields), c.set...); err == nil || !strings.Contains(out, c.message) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
