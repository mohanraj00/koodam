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
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"
)

const (
	proxyName = "koodam-egress-proxy"
	releaseNS = "koodam-system"
)

// proxyValues turn on the proxy with a fixed ClusterIP and an API server rule.
const proxyValues = `
egressProxy:
  enabled: true
  clusterIP: 10.96.0.50
  networkPolicy:
    apiServer:
    - to:
      - ipBlock:
          cidr: 172.18.0.2/32
      ports:
      - protocol: TCP
        port: 6443
`

// decode returns the rendered objects of one kind with the given name.
func decode[T any](t *testing.T, out, kind, name string) []T {
	t.Helper()
	var got []T
	for _, doc := range objects(t, out, kind) {
		var meta struct{ Metadata struct{ Name string } }
		if err := yaml.Unmarshal([]byte(doc), &meta); err != nil {
			t.Fatal(err)
		}
		if meta.Metadata.Name != name {
			continue
		}
		var o T
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatal(err)
		}
		got = append(got, o)
	}
	return got
}

func render(t *testing.T, values string, set ...string) string {
	t.Helper()
	out, err := helmTemplate(t, values, set...)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	return out
}

// checkPodRules makes sure that the rules give only get, list and watch on pods.
func checkPodRules(t *testing.T, rules []rbacv1.PolicyRule) {
	t.Helper()
	if len(rules) != 1 || !slices.Equal(rules[0].APIGroups, []string{""}) ||
		!slices.Equal(rules[0].Resources, []string{"pods"}) ||
		!slices.Equal(rules[0].Verbs, readVerbs) {
		t.Fatalf("got the rules %+v, want get, list and watch on pods", rules)
	}
}

func TestEgressProxyDefaultIsOff(t *testing.T) {
	out := render(t, "")
	if strings.Contains(out, "egress-proxy") {
		t.Fatal("the default values render an egress proxy object")
	}
}

func TestEgressProxy(t *testing.T) {
	out := render(t, proxyValues)

	if sas := decode[corev1.ServiceAccount](t, out, "ServiceAccount", proxyName); len(sas) != 1 ||
		sas[0].Namespace != releaseNS {
		t.Fatalf("got the ServiceAccounts %+v, want 1 in koodam-system", sas)
	}
	svcs := decode[corev1.Service](t, out, "Service", proxyName)
	if len(svcs) != 1 || svcs[0].Spec.ClusterIP != "10.96.0.50" {
		t.Fatalf("got the Services %+v, want 1 on 10.96.0.50", svcs)
	}
	deps := decode[appsv1.Deployment](t, out, "Deployment", proxyName)
	if len(deps) != 1 {
		t.Fatalf("got %d proxy Deployments, want 1", len(deps))
	}
	pod := deps[0].Spec.Template.Spec
	if pod.ServiceAccountName != proxyName || pod.SecurityContext == nil ||
		pod.SecurityContext.RunAsNonRoot == nil || !*pod.SecurityContext.RunAsNonRoot {
		t.Fatalf("the pod spec is wrong: %+v", pod)
	}
	if sel := deps[0].Spec.Selector.MatchLabels; !maps.Equal(sel, svcs[0].Spec.Selector) ||
		!maps.Equal(sel, deps[0].Spec.Template.Labels) {
		t.Fatalf("the Service selector %v, the Deployment selector %v and the pod labels %v do not agree",
			svcs[0].Spec.Selector, sel, deps[0].Spec.Template.Labels)
	}
	c := pod.Containers[0]
	if !slices.Equal(c.Command, []string{"/egress-proxy"}) {
		t.Fatalf("got the command %q", c.Command)
	}
	if c.LivenessProbe.HTTPGet.Path != "/healthz" || c.ReadinessProbe.HTTPGet.Path != "/readyz" ||
		!slices.Contains(c.Args, "--probe-address=:8084") {
		t.Fatalf("the probes do not agree with the probe address: %q", c.Args)
	}
	for _, want := range []string{"--listen=:3128", "--gateway-url=http://koodam-litellm.koodam-system.svc:4000",
		"--http-ports=80", "--connect-ports=443", "--answer-ip=10.96.0.50",
		"--cluster-dns=kube-dns.kube-system.svc.cluster.local:53", "--cluster-domain=cluster.local",
		"--tls-listen=:8443", "--http-listen=:8080"} {
		if !slices.Contains(c.Args, want) {
			t.Errorf("the args %q have no %q", c.Args, want)
		}
	}
	sc := c.SecurityContext
	if sc == nil || !*sc.ReadOnlyRootFilesystem || *sc.AllowPrivilegeEscalation ||
		!slices.Equal(sc.Capabilities.Drop, []corev1.Capability{dropAll}) {
		t.Fatalf("the container security context is not restricted: %+v", sc)
	}

	crs := decode[rbacv1.ClusterRole](t, out, "ClusterRole", proxyName)
	if len(crs) != 1 {
		t.Fatalf("got %d proxy ClusterRoles, want 1", len(crs))
	}
	checkPodRules(t, crs[0].Rules)
	crbs := decode[rbacv1.ClusterRoleBinding](t, out, "ClusterRoleBinding", proxyName)
	if len(crbs) != 1 || crbs[0].Subjects[0].Name != proxyName || crbs[0].Subjects[0].Namespace != releaseNS {
		t.Fatalf("got the ClusterRoleBindings %+v", crbs)
	}
	if roles := decode[rbacv1.Role](t, out, "Role", proxyName); len(roles) != 0 {
		t.Fatalf("got %d proxy Roles with no namespace, want 0", len(roles))
	}
}

func TestEgressProxyPorts(t *testing.T) {
	out := render(t, proxyValues)
	svcs := decode[corev1.Service](t, out, "Service", proxyName)
	deps := decode[appsv1.Deployment](t, out, "Deployment", proxyName)
	if len(svcs) != 1 || len(deps) != 1 {
		t.Fatalf("got %d Services and %d Deployments, want 1 of each", len(svcs), len(deps))
	}
	ports := make([]string, 0, len(svcs[0].Spec.Ports))
	for _, sp := range svcs[0].Spec.Ports {
		ports = append(ports, fmt.Sprintf("%s/%d->%s", sp.Protocol, sp.Port, sp.TargetPort.String()))
	}
	if !slices.Equal(ports, []string{"TCP/3128->proxy", "UDP/53->dns", "TCP/53->dns-tcp",
		"TCP/443->tls", "TCP/80->http", "TCP/8081->8081", "TCP/8083->policy-test"}) {
		t.Fatalf("got the Service ports %q", ports)
	}
	c := deps[0].Spec.Template.Spec.Containers[0]
	// Each Service target port is a container port with the same protocol.
	for _, sp := range svcs[0].Spec.Ports {
		if !slices.ContainsFunc(c.Ports, func(cp corev1.ContainerPort) bool {
			return cp.Protocol == sp.Protocol && (cp.Name == sp.TargetPort.String() ||
				int(cp.ContainerPort) == sp.TargetPort.IntValue())
		}) {
			t.Errorf("the container has no %s port %q", sp.Protocol, sp.TargetPort.String())
		}
	}
}

func TestEgressProxyNetworkPolicy(t *testing.T) {
	nps := policies(t, render(t, proxyValues))
	if len(nps) != 1 || nps[0].Name != proxyName {
		t.Fatalf("got %d NetworkPolicies, want the proxy policy only", len(nps))
	}
	ing := nps[0].Spec.Ingress
	if len(ing) != 3 || len(ing[1].From) != 0 || len(ing[1].Ports) != 3 ||
		ing[1].Ports[0].Port.IntValue() != 8084 || ing[1].Ports[1].Port.IntValue() != 8081 ||
		ing[1].Ports[2].Port.IntValue() != 8083 {
		t.Fatalf("got the ingress rules %+v, want the pod ports, the probe port, the two test ports and the totals port", ing)
	}
	// Only the controller pods of the release namespace get the totals port.
	totals := ing[2]
	if len(totals.Ports) != 1 || totals.Ports[0].Port.IntValue() != 8082 || len(totals.From) != 1 ||
		totals.From[0].NamespaceSelector != nil || totals.From[0].PodSelector == nil ||
		totals.From[0].PodSelector.MatchLabels["control-plane"] != "controller-manager" {
		t.Fatalf("got the totals rule %+v, want the controller pods on port 8082 only", totals)
	}
	podPorts := make([]string, 0, len(ing[0].Ports))
	for _, np := range ing[0].Ports {
		podPorts = append(podPorts, fmt.Sprintf("%s/%d", *np.Protocol, np.Port.IntValue()))
	}
	if !slices.Equal(podPorts, []string{"TCP/3128", "UDP/5353", "TCP/5353", "TCP/8443", "TCP/8080"}) {
		t.Fatalf("the pods can use the ports %q, want the proxy and DNS ports", podPorts)
	}
	named := render(t, proxyValues, "workspace.networkPolicy.namespaces={egress-a,egress-b}")
	for _, from := range decode[networkingv1.NetworkPolicy](t, named, "NetworkPolicy", proxyName)[0].Spec.Ingress[0].From {
		if e := from.NamespaceSelector.MatchExpressions; len(e) != 1 || e[0].Key != corev1.LabelMetadataName ||
			e[0].Operator != metav1.LabelSelectorOpIn || !slices.Equal(e[0].Values, []string{"egress-a", "egress-b"}) {
			t.Fatalf("the proxy admits the namespaces %+v, want egress-a and egress-b only", from.NamespaceSelector)
		}
	}
	keys := make([]string, 0, len(ing[0].From))
	for _, from := range ing[0].From {
		if from.NamespaceSelector == nil || from.PodSelector == nil || len(from.PodSelector.MatchExpressions) != 1 {
			t.Fatalf("the proxy port peer %+v does not select pods by a label", from)
		}
		keys = append(keys, from.PodSelector.MatchExpressions[0].Key)
	}
	if !slices.Equal(keys, []string{agentLabel, workspaceLabel}) {
		t.Fatalf("the proxy port is open to %q, want the Agent and Workspace pods only", keys)
	}
	egress := nps[0].Spec.Egress
	// DNS, the bundled gateway, the API server and the public internet.
	if len(egress) != 4 || egress[2].To[0].IPBlock.CIDR != "172.18.0.2/32" {
		t.Fatalf("got the egress rules %+v", egress)
	}
	checkPublicRule(t, egress[3], 80, 443)
}

func TestEgressProxyNamespaces(t *testing.T) {
	out := render(t, proxyValues, "workspace.networkPolicy.namespaces={dev-a,dev-b}")
	roles := decode[rbacv1.Role](t, out, "Role", proxyName)
	if len(roles) != 2 || roles[0].Namespace != "dev-a" || roles[1].Namespace != "dev-b" {
		t.Fatalf("got %d proxy Roles, want 1 in dev-a and 1 in dev-b", len(roles))
	}
	for _, r := range roles {
		checkPodRules(t, r.Rules)
	}
	rbs := decode[rbacv1.RoleBinding](t, out, "RoleBinding", proxyName)
	if len(rbs) != 2 {
		t.Fatalf("got %d proxy RoleBindings, want 2", len(rbs))
	}
	for i, rb := range rbs {
		if rb.Namespace != roles[i].Namespace || rb.RoleRef.Kind != "Role" || rb.RoleRef.Name != proxyName ||
			len(rb.Subjects) != 1 || rb.Subjects[0].Kind != "ServiceAccount" ||
			rb.Subjects[0].Name != proxyName || rb.Subjects[0].Namespace != releaseNS {
			t.Fatalf("the RoleBinding %+v does not bind the proxy ServiceAccount to the Role", rb)
		}
	}
	if crs := decode[rbacv1.ClusterRole](t, out, "ClusterRole", proxyName); len(crs) != 0 {
		t.Fatal("the proxy has a ClusterRole, but the namespaces are known")
	}
	if crbs := decode[rbacv1.ClusterRoleBinding](t, out, "ClusterRoleBinding", proxyName); len(crbs) != 0 {
		t.Fatal("the proxy has a ClusterRoleBinding, but the namespaces are known")
	}
	deps := decode[appsv1.Deployment](t, out, "Deployment", proxyName)
	if !slices.Contains(deps[0].Spec.Template.Spec.Containers[0].Args, "--namespaces=dev-a,dev-b") {
		t.Fatal("the proxy does not watch only the known namespaces")
	}
}

func TestEgressProxyRefusesBadValues(t *testing.T) {
	for want, values := range map[string]string{
		"clusterIP":    "egressProxy: {enabled: true, networkPolicy: {enabled: false}}",
		"apiServer":    "egressProxy: {enabled: true, clusterIP: 10.96.0.50}",
		"httpPorts":    "egressProxy: {enabled: true, clusterIP: 10.96.0.50, httpPorts: null}",
		"connectPorts": "egressProxy: {enabled: true, clusterIP: 10.96.0.50, connectPorts: []}",
	} {
		if out, err := helmTemplate(t, values); err == nil || !strings.Contains(out, want) {
			t.Errorf("got no error about %s:\n%s", want, out)
		}
	}
	out := render(t, "egressProxy: {enabled: true, clusterIP: 10.96.0.50, networkPolicy: {enabled: false}}")
	if nps := policies(t, out); len(nps) != 0 {
		t.Fatal("the proxy NetworkPolicy is on, but networkPolicy.enabled is false")
	}
}

// TestEgressProxyControllerFlags checks that the controller sends the pods to the proxy only if
// the proxy is on.
func TestEgressProxyControllerFlags(t *testing.T) {
	const manager = "koodam-controller-manager"
	flags := []string{"--egress-proxy-ip=10.96.0.50", "--egress-proxy-port=3128", "--cluster-domain=cluster.local"}
	for values, want := range map[string]bool{"": false, proxyValues: true} {
		deps := decode[appsv1.Deployment](t, render(t, values), "Deployment", manager)
		if len(deps) != 1 {
			t.Fatalf("got %d controller Deployments, want 1", len(deps))
		}
		args := deps[0].Spec.Template.Spec.Containers[0].Args
		for _, f := range flags {
			if slices.Contains(args, f) != want {
				t.Errorf("with the proxy %v, the controller args %q: %s is wrong", want, args, f)
			}
		}
	}
}

// TestEgressProxyTotalsFlagsWithoutApps checks that the controller gets each flag of the totals
// reader also with apps.enabled false (#616). The controller does not start if
// --egress-proxy-totals-port has no --egress-proxy-ip, --egress-proxy-namespace,
// --egress-proxy-pod-labels or --egress-proxy-token-file.
func TestEgressProxyTotalsFlagsWithoutApps(t *testing.T) {
	const manager = "koodam-controller-manager"
	for _, apps := range []string{"false", "true"} {
		out := render(t, proxyValues, "apps.enabled="+apps, "workspace.networkPolicy.namespaces={apps-a}")
		deps := decode[appsv1.Deployment](t, out, "Deployment", manager)
		if len(deps) != 1 {
			t.Fatalf("apps.enabled=%s: got %d controller Deployments, want 1", apps, len(deps))
		}
		args := deps[0].Spec.Template.Spec.Containers[0].Args
		values := map[string][]string{}
		for _, a := range args {
			if k, v, ok := strings.Cut(a, "="); ok && strings.HasPrefix(k, "--egress-proxy-") {
				values[k] = append(values[k], v)
			}
		}
		want := map[string]string{
			"--egress-proxy-ip":          "10.96.0.50",
			"--egress-proxy-totals-port": "8082",
			"--egress-proxy-token-file":  "/var/run/secrets/koodam/egress-proxy/token",
			"--egress-proxy-namespace":   releaseNS,
		}
		for k, v := range want {
			if !slices.Equal(values[k], []string{v}) {
				t.Errorf("apps.enabled=%s: the controller args have %s=%q, want 1 value %q", apps, k, values[k], v)
			}
		}
		podLabels := values["--egress-proxy-pod-labels"]
		if len(podLabels) != 1 {
			t.Fatalf("apps.enabled=%s: the controller args have %d --egress-proxy-pod-labels, want 1", apps,
				len(podLabels))
		}
		sel, err := labels.ConvertSelectorToLabelsMap(podLabels[0])
		if err != nil || len(sel) == 0 {
			t.Fatalf("apps.enabled=%s: --egress-proxy-pod-labels=%q is not a label set: %v", apps, podLabels[0], err)
		}
		// The labels must select the proxy pods.
		proxies := decode[appsv1.Deployment](t, out, "Deployment", proxyName)
		if len(proxies) != 1 {
			t.Fatalf("apps.enabled=%s: got %d proxy Deployments, want 1", apps, len(proxies))
		}
		if !labels.SelectorFromSet(sel).Matches(labels.Set(proxies[0].Spec.Template.Labels)) {
			t.Errorf("apps.enabled=%s: the labels %v do not select the proxy pods %v", apps, sel,
				proxies[0].Spec.Template.Labels)
		}
	}
}

// The proxy reads the cluster-scoped Holds and Profiles with and without known namespaces. It
// cannot write them.
func TestEgressProxyReadsHolds(t *testing.T) {
	for _, set := range [][]string{nil, {"workspace.networkPolicy.namespaces={dev-a}"}} {
		out := render(t, proxyValues, set...)
		crs := decode[rbacv1.ClusterRole](t, out, "ClusterRole", proxyName+"-holds")
		want := []rbacv1.PolicyRule{{APIGroups: []string{"core.koodam.dev"}, Resources: []string{"holds", "profiles"},
			Verbs: readVerbs}}
		if len(crs) != 1 || !reflect.DeepEqual(crs[0].Rules, want) {
			t.Fatalf("%v: got the Hold ClusterRoles %+v, want 1 with %+v", set, crs, want)
		}
		crbs := decode[rbacv1.ClusterRoleBinding](t, out, "ClusterRoleBinding", proxyName+"-holds")
		if len(crbs) != 1 || crbs[0].RoleRef.Name != proxyName+"-holds" || len(crbs[0].Subjects) != 1 ||
			crbs[0].Subjects[0].Name != proxyName || crbs[0].Subjects[0].Namespace != releaseNS {
			t.Fatalf("%v: got the Hold ClusterRoleBindings %+v", set, crbs)
		}
	}
}

// The proxy gets the count of the replicas of its Deployment. It divides the egress byte cap of a
// run by this count.
func TestEgressProxyReplicas(t *testing.T) {
	for _, tc := range []struct {
		set  []string
		want int32
	}{{nil, 2}, {[]string{"egressProxy.replicas=3"}, 3}} {
		deps := decode[appsv1.Deployment](t, render(t, proxyValues, tc.set...), "Deployment", proxyName)
		if len(deps) != 1 || deps[0].Spec.Replicas == nil || *deps[0].Spec.Replicas != tc.want {
			t.Fatalf("got %d proxy Deployments, want 1 with %d replicas", len(deps), tc.want)
		}
		args := deps[0].Spec.Template.Spec.Containers[0].Args
		if want := fmt.Sprintf("--replicas=%d", tc.want); !slices.Contains(args, want) {
			t.Errorf("the proxy args %q have no %q", args, want)
		}
	}
}

// TestEgressProxyTotals checks the private totals port of the proxy, its token review, and the
// projected token of the controller for the proxy audience.
func TestEgressProxyTotals(t *testing.T) {
	out := render(t, proxyValues)
	deps := decode[appsv1.Deployment](t, out, "Deployment", proxyName)
	if len(deps) != 1 {
		t.Fatalf("got %d proxy Deployments, want 1", len(deps))
	}
	c := deps[0].Spec.Template.Spec.Containers[0]
	for _, want := range []string{"--totals-listen=:8082", "--totals-audience=koodam-egress-proxy",
		"--totals-user=system:serviceaccount:koodam-system:koodam-controller-manager"} {
		if !slices.Contains(c.Args, want) {
			t.Errorf("the proxy args %q have no %q", c.Args, want)
		}
	}
	isTotals := func(p corev1.ContainerPort) bool { return p.Name == "totals" && p.ContainerPort == 8082 }
	if !slices.ContainsFunc(c.Ports, isTotals) {
		t.Errorf("the proxy container has no totals port: %+v", c.Ports)
	}
	// The pods use the Service. It must not have the totals port.
	for _, sp := range decode[corev1.Service](t, out, "Service", proxyName)[0].Spec.Ports {
		if sp.Port == 8082 || sp.TargetPort.String() == "totals" {
			t.Fatalf("the proxy Service has the totals port: %+v", sp)
		}
	}
	crs := decode[rbacv1.ClusterRole](t, out, "ClusterRole", proxyName+"-tokenreview")
	want := []rbacv1.PolicyRule{{APIGroups: []string{"authentication.k8s.io"}, Resources: []string{"tokenreviews"},
		Verbs: []string{"create"}}}
	if len(crs) != 1 || !reflect.DeepEqual(crs[0].Rules, want) {
		t.Fatalf("got the token review ClusterRoles %+v, want 1 with %+v", crs, want)
	}
	crbs := decode[rbacv1.ClusterRoleBinding](t, out, "ClusterRoleBinding", proxyName+"-tokenreview")
	if len(crbs) != 1 || crbs[0].RoleRef.Name != proxyName+"-tokenreview" || len(crbs[0].Subjects) != 1 ||
		crbs[0].Subjects[0].Name != proxyName || crbs[0].Subjects[0].Namespace != releaseNS {
		t.Fatalf("got the token review ClusterRoleBindings %+v", crbs)
	}

	const manager = "koodam-controller-manager"
	for values, on := range map[string]bool{"": false, proxyValues: true} {
		deps := decode[appsv1.Deployment](t, render(t, values), "Deployment", manager)
		if len(deps) != 1 {
			t.Fatalf("got %d controller Deployments, want 1", len(deps))
		}
		pod := deps[0].Spec.Template.Spec
		args := pod.Containers[0].Args
		for _, f := range []string{"--egress-proxy-totals-port=8082",
			"--egress-proxy-token-file=/var/run/secrets/koodam/egress-proxy/token"} {
			if slices.Contains(args, f) != on {
				t.Errorf("with the proxy %v, the controller args %q: %s is wrong", on, args, f)
			}
		}
		i := slices.IndexFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == "egress-proxy-token" })
		if (i >= 0) != on {
			t.Fatalf("with the proxy %v, the controller token volume is wrong: %+v", on, pod.Volumes)
		}
		if !on {
			continue
		}
		v := pod.Volumes[i].Projected
		if v == nil || len(v.Sources) != 1 || v.Sources[0].ServiceAccountToken == nil ||
			v.Sources[0].ServiceAccountToken.Audience != "koodam-egress-proxy" ||
			v.Sources[0].ServiceAccountToken.Path != "token" {
			t.Fatalf("the controller token volume is not a token for the proxy audience: %+v", pod.Volumes[i])
		}
		if !slices.ContainsFunc(pod.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool {
			return m.Name == "egress-proxy-token" && m.MountPath == "/var/run/secrets/koodam/egress-proxy" && m.ReadOnly
		}) {
			t.Fatalf("the controller does not mount the token: %+v", pod.Containers[0].VolumeMounts)
		}
	}
}

// guardArgs returns the start guard flags of the controller.
func guardArgs(t *testing.T, values string) []string {
	t.Helper()
	deps := decode[appsv1.Deployment](t, render(t, values), "Deployment", "koodam-controller-manager")
	if len(deps) != 1 {
		t.Fatalf("got %d controller Deployments, want 1", len(deps))
	}
	return slices.DeleteFunc(slices.Clone(deps[0].Spec.Template.Spec.Containers[0].Args),
		func(a string) bool { return !strings.HasPrefix(a, "--start-guard") })
}

// TestStartGuard checks the flags of the start guard, and the two ports that it tests: the pod
// policy permits the proxy port and forbids the test port of the proxy Service.
func TestStartGuard(t *testing.T) {
	const policed = proxyValues + "\nworkspace:\n  networkPolicy:\n    namespaces: [team-a, team-b]\n"
	off := strings.Replace(policed, "egressProxy:\n", "egressProxy:\n  startGuard: {enabled: false}\n", 1)
	if off == policed {
		t.Fatal("the values have no egressProxy")
	}
	for name, tc := range map[string]struct {
		values string
		want   []string
	}{
		"no proxy":      {"", nil},
		"no namespaces": {proxyValues, []string{"--start-guard"}},
		"namespaces":    {policed, []string{"--start-guard", "--start-guard-namespaces=team-a,team-b"}},
		"off":           {off, nil},
	} {
		if got := guardArgs(t, tc.values); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got the flags %q, want %q", name, got, tc.want)
		}
	}
	out := render(t, policed)
	ports := map[int32]string{}
	for _, p := range decode[corev1.Service](t, out, "Service", proxyName)[0].Spec.Ports {
		ports[p.Port] = p.TargetPort.String()
	}
	if ports[3128] != "proxy" || ports[8081] != "8081" || ports[8084] != "" {
		t.Errorf("got the Service ports %v", ports)
	}
	for _, name := range []string{"workspace", "agent"} {
		kind := "koodam-" + name
		policies := decode[networkingv1.NetworkPolicy](t, out, "NetworkPolicy", kind)
		if len(policies) != 2 {
			t.Fatalf("got %d policies %s, want 2", len(policies), kind)
		}
		permitted := map[int]bool{}
		for _, r := range policies[0].Spec.Egress {
			for _, p := range r.Ports {
				permitted[p.Port.IntValue()] = true
			}
		}
		if !permitted[3128] || permitted[8081] {
			t.Errorf("%s: got the egress ports %v", kind, permitted)
		}
	}
}

// TestStartGuardRefusesOpenEgress checks that the chart refuses a rule that lets each pod reach the
// test port, and accepts the rules that do not.
func TestStartGuardRefusesOpenEgress(t *testing.T) {
	values := func(rule, guard string) string {
		return strings.Replace(proxyValues, "egressProxy:\n", "egressProxy:\n  startGuard: {enabled: "+guard+"}\n", 1) +
			"\nworkspace:\n  networkPolicy:\n    namespaces: [team-a]\n    extraEgress:\n    - " + rule + "\n"
	}
	open := []string{"{}", "{to: [{ipBlock: {cidr: 0.0.0.0/0}}]}", "{ports: [{port: 8081}]}", "{ports: [{protocol: TCP}]}",
		"{ports: [{port: 8000, endPort: 9000}]}", "{ports: [{port: policy-forbid}]}"}
	closed := []string{"{ports: [{port: 5432}]}", "{ports: [{port: https}]}", "{ports: [{protocol: UDP, port: 8081}]}",
		"{ports: [{port: health}]}",
		"{to: [{ipBlock: {cidr: 192.0.2.0/24}}]}",
		"{ports: [{port: 8000, endPort: 8080}]}", "{to: [{ipBlock: {cidr: 0.0.0.0/0, except: [10.0.0.0/8]}}]}"}
	// The check of the chart uses the name of the port 8081 of the proxy pods.
	proxy := decode[appsv1.Deployment](t, render(t, proxyValues), "Deployment", proxyName)[0]
	if !slices.ContainsFunc(proxy.Spec.Template.Spec.Containers[0].Ports, func(p corev1.ContainerPort) bool {
		return p.Name == "policy-forbid" && p.ContainerPort == 8081
	}) {
		t.Error("the name of the port 8081 does not agree with the rules of this test")
	}
	for _, rule := range open {
		if out, err := helmTemplate(t, values(rule, "true")); err == nil ||
			!strings.Contains(out, "egressProxy.startGuard.enabled") {
			t.Errorf("the chart accepts the rule %s, or the error is wrong: %v", rule, err)
		}
		render(t, values(rule, "false"))
	}
	for _, rule := range closed {
		render(t, values(rule, "true"))
	}
}
