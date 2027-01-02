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
	"strings"
	"testing"
)

const callerLimitsValues = `gateway: {mode: bundled}
egressProxy: {enabled: true, clusterIP: 10.96.0.50, networkPolicy: {enabled: false}}
workspace: {networkPolicy: {namespaces: [shop]}}
apps:
  enabled: true
  claimCheck:
    issuer: https://issuer.example.com
    audience: shop
    tenantClaim: tenant
    jwks: '{"keys":[{"kty":"EC"}]}'
`

// Each part of the path of the caller label comes with one value, and none comes without it.
func TestCallerLimits(t *testing.T) {
	parts := []string{"- --app-claim-caller-limits\n", "- --send-caller\n", "  koodam_callers.py: |\n",
		"  callbacks:\n", "- koodam_callers.handler\n", "allow_dynamic_callback_disabling: false"}
	off, err := helmTemplate(t, callerLimitsValues)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range parts {
		if strings.Contains(off, s) {
			t.Errorf("the default install has %q", s)
		}
	}
	const on = "tenants.callerLimits=true"
	out, err := helmTemplate(t, callerLimitsValues, on, "gateway.bundled.guard.enabled=true")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range parts {
		if strings.Count(out, s) != 1 {
			t.Errorf("the install has %q %d times, want 1", s, strings.Count(out, s))
		}
	}
	// A hook that refuses a call before the label goes lets the label get into a record.
	if strings.Index(out, "- koodam_callers.handler") > strings.Index(out, "- koodam_guard.handler") {
		t.Error("the caller hook is not the first hook")
	}
	for _, missing := range []string{"gateway.mode=existing,gateway.url=http://gateway.example.com",
		"egressProxy.enabled=false", "apps.enabled=false", "apps.claimCheck.issuer=",
		"apps.claimCheck.tenantClaim=", "apps.claimCheck.tenantToken=false"} {
		if out, err := helmTemplate(t, callerLimitsValues, on, missing); err == nil ||
			!strings.Contains(out, "tenants.callerLimits needs") {
			t.Errorf("with %s: got the error %v: %s", missing, err, out)
		}
	}
}
