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
	"maps"
	"slices"
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	componentLabel = "app.kubernetes.io/component"
	// The policies of the bundled gateway and of its database.
	gatewayPolicy, databasePolicy = "koodam-litellm", "koodam-postgres"
	policyIngress, proxyComponent = "Ingress", "egress-proxy"
)

// sources gives back a name for each peer of the one ingress rule of a policy, and the port. The
// name is the component or the label key, with "*/" before it for a peer in each namespace.
func sources(t *testing.T, np networkingv1.NetworkPolicy) ([]string, string) {
	t.Helper()
	if !slices.Equal(np.Spec.PolicyTypes, []networkingv1.PolicyType{policyIngress}) || len(np.Spec.Ingress) != 1 ||
		len(np.Spec.Ingress[0].Ports) != 1 {
		t.Fatalf("%s: got the spec %+v, want one ingress rule with one port", np.Name, np.Spec)
	}
	names := make([]string, 0, len(np.Spec.Ingress[0].From))
	for _, p := range np.Spec.Ingress[0].From {
		if p.PodSelector == nil {
			t.Fatalf("%s: the peer %+v admits each pod", np.Name, p)
		}
		name := p.PodSelector.MatchLabels[componentLabel]
		if name == "" {
			name = p.PodSelector.MatchLabels["control-plane"]
		}
		for _, e := range p.PodSelector.MatchExpressions {
			if e.Operator == metav1.LabelSelectorOpExists {
				name = e.Key
			}
		}
		if p.NamespaceSelector != nil {
			name = strings.Join(slices.Sorted(maps.Values(p.NamespaceSelector.MatchLabels)), ",") + "*/" + name
		}
		names = append(names, name)
	}
	return names, string(*np.Spec.Ingress[0].Ports[0].Protocol) + "/" + np.Spec.Ingress[0].Ports[0].Port.String()
}

// The policy of the bundled gateway admits only the parts of Koodam, and the policy of the database
// admits only the gateway.
func TestGatewayNetworkPolicies(t *testing.T) {
	const controller, spend = "controller-manager", "spend-api"
	const extra = "gateway: {bundled: {networkPolicy: {extraFrom: [{namespaceSelector: {matchLabels: " +
		"{kubernetes.io/metadata.name: tools}}, podSelector: {matchLabels: {app.kubernetes.io/component: client}}}]}}}\n"
	for name, tc := range map[string]struct {
		values string
		set    []string
		want   []string
	}{
		"no proxy": {want: []string{controller, spend, "*/" + agentLabel, "*/" + workspaceLabel}},
		"no proxy, Apps": {set: []string{setApps},
			want: []string{controller, spend, "*/" + agentLabel, "*/" + workspaceLabel, "*/koodam.dev/app"}},
		"proxy": {values: proxyValues, want: []string{controller, spend, proxyComponent}},
		"proxy, Apps": {values: proxyValues, set: []string{setApps, "workspace.networkPolicy.namespaces={shop,bank}"},
			want: []string{controller, spend, proxyComponent}},
		"more sources": {values: proxyValues + extra,
			want: []string{controller, spend, proxyComponent, "tools*/client"}},
	} {
		out := render(t, tc.values, append([]string{"gateway.mode=bundled"}, tc.set...)...)
		for part, want := range map[string]struct {
			sources []string
			port    string
		}{litellmContainer: {tc.want, "TCP/4000"}, "postgres": {[]string{litellmContainer}, "TCP/5432"}} {
			list := decode[networkingv1.NetworkPolicy](t, out, "NetworkPolicy", "koodam-"+part)
			if len(list) != 1 || list[0].Namespace != releaseNS ||
				list[0].Spec.PodSelector.MatchLabels[componentLabel] != part {
				t.Fatalf("%s: got the policies %+v, want one policy of the %s pods", name, list, part)
			}
			if got, port := sources(t, list[0]); !slices.Equal(got, want.sources) || port != want.port {
				t.Errorf("%s: %s admits %v on %s, want %v on %s", name, part, got, port, want.sources, want.port)
			}
		}
	}
	// The chart has no policy for a gateway that it does not install.
	out := render(t, "", "gateway.mode=existing", "gateway.url=http://gateway.example.com")
	for _, name := range []string{gatewayPolicy, databasePolicy} {
		if n := len(decode[networkingv1.NetworkPolicy](t, out, "NetworkPolicy", name)); n != 0 {
			t.Errorf("the existing mode has %d policies with the name %s", n, name)
		}
	}
}
