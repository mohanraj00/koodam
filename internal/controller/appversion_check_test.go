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

package controller

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

// checkTestNS is the namespace of the check pods in the tests.
const checkTestNS = "koodam-checks"

const (
	checkTestApp   = "team-a"
	checkTestUID   = "shop-uid"
	checkTestAdmin = "admin"
	checkTestImage = "registry.example.com/koodam:test"
	checkTestJWKS  = `{"keys":[]}`
	checkTestEntry = "gateway-ns"
)

// checkTestProxy is an egress proxy with a NetworkPolicy for each version.
func checkTestProxy() EgressProxy {
	p := testEgress
	p.Namespace, p.PodLabels = "egress-ns", map[string]string{"component": "egress"}
	return p
}

// checkKey is the key of each object of the check of a version.
func checkKey(av *corev1beta1.AppVersion) types.NamespacedName {
	return types.NamespacedName{Namespace: checkTestNS, Name: claimCheckName(av)}
}

func checkTestVersion() (*corev1beta1.AppVersion, *corev1.PodSpec) {
	av := &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: "shop-v2", Namespace: checkTestApp, UID: checkTestUID},
		Spec: corev1beta1.AppVersionSpec{AppRef: corev1beta1.AppReference{Name: "shop"}, Replicas: new(int32(2)),
			Gate: &corev1beta1.AppVersionGate{}}}
	pod := &corev1.PodSpec{
		NodeSelector: map[string]string{corev1.LabelTopologyZone: "zone-1"},
		Tolerations:  []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists}},
		Affinity:     &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{}, PodAffinity: &corev1.PodAffinity{}},
		Containers: []corev1.Container{{Name: corev1beta1.AppContainerName, Ports: []corev1.ContainerPort{
			{Name: jobIngWebPort, ContainerPort: 8080}, {Name: checkTestAdmin, ContainerPort: 15080}}}},
	}
	return av, pod
}

// TestClaimCheckReplicas checks the maximum of the check pods. They are in the shared namespace,
// so the quota of the namespace of the App does not count them.
func TestClaimCheckReplicas(t *testing.T) {
	claim := AppClaimCheck{Issuer: limitsIssuer, JWKS: checkTestJWKS, Namespace: checkTestNS, Image: checkTestImage}
	for name, c := range map[string]struct {
		replicas *int32
		scale    *corev1beta1.AppVersionScale
		want     int32
	}{
		"no value":        {want: 1},
		"zero":            {replicas: new(int32(0)), want: 0},
		"at the maximum":  {replicas: new(int32(10)), want: 10},
		"above it":        {replicas: new(int32(5000)), want: 10},
		"scale":           {scale: &corev1beta1.AppVersionScale{MaxReplicas: 6}, want: 6},
		"scale, above it": {scale: &corev1beta1.AppVersionScale{MaxReplicas: 1000}, want: 10},
	} {
		av, app := checkTestVersion()
		av.Spec.Replicas, av.Spec.Scale = c.replicas, c.scale
		d, err := claim.deployment(av, app, testEgress.ClusterDomain, "")
		if err != nil {
			t.Fatal(err)
		}
		if *d.Spec.Replicas != c.want {
			t.Errorf("%s: the check has %d pods, want %d.", name, *d.Spec.Replicas, c.want)
		}
		// The rate of a tenant is divided by the number of check pods, not of App pods.
		n, err := appReplicas(t.Context(), fake.NewClientBuilder().WithScheme(ingWorld(t).Scheme()).Build(), av)
		if err != nil || n != c.want {
			t.Errorf("%s: %d pods share the rate, want %d (%v).", name, n, c.want, err)
		}
	}
}

// The check pods of all the versions of one namespace have a maximum together. A version with no
// place makes no object in the check namespace, and a version that has its pods keeps them.
func TestClaimCheckNamespaceMaximum(t *testing.T) {
	ctx := t.Context()
	c, r, av := tokenWorld(t, tokenClaim)
	r.Egress = checkTestProxy()
	other := func(name, namespace string, replicas int32) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: checkTestNS,
			Labels: map[string]string{claimUIDLabel: name, claimNamespaceLabel: namespace}},
			Spec: appsv1.DeploymentSpec{Replicas: &replicas}}
	}
	full := other("kd-other", av.Namespace, maxNamespaceCheckReplicas)
	// The pods of a different namespace are not in the sum.
	for _, o := range []client.Object{full, other("kd-far", "far", maxNamespaceCheckReplicas)} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	key := client.ObjectKeyFromObject(av)
	run := func(reason string, want time.Duration) {
		t.Helper()
		reconcileVersion(t, c, r, av)
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		if err != nil {
			t.Fatal(err)
		}
		live := &corev1beta1.AppVersion{}
		if err := c.Get(ctx, key, live); err != nil {
			t.Fatal(err)
		}
		if got := meta.FindStatusCondition(live.Status.Conditions, condProvisioned); got == nil || got.Reason != reason {
			t.Fatalf("The condition is %+v, want the reason %s.", got, reason)
		}
		if want != 0 && res.RequeueAfter != want {
			t.Errorf("The next reconcile is after %s, want %s.", res.RequeueAfter, want)
		}
	}
	run(reasonClaimCheckFull, appLiveWait)
	for _, o := range []client.Object{&appsv1.Deployment{}, &corev1.ConfigMap{}, &corev1.Secret{}, &networkingv1.NetworkPolicy{}} {
		if err := c.Get(ctx, checkKey(av), o); !apierrors.IsNotFound(err) {
			t.Errorf("A version with no place has a %T in the check namespace: %v", o, err)
		}
	}

	// One place is free, and the version has 1 replica.
	set := func(n int32) {
		t.Helper()
		full.Spec.Replicas = &n
		if err := c.Update(ctx, full); err != nil {
			t.Fatal(err)
		}
	}
	set(maxNamespaceCheckReplicas - 1)
	run("Provisioned", 0)
	set(maxNamespaceCheckReplicas)
	run("Provisioned", 0)
	if err := c.Get(ctx, checkKey(av), &appsv1.Deployment{}); err != nil {
		t.Errorf("A version with its check pods must keep them: %v", err)
	}
}

// A new version of an App does not fit while the old version has all the places. It gets no traffic
// from the route. The owner lowers the replicas of the old version, which is permitted in a full
// namespace, and then the new version starts at its next try.
func TestClaimCheckFullUpdate(t *testing.T) {
	ctx := t.Context()
	c, r, old := tokenWorld(t, tokenClaim)
	r.Egress = checkTestProxy()
	apps := &AppReconciler{Client: c, APIReader: c, Claim: tokenClaim}
	next := old.DeepCopy()
	next.Name, next.UID, next.ResourceVersion = "next-version", "next-version-uid", ""
	old.Spec.Replicas, next.Spec.Replicas = new(int32(2)), new(int32(2))
	if err := c.Update(ctx, old); err != nil {
		t.Fatal(err)
	}
	// With the 2 check pods of the old version, one place is free.
	for _, o := range []client.Object{next, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "kd-other",
		Namespace: checkTestNS, Labels: map[string]string{claimUIDLabel: "other-uid", claimNamespaceLabel: old.Namespace}},
		Spec: appsv1.DeploymentSpec{Replicas: new(int32(maxNamespaceCheckReplicas - 3))}}} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	state := func(av *corev1beta1.AppVersion, reason, namespace string) {
		t.Helper()
		reconcileVersion(t, c, r, av)
		live := &corev1beta1.AppVersion{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(av), live); err != nil {
			t.Fatal(err)
		}
		if got := meta.FindStatusCondition(live.Status.Conditions, condProvisioned); got == nil || got.Reason != reason {
			t.Fatalf("The condition of %s is %+v, want the reason %s.", av.Name, got, reason)
		}
		svc, err := apps.servingService(ctx, live)
		if err != nil || (svc == nil) != (namespace == "") || (svc != nil && svc.Namespace != namespace) {
			t.Errorf("The route of %s uses %v, want the namespace %q: %v", av.Name, svc, namespace, err)
		}
	}
	state(old, "Provisioned", checkTestNS)
	state(next, reasonClaimCheckFull, "")

	// The Service of a version from before the claim check goes to the app container. The route
	// must not use it while the version waits.
	plain := &corev1.Service{ObjectMeta: appVersionMeta(next), Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{
		Name: jobIngWebPort, Port: 8080, TargetPort: intstr.FromString(jobIngWebPort)}}}}
	if err := c.Create(ctx, plain); err != nil {
		t.Fatal(err)
	}
	state(next, reasonClaimCheckFull, "")
	// A user of the App namespace can make a Service that looks like one of an earlier release.
	plain.Spec.Ports[0].TargetPort = intstr.FromInt32(claimPortBase)
	if err := c.Update(ctx, plain); err != nil {
		t.Fatal(err)
	}
	state(next, reasonClaimCheckFull, "")
	if err := c.Delete(ctx, plain); err != nil {
		t.Fatal(err)
	}

	if err := c.Get(ctx, client.ObjectKeyFromObject(old), old); err != nil {
		t.Fatal(err)
	}
	old.Spec.Replicas = new(int32(1))
	if err := c.Update(ctx, old); err != nil {
		t.Fatal(err)
	}
	state(old, "Provisioned", checkTestNS)
	state(next, "Provisioned", checkTestNS)

	// A version that serves asks for more than the namespace permits. It keeps the number of its
	// check pods, and it gets each other change, for example a new JWKS.
	if err := c.Get(ctx, client.ObjectKeyFromObject(next), next); err != nil {
		t.Fatal(err)
	}
	next.Spec.Replicas = new(int32(5))
	if err := c.Update(ctx, next); err != nil {
		t.Fatal(err)
	}
	r.Claim.JWKS = `{"keys":[{"kid":"next"}]}`
	state(next, reasonClaimCheckFewer, checkTestNS)
	check := &appsv1.Deployment{}
	if err := c.Get(ctx, checkKey(next), check); err != nil {
		t.Fatal(err)
	}
	if *check.Spec.Replicas != 2 || check.Spec.Template.Annotations[claimJWKSAnnotation] != r.Claim.JWKS {
		t.Errorf("The check has %d pods and the JWKS %q.", *check.Spec.Replicas, check.Spec.Template.Annotations[claimJWKSAnnotation])
	}
	res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(next)})
	if err != nil || res.RequeueAfter != appLiveWait {
		t.Errorf("The next reconcile is after %s, want %s: %v", res.RequeueAfter, appLiveWait, err)
	}
}

// A change of an object in the check namespace starts a reconcile of its version. The same labels
// in a different namespace have no effect.
func TestVersionOfCheck(t *testing.T) {
	av, _ := checkTestVersion()
	r := &AppVersionReconciler{Claim: AppClaimCheck{Issuer: limitsIssuer, Namespace: checkTestNS}}
	check := &appsv1.Deployment{ObjectMeta: r.Claim.objectMeta(av)}
	got := r.versionOfCheck(t.Context(), check)
	if len(got) != 1 || got[0].NamespacedName != client.ObjectKeyFromObject(av) {
		t.Errorf("The check Deployment gives %v.", got)
	}
	r.Namespaces = []string{checkTestEntry}
	if got := r.versionOfCheck(t.Context(), check); got != nil {
		t.Errorf("A version of a namespace that the manager does not watch gives %v.", got)
	}
	r.Namespaces = nil
	check.Namespace = checkTestApp
	if got := r.versionOfCheck(t.Context(), check); got != nil {
		t.Errorf("A Deployment of an App namespace gives %v.", got)
	}
	if got := r.versionOfCheck(t.Context(), &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: checkTestNS}}); got != nil {
		t.Errorf("A Service with no labels gives %v.", got)
	}
}

func TestClaimCheckDeployment(t *testing.T) {
	av, app := checkTestVersion()
	claim := AppClaimCheck{Issuer: limitsIssuer, JWKS: checkTestJWKS, Namespace: checkTestNS,
		Image: checkTestImage}
	d, err := claim.deployment(av, app, testEgress.ClusterDomain, "")
	if err != nil {
		t.Fatal(err)
	}
	pod := d.Spec.Template.Spec
	if d.Namespace != checkTestNS || d.Name != "kd-shop-uid" || len(d.OwnerReferences) != 0 || *d.Spec.Replicas != 2 {
		t.Errorf("The Deployment is %s/%s with %d replicas.", d.Namespace, d.Name, *d.Spec.Replicas)
	}
	if pod.ServiceAccountName != claimServiceAccount || *pod.AutomountServiceAccountToken || *pod.EnableServiceLinks {
		t.Error("The check pod must use the ServiceAccount of the chart with no token and no service links.")
	}
	// The egress proxy and the Service of the version find the App pods with these labels.
	for _, label := range []string{appLabel, appVersionLabel} {
		if _, ok := d.Spec.Template.Labels[label]; ok {
			t.Errorf("The check pod must not have the label %s.", label)
		}
	}
	check := pod.Containers[0]
	if !reflect.DeepEqual(check.SecurityContext, helperSecurityContext()) || len(check.Env) != 0 {
		t.Error("The check container must have the helper security context and no environment.")
	}
	args := strings.Join(check.Args, " ")
	for _, want := range []string{"--route 15080=8080", "--route 15081=15080",
		"--upstream-host kd-shop-v2.team-a.svc.cluster.local.", "--app shop --version shop-v2",
		"--namespace team-a --metrics-port 15079"} {
		if !strings.Contains(args, want) {
			t.Errorf("The arguments %q must have %q.", args, want)
		}
	}
	// A second DNS try must be in the 5 seconds that the check has for a new connection.
	options := map[string]string{}
	for _, o := range pod.DNSConfig.Options {
		options[o.Name] = *o.Value
	}
	if options["timeout"] != "1" || options["attempts"] != "3" {
		t.Errorf("The DNS options are %v.", options)
	}
	if check.ReadinessProbe.TCPSocket.Port.IntVal != 15081 {
		t.Error("The readiness probe must use the last port.")
	}
	// The check stays on the nodes of the zone of the App. The pod affinity has labels of the App
	// namespace, so the check does not use it.
	if !reflect.DeepEqual(pod.NodeSelector, app.NodeSelector) || !reflect.DeepEqual(pod.Tolerations, app.Tolerations) ||
		pod.Affinity.NodeAffinity == nil || pod.Affinity.PodAffinity != nil {
		t.Error("The check pod must have the node placement of the App pod only.")
	}
	// A change of the JWKS makes new check pods.
	claim.JWKS = `{"keys":[{}]}`
	if again, err := claim.deployment(av, app, testEgress.ClusterDomain, ""); err != nil ||
		again.Annotations[templateHashAnnotation] == d.Annotations[templateHashAnnotation] {
		t.Errorf("A new JWKS must give a new template: %v", err)
	}
}

func TestClaimCheckPolicies(t *testing.T) {
	av, app := checkTestVersion()
	claim := AppClaimCheck{Issuer: limitsIssuer, Namespace: checkTestNS}
	ports := app.Containers[0].Ports
	namespace := func(name string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: name}}
	}
	np := claim.policy(av, ports, []string{checkTestEntry}).Spec
	// The ingress is from the Gateway and, while the gate is open, from the gate pod of the version.
	if len(np.Ingress) != 2 || np.Ingress[0].From[0].NamespaceSelector.MatchExpressions[0].Values[0] != checkTestEntry ||
		!reflect.DeepEqual(np.Ingress[1].From, []networkingv1.NetworkPolicyPeer{{NamespaceSelector: namespace(checkTestApp),
			PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{gateLabel: av.Name}}}}) {
		t.Errorf("The ingress is %v.", np.Ingress)
	}
	for _, rule := range np.Ingress {
		if len(rule.Ports) != 2 || rule.Ports[0].Port.IntVal != 15080 || rule.Ports[1].Port.IntVal != 15081 {
			t.Errorf("The ports of the ingress are %v.", rule.Ports)
		}
	}
	if len(np.Egress) != 2 || !reflect.DeepEqual(np.Egress[0].To, []networkingv1.NetworkPolicyPeer{{
		NamespaceSelector: namespace(checkTestApp), PodSelector: &metav1.LabelSelector{MatchLabels: appVersionLabels(av)}}}) ||
		np.Egress[0].Ports[0].Port.IntVal != 8080 || !reflect.DeepEqual(np.Egress[1], dnsEgress()) {
		t.Errorf("The egress is %v.", np.Egress)
	}
	if len(np.PolicyTypes) != 2 {
		t.Error("The policy must be for the ingress and the egress.")
	}
	av.Spec.Gate = nil
	if np := claim.policy(av, ports, nil).Spec; len(np.Ingress) != 0 {
		t.Errorf("With no source, the policy must permit no ingress: %v", np.Ingress)
	}

	// The App pods accept only the check pods of the version. The Gateway and the gate pod do not
	// have direct access.
	for name, gate := range map[string]*corev1beta1.AppVersionGate{"no gate": nil, "an open gate": {}} {
		av.Spec.Gate = gate
		r := &AppVersionReconciler{Claim: claim, IngressNamespaces: []string{checkTestEntry},
			Egress: checkTestProxy()}
		in := r.versionPolicy(av, ports).Spec.Ingress
		if len(in) != 1 || len(in[0].Ports) != 2 || !reflect.DeepEqual(in[0].From, []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: namespace(checkTestNS),
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{claimUIDLabel: checkTestUID}}}}) {
			t.Errorf("%s: the ingress of the App pods is %v.", name, in)
		}
	}
}

func TestClaimCheckServiceAndGrant(t *testing.T) {
	av, app := checkTestVersion()
	claim := AppClaimCheck{Issuer: limitsIssuer, Namespace: checkTestNS}
	svc := claim.service(av, app.Containers[0].Ports)
	want := []corev1.ServicePort{
		{Name: jobIngWebPort, Port: 8080, TargetPort: intstr.FromInt32(15080), Protocol: corev1.ProtocolTCP},
		{Name: checkTestAdmin, Port: 15080, TargetPort: intstr.FromInt32(15081), Protocol: corev1.ProtocolTCP}}
	if !reflect.DeepEqual(svc.Spec.Ports, want) ||
		!reflect.DeepEqual(svc.Spec.Selector, map[string]string{claimUIDLabel: checkTestUID}) {
		t.Errorf("The Service is %v.", svc.Spec)
	}
	// The grant is for the routes of the App namespace and for this Service only.
	grant := claim.referenceGrant(av)
	from, _, _ := unstructured.NestedSlice(grant.Object, "spec", "from")
	to, _, _ := unstructured.NestedSlice(grant.Object, "spec", "to")
	if len(from) != 1 || from[0].(map[string]any)["namespace"] != checkTestApp || from[0].(map[string]any)["kind"] != "HTTPRoute" ||
		len(to) != 1 || to[0].(map[string]any)["name"] != svc.Name || grant.GetNamespace() != checkTestNS {
		t.Errorf("The grant is %v.", grant.Object)
	}
}

// checkTestOldKey is the public key of the tenant token in the status of an old version.
const checkTestOldKey = "the old public key"

// makeSidecarVersion makes the objects of a version from a release with the check in the App pod.
func makeSidecarVersion(t *testing.T, c client.Client, av *corev1beta1.AppVersion) *corev1.Pod {
	t.Helper()
	ctx := t.Context()
	port := appContainer(&av.Spec.Template.PodTemplate.Spec).Ports[0]

	// The objects of the earlier release: the route goes to a port number of the sidecar.
	sidecar := corev1.PodSpec{InitContainers: []corev1.Container{{Name: claimContainer}}}
	oldService := &corev1.Service{ObjectMeta: appVersionMeta(av), Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{
		Name: port.Name, Port: port.ContainerPort, TargetPort: intstr.FromInt32(claimPortBase), Protocol: corev1.ProtocolTCP}}}}
	oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "sidecar-pod", Namespace: av.Namespace, Labels: appVersionLabels(av)},
		Spec: sidecar}
	for _, o := range []client.Object{oldService, oldPod,
		&networkingv1.NetworkPolicy{ObjectMeta: appVersionMeta(av)},
		&appsv1.Deployment{ObjectMeta: appVersionMeta(av), Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)), Template: corev1.PodTemplateSpec{Spec: sidecar}}}} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	live := &corev1beta1.AppVersion{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(av), live); err != nil {
		t.Fatal(err)
	}
	live.Status.TenantTokenKey = checkTestOldKey
	// The earlier release wrote this condition.
	meta.SetStatusCondition(&live.Status.Conditions, metav1.Condition{Type: condClaimCheck,
		Status: metav1.ConditionTrue, Reason: "Enforced"})
	if err := c.Status().Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	return oldPod
}

// recordSteps records each create and update of the objects of a version and of its check.
func recordSteps(c client.WithWatch, av *corev1beta1.AppVersion, order *[]string) client.Client {
	record := func(verb string, o client.Object) {
		if o.GetNamespace() == checkTestNS || o.GetName() == appVersionName(av) {
			*order = append(*order, verb+" "+strings.TrimPrefix(reflect.TypeOf(o).String(), "*")+" "+o.GetNamespace())
		}
	}
	return interceptor.NewClient(c, interceptor.Funcs{
		Create: func(ctx context.Context, w client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			err := w.Create(ctx, o, opts...)
			if err == nil {
				record("create", o)
			}
			return err
		},
		Update: func(ctx context.Context, w client.WithWatch, o client.Object, opts ...client.UpdateOption) error {
			record("update", o)
			return w.Update(ctx, o, opts...)
		},
	})
}

// failToClose reconciles a version while the API server refuses the change of its NetworkPolicy. The
// old path does not close, so the old pods continue to serve with their key.
func failToClose(t *testing.T, c client.WithWatch, r *AppVersionReconciler, av *corev1beta1.AppVersion) {
	t.Helper()
	last := r.Client
	r.Client = interceptor.NewClient(c, interceptor.Funcs{Update: func(ctx context.Context, w client.WithWatch,
		o client.Object, opts ...client.UpdateOption) error {
		if _, ok := o.(*networkingv1.NetworkPolicy); ok && o.GetNamespace() == av.Namespace {
			return apierrors.NewServiceUnavailable("test")
		}
		return w.Update(ctx, o, opts...)
	}})
	if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(av)}); err == nil {
		t.Fatal("The reconcile must fail if the old path does not close.")
	}
	r.Client = last
}

// A version of a release with the check in the App pod keeps its old path until the check pods are
// ready. Then the old path closes before the Service of the check exists.
func TestClaimCheckCutover(t *testing.T) {
	ctx := t.Context()
	c, r, av := tokenWorld(t, tokenClaim)
	r.Egress = checkTestProxy()
	apps := &AppReconciler{Client: c, APIReader: c, Claim: tokenClaim}
	key := client.ObjectKeyFromObject(av)
	appKey := types.NamespacedName{Namespace: av.Namespace, Name: appVersionName(av)}
	port := appContainer(&av.Spec.Template.PodTemplate.Spec).Ports[0]
	oldPod := makeSidecarVersion(t, c, av)
	live := &corev1beta1.AppVersion{}
	var order []string
	r.Client = recordSteps(c, av, &order)
	state := func(reason string, oldKey bool) *corev1.Service {
		t.Helper()
		if err := c.Get(ctx, key, live); err != nil {
			t.Fatal(err)
		}
		cond := meta.FindStatusCondition(live.Status.Conditions, condProvisioned)
		if cond == nil || cond.Reason != reason || (live.Status.TenantTokenKey == checkTestOldKey) != oldKey {
			t.Fatalf("The condition is %+v and the public key is %q.", cond, live.Status.TenantTokenKey)
		}
		svc, err := apps.servingService(ctx, live)
		if err != nil {
			t.Fatal(err)
		}
		return svc
	}

	reconcileVersion(t, c, r, av)
	if svc := state(reasonClaimCheckNotReady, true); svc == nil || svc.Namespace != av.Namespace {
		t.Errorf("Before the check is ready, the route must use the old Service: %v", svc)
	}
	if got := meta.FindStatusCondition(live.Status.Conditions, condClaimCheck); got.Reason != reasonClaimOldPath {
		t.Errorf("Before the check is ready, the condition is %+v.", got)
	}
	old := &appsv1.Deployment{}
	if err := c.Get(ctx, appKey, old); err != nil || !hasClaimSidecar(&old.Spec.Template.Spec) {
		t.Fatalf("Before the check is ready, the pods of the App must stay: %v", err)
	}

	// The check pods are ready.
	check := &appsv1.Deployment{}
	if err := c.Get(ctx, checkKey(av), check); err != nil {
		t.Fatal(err)
	}
	check.Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1}
	if err := c.Status().Update(ctx, check); err != nil {
		t.Fatal(err)
	}
	failToClose(t, c, r, av)
	if svc := state(reasonClaimCheckNotReady, true); svc == nil || svc.Namespace != av.Namespace {
		t.Errorf("Before the old path closes, the route must use the old Service: %v", svc)
	}
	order = nil
	// The old Service has different ports, so the controller deletes it and tries again.
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err == nil {
		t.Fatal("The first reconcile must delete the old Service.")
	}
	if svc, err := apps.servingService(ctx, live); svc != nil || err != nil {
		t.Errorf("While the old path closes, the version has no Service for the route: %v, %v", svc, err)
	}
	reconcileVersion(t, c, r, av)
	if svc := state("Provisioned", false); svc == nil || svc.Namespace != checkTestNS {
		t.Errorf("After the change, the route must use the Service of the check: %v", svc)
	}
	first := func(step string) int { return slices.Index(order, step) }
	closed, pods, open := first("update v1.NetworkPolicy "+av.Namespace), first("update v1.Deployment "+av.Namespace),
		first("create v1.Service "+checkTestNS)
	if closed < 0 || pods < closed || open < pods {
		t.Errorf("The order of the steps is %q.", order)
	}
	svc := &corev1.Service{}
	if err := c.Get(ctx, appKey, svc); err != nil || svc.Spec.Ports[0].TargetPort != intstr.FromString(port.Name) {
		t.Errorf("The Service of the version must go to the app container: %v %v", svc.Spec.Ports, err)
	}

	// The check is enforced only after the last old pod stops.
	claimCheck := func() *metav1.Condition {
		return meta.FindStatusCondition(live.Status.Conditions, condClaimCheck)
	}
	if got := claimCheck(); got.Status != metav1.ConditionFalse || got.Reason != reasonClaimOldPods {
		t.Errorf("With an old pod, the condition is %+v.", got)
	}
	// An old pod that ended can stay in the API. It gets no request.
	oldPod.Status.Phase = corev1.PodFailed
	if err := c.Status().Update(ctx, oldPod); err != nil {
		t.Fatal(err)
	}
	reconcileVersion(t, c, r, av)
	state("Provisioned", false)
	if got := claimCheck(); got.Status != metav1.ConditionTrue {
		t.Errorf("After the old pods, the condition is %+v.", got)
	}
}

// The revoke deletes each object of the check. An object with a different label stays.
func TestClaimCheckRevoke(t *testing.T) {
	ctx := t.Context()
	c, r, av := tokenWorld(t, tokenClaim)
	reconcileVersion(t, c, r, av)
	kinds := []client.Object{&corev1.Service{}, tokenClaim.referenceGrant(av), &appsv1.Deployment{}, &corev1.Secret{},
		&corev1.ConfigMap{}, &networkingv1.NetworkPolicy{}}
	for _, o := range kinds {
		if err := c.Get(ctx, checkKey(av), o); err != nil {
			t.Fatalf("%T: %v", o, err)
		}
	}
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, checkKey(av), cm); err != nil {
		t.Fatal(err)
	}
	cm.Labels[claimUIDLabel] = "a different version"
	if err := c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if err := r.deleteObjects(ctx, av); err != nil {
		t.Fatal(err)
	}
	for _, o := range kinds {
		_, stays := o.(*corev1.ConfigMap)
		if err := c.Get(ctx, checkKey(av), o); apierrors.IsNotFound(err) == stays {
			t.Errorf("%T after the revoke: %v", o, err)
		}
	}
}

// The gate waits for the check pods. A gate Job with the address of an earlier release starts again.
func TestGateUsesTheClaimCheck(t *testing.T) {
	ctx := t.Context()
	c, r, av := tokenWorld(t, tokenClaim)
	av.Spec.Gate = &corev1beta1.AppVersionGate{Nookku: corev1beta1.NookkuGate{Image: gateTestImage, Root: gateTestRoot,
		GateFile: gateTestFile}}
	digest := "sha256:" + strings.Repeat("1", 64)
	appContainer(&av.Spec.Template.PodTemplate.Spec).Image = "registry.example.com/app@" + digest
	ready := appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1}
	d, err := r.deployment(ctx, av, "")
	if err != nil {
		t.Fatal(err)
	}
	d.Status = ready
	check, err := tokenClaim.deployment(av, &d.Spec.Template.Spec, testEgress.ClusterDomain, "")
	if err != nil {
		t.Fatal(err)
	}
	old := gateJob(av, (&AppVersionReconciler{}).gateTarget(av, d), gateSubject(av, digest))
	for _, o := range []client.Object{d, check, old} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	job := &batchv1.Job{}
	step := func(want string) bool {
		t.Helper()
		if err := r.applyGate(ctx, av, d); err != nil {
			t.Fatal(err)
		}
		if got := meta.FindStatusCondition(av.Status.Conditions, corev1beta1.AppVersionEvidence); got.Reason != want {
			t.Errorf("The condition is %+v, want %s.", got, want)
		}
		return c.Get(ctx, client.ObjectKeyFromObject(old), job) == nil
	}
	if step(corev1beta1.EvidenceWaiting) {
		t.Error("The Job with the old address must go.")
	}
	if step(corev1beta1.EvidenceWaiting) {
		t.Error("The gate must wait for the check pods.")
	}
	check.Status = ready
	if err := c.Status().Update(ctx, check); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if !step(corev1beta1.EvidenceRunning) {
			t.Fatal("The gate must run.")
		}
	}
	if got := job.Spec.Template.Spec.InitContainers[0].Env; !slices.ContainsFunc(got, func(e corev1.EnvVar) bool {
		return e.Name == gateTargetEnv && strings.HasPrefix(e.Value, claimCheckName(av)+"."+checkTestNS+".svc:")
	}) {
		t.Errorf("The gate must use the Service of the check: %v", got)
	}
}
