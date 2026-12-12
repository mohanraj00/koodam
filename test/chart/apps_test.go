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
	"errors"
	"slices"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// The values that many tests set.
const (
	setApps        = "apps.enabled=true"
	setTenantClaim = "apps.claimCheck.tenantClaim=tenant"
	trueValue      = "true"
)

// The chart installs the App parts only if apps.enabled is true. The default install has no App
// CRD, no App grant and no App controller.

func TestAppsOnlyIfEnabled(t *testing.T) {
	const flag, role = "--apps-enabled", "koodam-app-manager-role"
	off, err := helmTemplate(t, "")
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, off)
	}
	// The default install has the admission policy of the Hold, but not the one of the AppVersion.
	for _, s := range []string{flag, role, "appversions.core.koodam.dev", "httproutes", "--egress-proxy-namespace",
		"name: koodam-appversion"} {
		if strings.Contains(off, s) {
			t.Errorf("the default install has %q", s)
		}
	}

	// With no conversion webhook, the templates have only the App CRDs.
	on, err := helmTemplate(t, "", setApps, "conversion.enabled=false")
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, on)
	}
	crds := objects(t, on, "CustomResourceDefinition")
	if len(crds) != 3 {
		t.Fatalf("got %d CRDs in the templates, want the App, the AppVersion and the TenantQuota", len(crds))
	}
	for _, crd := range crds {
		if !strings.Contains(crd, "helm.sh/resource-policy: keep") {
			t.Error("an App CRD does not have the keep policy")
		}
	}
	const policy = "ValidatingAdmissionPolicy"
	appVersion := func(docs []string) int {
		n := 0
		for _, doc := range docs {
			if strings.Contains(doc, "name: koodam-appversion\n") {
				n++
			}
		}
		return n
	}
	if appVersion(objects(t, on, policy)) != 1 || appVersion(objects(t, on, policy+"Binding")) != 1 {
		t.Error("the install with apps.enabled does not have the admission policy and its binding")
	}
	const binding = "ClusterRoleBinding"
	if !strings.Contains(on, flag) || len(objects(t, on, binding)) <= len(objects(t, off, binding)) {
		t.Error("the install with apps.enabled has no App controller or no App role binding")
	}
	// With no egress proxy, the manager gets no selector of the proxy pods.
	if strings.Contains(on, "--egress-proxy-namespace") {
		t.Error("the manager has --egress-proxy-namespace with no egress proxy")
	}
}

func TestAppsAPIServerEgress(t *testing.T) {
	const values = proxyValues + `
apps:
  apiServerEgress:
  - to:
    - ipBlock:
        cidr: 192.0.2.1/32
    ports:
    - protocol: TCP
      port: 6443
`
	const flag = "--app-api-server-egress="
	const arg = flag + `[{"ports":[{"port":6443,"protocol":"TCP"}],"to":[{"ipBlock":{"cidr":"192.0.2.1/32"}}]}]`
	for _, tc := range []struct {
		name, values, scope, expression string
		apps, flag                      bool
	}{
		{name: "shared proxy rules only", values: proxyValues, apps: true, expression: "false"},
		{name: "App rules", values: values, apps: true, flag: true, expression: trueValue},
		{name: "App rules with namespace scope", values: values, apps: true, flag: true,
			scope: "zone.namespaces={shop}", expression: `request.namespace in ["koodam-system","shop"]`},
		{name: "Apps disabled", values: values},
	} {
		t.Run(tc.name, func(t *testing.T) {
			set := []string{"workspace.networkPolicy.namespaces={shop}"}
			if tc.apps {
				set = append(set, setApps)
			}
			if tc.scope != "" {
				set = append(set, tc.scope)
			}
			out := render(t, tc.values, set...)
			deps := decode[appsv1.Deployment](t, out, "Deployment", "koodam-controller-manager")
			if len(deps) != 1 {
				t.Fatalf("got %d manager Deployments, want 1", len(deps))
			}
			args := deps[0].Spec.Template.Spec.Containers[0].Args
			argIndex := slices.IndexFunc(args, func(a string) bool { return strings.HasPrefix(a, flag) })
			if found := argIndex >= 0; found != tc.flag {
				t.Errorf("manager flag present: got %v, want %v", found, tc.flag)
			} else if found && args[argIndex] != arg {
				t.Errorf("got manager argument %q, want %q", args[argIndex], arg)
			}
			policies := decode[admissionv1.ValidatingAdmissionPolicy](t, out, "ValidatingAdmissionPolicy", "koodam-appversion")
			if !tc.apps && len(policies) == 0 {
				return
			}
			if !tc.apps || len(policies) != 1 {
				t.Fatalf("got %d AppVersion admission policies with apps.enabled=%v", len(policies), tc.apps)
			}
			for _, variable := range policies[0].Spec.Variables {
				if variable.Name == "apiServerEgress" && variable.Expression == tc.expression {
					return
				}
			}
			t.Errorf("want apiServerEgress expression %q, got %v", tc.expression, policies[0].Spec.Variables)
		})
	}
	for _, set := range []string{"egressProxy.enabled=false", "apps.sharedResources=false"} {
		out, err := helmTemplate(t, values, setApps, "workspace.networkPolicy.namespaces={shop}", set)
		if err == nil || !strings.Contains(out, "apps.apiServerEgress needs egressProxy.enabled and apps.sharedResources") {
			t.Errorf("the chart accepts App API server egress with %s: %v", set, err)
		}
	}
}

// With the egress proxy, the manager gets the selector of the proxy pods, and the policy of the
// proxy permits the App pods.
func TestAppsWithEgressProxy(t *testing.T) {
	set := []string{"egressProxy.enabled=true", "egressProxy.clusterIP=10.96.0.50",
		"egressProxy.networkPolicy.apiServer[0].ports[0].port=6443"}
	off, err := helmTemplate(t, "", set...)
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, off)
	}
	if strings.Contains(off, "koodam.dev/app\n") {
		t.Error("the policy of the proxy permits App pods with apps.enabled false")
	}
	// The proxy gives an App pod an identity only in a named namespace, so the chart refuses the
	// Apps with the proxy and no namespace.
	apps := slices.Concat(set, []string{setApps, "apps.ingressNamespaces={gateway-system,edge}"})
	if out, err := helmTemplate(t, "", apps...); err == nil ||
		!strings.Contains(out, "workspace.networkPolicy.namespaces must have each namespace of the Apps") {
		t.Errorf("the Apps with the proxy and no namespace are accepted: %v", err)
	}
	on, err := helmTemplate(t, "", slices.Concat(apps, []string{"workspace.networkPolicy.namespaces={shop}"})...)
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, on)
	}
	if !strings.Contains(on, `"--namespaces=shop"`) {
		t.Error("the proxy does not watch the namespace of the Apps")
	}
	for _, s := range []string{"--egress-proxy-namespace=koodam-system",
		"--egress-proxy-pod-labels=app.kubernetes.io/component=egress-proxy,app.kubernetes.io/instance=koodam," +
			"app.kubernetes.io/name=koodam", "key: koodam.dev/app\n",
		"--app-ingress-namespaces=gateway-system,edge"} {
		if !strings.Contains(on, s) {
			t.Errorf("the install with apps.enabled and the egress proxy does not have %q", s)
		}
	}
}

// The claim check of the Apps is off by default. With an issuer, the manager gets the claim flags
// and the JWKS file, and a new JWKS starts the manager again.
func TestAppClaimCheck(t *testing.T) {
	const flag, jwks = "--app-claim-issuer", `{"keys":[{"kty":"EC"}]}`
	set := []string{setApps, "apps.claimCheck.issuer=https://issuer.example.com",
		"apps.claimCheck.audience=shop", setTenantClaim}
	// The claim check needs the egress proxy.
	const proxy = "egressProxy: {enabled: true, clusterIP: 10.96.0.50, networkPolicy: {enabled: false}}\n" +
		"workspace: {networkPolicy: {namespaces: [shop]}}\n"
	off, err := helmTemplate(t, "", setApps)
	if err != nil || strings.Contains(off, flag) || strings.Contains(off, "app-claim-jwks") {
		t.Fatalf("the install with no issuer has the claim check: %v", err)
	}
	// The issuer has no effect while the Apps are off.
	if out, err := helmTemplate(t, "", set[1:]...); err != nil || strings.Contains(out, flag) {
		t.Errorf("the install with no Apps has the claim check: %v", err)
	}
	if out, err := helmTemplate(t, proxy, set...); err == nil ||
		!strings.Contains(out, "apps.claimCheck.jwks is necessary") {
		t.Errorf("an issuer with no JWKS is accepted: %v", err)
	}
	if out, err := helmTemplate(t, proxy, set[0], set[1], "apps.claimCheck.jwks=x"); err == nil ||
		!strings.Contains(out, "apps.claimCheck.audience is necessary") {
		t.Errorf("an issuer with no audience is accepted: %v", err)
	}
	values := "apps:\n  claimCheck:\n    jwks: '" + jwks + "'\n"
	// With no egress proxy, a version has no NetworkPolicy, and a pod of the cluster can call the
	// app container with no claim. The chart refuses the issuer.
	if out, err := helmTemplate(t, values, set...); err == nil ||
		!strings.Contains(out, "apps.claimCheck needs egressProxy.enabled") {
		t.Errorf("an issuer with no egress proxy is accepted: %v", err)
	}
	on, err := helmTemplate(t, proxy+values, set...)
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, on)
	}
	for _, s := range []string{`"--app-claim-issuer=https://issuer.example.com"`, `"--app-claim-audience=shop"`,
		`"--app-claim-caller-claim=sub"`, `"--app-claim-tenant-claim=tenant"`,
		"--app-claim-jwks-file=/etc/koodam/app-claim/jwks.json", "checksum/app-claim-jwks:", "kty"} {
		if !strings.Contains(on, s) {
			t.Errorf("the install with an issuer does not have %q", s)
		}
	}
	const headers = "--app-claim-headers"
	if strings.Contains(on, headers) {
		t.Error("the install with no claim headers has the flag")
	}
	on, err = helmTemplate(t, proxy+values+
		"    claimHeaders: [{claim: roles, header: Koodam-Claim-Roles, required: true}]\n", set...)
	want := `"` + headers + `=[{\"claim\":\"roles\",\"header\":\"Koodam-Claim-Roles\",\"required\":true}]"`
	if err != nil || !strings.Contains(on, want) {
		t.Errorf("the manager does not get the claim headers: %v", err)
	}
}

// With a claim check and a tenant claim, the tenant token is on by default. The manager and the
// proxy get their flags together, and the proxy can read the AppVersions of each App namespace.
func TestAppTenantToken(t *testing.T) {
	const values = "egressProxy: {enabled: true, clusterIP: 10.96.0.50, networkPolicy: {enabled: false}}\n" +
		"workspace: {networkPolicy: {namespaces: [shop, bank]}}\n" +
		"apps:\n  claimCheck:\n    jwks: '{\"keys\":[{\"kty\":\"EC\"}]}'\n"
	base := []string{setApps, "apps.claimCheck.issuer=https://issuer.example.com", "apps.claimCheck.audience=shop"}
	for name, c := range map[string]struct {
		set []string
		on  bool
	}{
		"a tenant claim":                     {[]string{setTenantClaim}, true},
		"no tenant claim":                    {nil, false},
		"a tenant claim with the switch off": {[]string{setTenantClaim, "apps.claimCheck.tenantToken=false"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := helmTemplate(t, values, append(base, c.set...)...)
			if err != nil {
				t.Fatalf("helm template failed: %v\n%s", err, out)
			}
			if strings.Contains(out, `"--app-claim-tenant-token=true"`) != c.on ||
				strings.Contains(out, `"--app-claim-tenant-token=false"`) == c.on {
				t.Errorf("the manager flag of the tenant token must be %v", c.on)
			}
			deps := decode[appsv1.Deployment](t, out, "Deployment", proxyName)
			if slices.Contains(deps[0].Spec.Template.Spec.Containers[0].Args, "--tenant-tokens") != c.on {
				t.Errorf("the proxy flag --tenant-tokens must be %v", c.on)
			}
			roles := decode[rbacv1.Role](t, out, "Role", proxyName)
			if len(roles) != 2 {
				t.Fatalf("got %d proxy Roles, want 2", len(roles))
			}
			for _, r := range roles {
				if !c.on {
					checkPodRules(t, r.Rules)
					continue
				}
				checkPodRules(t, r.Rules[:1])
				if len(r.Rules) != 2 || !slices.Equal(r.Rules[1].APIGroups, []string{"core.koodam.dev"}) ||
					!slices.Equal(r.Rules[1].Resources, []string{"appversions"}) ||
					!slices.Equal(r.Rules[1].Verbs, []string{"get", "list", "watch"}) {
					t.Errorf("the proxy Role in %s must have get, list and watch on appversions: %+v", r.Namespace, r.Rules)
				}
			}
		})
	}
	// With no Apps, the proxy has no tenant token flag and no AppVersion rule.
	out := render(t, proxyValues, "workspace.networkPolicy.namespaces={dev-a}", setTenantClaim,
		"apps.claimCheck.issuer=https://issuer.example.com")
	if strings.Contains(out, "--tenant-tokens") {
		t.Error("the install with no Apps has the tenant token of the proxy")
	}
	// The manager role reads the AppVersions also with no Apps. The proxy roles must not.
	var rules []rbacv1.PolicyRule
	for _, r := range decode[rbacv1.Role](t, out, "Role", proxyName) {
		rules = append(rules, r.Rules...)
	}
	for _, name := range []string{proxyName, proxyName + "-holds"} {
		for _, r := range decode[rbacv1.ClusterRole](t, out, "ClusterRole", name) {
			rules = append(rules, r.Rules...)
		}
	}
	for _, r := range rules {
		if slices.Contains(r.Resources, "appversions") {
			t.Errorf("a proxy role of the install with no Apps has an AppVersion rule: %+v", r)
		}
	}
}

// claimChartValues is an install with Apps and no claim check, and claimChartIssuer adds the issuer.
const (
	claimChartValues = "egressProxy: {enabled: true, clusterIP: 10.96.0.50, networkPolicy: {enabled: false}}\n" +
		"workspace: {networkPolicy: {namespaces: [shop]}}\n" +
		"apps:\n  enabled: true\n  ingressNamespaces: [gateway-system]\n  claimCheck:\n" +
		"    audience: shop\n    jwks: '{\"keys\":[{\"kty\":\"EC\"}]}'\n"
	claimChartIssuer = "    issuer: https://issuer.example.com\n"
)

// With an issuer, the chart makes the namespace of the check pods, with a default deny and with
// the grants of the controller that apply only there. With no issuer, it makes none of them.
func TestAppClaimNamespace(t *testing.T) {
	const name = "koodam-system-checks"
	const base, claim = claimChartValues, claimChartValues + claimChartIssuer
	off, err := helmTemplate(t, base)
	if err != nil || len(objects(t, off, "Namespace")) != 0 || strings.Contains(off, "--app-claim-namespace") {
		t.Fatalf("the install with no issuer has the check namespace: %v", err)
	}
	on, err := helmTemplate(t, claim)
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, on)
	}
	namespaces := objects(t, on, "Namespace")
	if len(namespaces) != 1 || !strings.Contains(namespaces[0], "name: "+name+"\n") ||
		!strings.Contains(namespaces[0], "pod-security.kubernetes.io/enforce: restricted") ||
		!strings.Contains(on, `"--app-claim-namespace=`+name+`"`) {
		t.Errorf("the check namespace is not correct: %v", namespaces)
	}
	in := func(kind string) string {
		var found []string
		for _, doc := range objects(t, on, kind) {
			if strings.Contains(doc, "namespace: "+name+"\n") {
				found = append(found, doc)
			}
		}
		if len(found) != 1 {
			t.Fatalf("the check namespace has %d objects of the kind %s, want 1", len(found), kind)
		}
		return found[0]
	}
	var policy networkingv1.NetworkPolicy
	if err := yaml.Unmarshal([]byte(in("NetworkPolicy")), &policy); err != nil {
		t.Fatal(err)
	}
	if s := policy.Spec; len(s.PodSelector.MatchLabels)+len(s.PodSelector.MatchExpressions) != 0 ||
		len(s.Ingress)+len(s.Egress) != 0 || len(s.PolicyTypes) != 2 {
		t.Errorf("the policy of the check namespace is not a default deny: %+v", s)
	}
	var account corev1.ServiceAccount
	if err := yaml.Unmarshal([]byte(in("ServiceAccount")), &account); err != nil {
		t.Fatal(err)
	}
	if account.AutomountServiceAccountToken == nil || *account.AutomountServiceAccountToken {
		t.Error("the ServiceAccount of the check pods mounts a token")
	}
	var role rbacv1.Role
	var binding rbacv1.RoleBinding
	if err := errors.Join(yaml.Unmarshal([]byte(in("Role")), &role),
		yaml.Unmarshal([]byte(in("RoleBinding")), &binding)); err != nil {
		t.Fatal(err)
	}
	// Only the manager has a grant in the namespace.
	if len(role.Rules) != 3 || binding.RoleRef.Name != role.Name || len(binding.Subjects) != 1 ||
		binding.Subjects[0].Name != "koodam-controller-manager" {
		t.Errorf("the grants of the check namespace are not correct: %+v, %+v", role.Rules, binding)
	}
	for _, r := range role.Rules {
		if slices.Contains(r.Verbs, "*") || slices.Contains(r.Resources, "*") {
			t.Errorf("the grant of the check namespace has a wildcard: %+v", r)
		}
	}
}

// The chart refuses a check namespace that is open to other pods or users: the namespace of the
// install, of an App or of the Gateway.
func TestAppClaimNamespaceValue(t *testing.T) {
	const claim = claimChartValues + claimChartIssuer
	for _, used := range []string{"koodam-system", "shop", "gateway-system"} {
		if out, err := helmTemplate(t, claim, "apps.claimCheck.namespace="+used); err == nil ||
			!strings.Contains(out, "apps.claimCheck.namespace must not be") {
			t.Errorf("the check namespace %q is accepted: %v", used, err)
		}
	}
	if out, err := helmTemplate(t, claim, "apps.claimCheck.namespace=koodam-checks"); err != nil ||
		!strings.Contains(out, `"--app-claim-namespace=koodam-checks"`) {
		t.Errorf("the value of the check namespace has no effect: %v", err)
	}
}
