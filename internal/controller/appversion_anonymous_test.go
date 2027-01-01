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
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/appclaim"
)

// Only the check pods of the App in the list of the operator change, also if a template or a label
// of an author asks for it.
func TestAnonymousApp(t *testing.T) {
	const flag = "--anonymous"
	claim := AppClaimCheck{Issuer: limitsIssuer, JWKS: checkTestJWKS, Namespace: checkTestNS, Image: checkTestImage}
	av, _ := checkTestVersion()
	key := av.Namespace + "/" + av.Spec.AppRef.Name
	anonymous := claim
	anonymous.Anonymous = map[string]appclaim.AnonymousApp{key: {App: key, MaxBodyBytes: 9, RequestsPerSecond: 4}}
	for name, c := range map[string]struct {
		change func(*corev1beta1.AppVersion)
		want   bool
	}{
		"the App":         {func(*corev1beta1.AppVersion) {}, true},
		"a different App": {func(av *corev1beta1.AppVersion) { av.Spec.AppRef.Name = "library" }, false},
		"a different App that asks for it": {func(av *corev1beta1.AppVersion) {
			av.Spec.AppRef.Name = "library"
			av.Annotations = map[string]string{"koodam.dev/anonymous": "true"}
			av.Labels = av.Annotations
		}, false},
		"the name in a different namespace": {func(av *corev1beta1.AppVersion) { av.Namespace = "team-c" }, false},
	} {
		av, app := checkTestVersion()
		c.change(av)
		off, err := claim.deployment(av, app, testEgress.ClusterDomain, "")
		if err != nil {
			t.Fatal(err)
		}
		on, err := anonymous.deployment(av, app, testEgress.ClusterDomain, "")
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Join(on.Spec.Template.Spec.Containers[0].Args, " ")
		if strings.Contains(args, flag+" --max-body-bytes 9") != c.want || strings.Contains(args, "--tenants-file") != c.want {
			t.Errorf("%s: the arguments are %s", name, args)
		}
		if (on.Annotations[templateHashAnnotation] != off.Annotations[templateHashAnnotation]) != c.want {
			t.Errorf("%s: the change of the pod template is not correct", name)
		}
		limits := anonymous.limits(av, 2, nil)
		if (limits.App != nil) != c.want || (c.want && *limits.App != appclaim.TenantLimit{Rate: 2, Burst: 2}) {
			t.Errorf("%s: the limit of the App is %+v", name, limits.App)
		}
	}
	// The check of an anonymous App has no key of the tenant token.
	av, app := checkTestVersion()
	d, err := anonymous.deployment(av, app, testEgress.ClusterDomain, "public")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(d.Spec.Template.Spec.Containers[0].Args, "--tenant-token-key-file") {
		t.Error("the check of an anonymous App gets the key of the tenant token")
	}
	c := claim.condition(metav1.ConditionTrue, true, false, true, 1)
	if c.Status != metav1.ConditionFalse || c.Reason != reasonClaimAnonymous {
		t.Errorf("condition: %+v", c)
	}
	if c := claim.condition(metav1.ConditionFalse, true, false, true, 1); c.Reason != "NoNetworkPolicy" {
		t.Errorf("condition with no policy: %+v", c)
	}
}

// If the operator removes an App from the list, the old check pods stop before the new ones start,
// and the claim check is enforced only after the last old pod stops.
func TestAnonymousAppLeavesTheList(t *testing.T) {
	ctx := t.Context()
	c, r, av := tokenWorld(t, tokenClaim)
	r.Egress = checkTestProxy()
	key := av.Namespace + "/" + av.Spec.AppRef.Name
	r.Claim.Anonymous = map[string]appclaim.AnonymousApp{key: {App: key, MaxBodyBytes: 9, RequestsPerSecond: 4}}

	// expect reconciles the version and examines the check Deployment and the condition.
	expect := func(step string, strategy appsv1.DeploymentStrategyType, open bool, reason string) *appsv1.Deployment {
		t.Helper()
		reconcileVersion(t, c, r, av)
		d, live := &appsv1.Deployment{}, &corev1beta1.AppVersion{}
		if err := c.Get(ctx, checkKey(av), d); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(av), live); err != nil {
			t.Fatal(err)
		}
		if d.Spec.Strategy.Type != strategy || permitsAnonymous(&d.Spec.Template.Spec) != open {
			t.Errorf("%s: the strategy is %q and the arguments are %q", step, d.Spec.Strategy.Type,
				d.Spec.Template.Spec.Containers[0].Args)
		}
		got := meta.FindStatusCondition(live.Status.Conditions, condClaimCheck)
		if got == nil || got.Reason != reason || (got.Status == metav1.ConditionTrue) != (reason == "Enforced") {
			t.Errorf("%s: the condition is %+v, want the reason %s", step, got, reason)
		}
		return d
	}

	d := expect("in the list", "", true, reasonClaimAnonymous)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "old-check", Namespace: checkTestNS,
		Labels: d.Spec.Template.Labels}, Spec: d.Spec.Template.Spec}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}

	r.Claim.Anonymous = nil
	expect("not in the list", appsv1.RecreateDeploymentStrategyType, false, reasonClaimAnonymousPods)
	res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(av)})
	if err != nil || res.RequeueAfter <= 0 || res.RequeueAfter > claimCheckWait {
		t.Errorf("With an old pod, the next reconcile is after %s: %v", res.RequeueAfter, err)
	}
	// A different change of the check does not start the new pods while the old pod stays.
	r.Claim.Image += "-2"
	expect("a new image with an old pod", appsv1.RecreateDeploymentStrategyType, false, reasonClaimAnonymousPods)

	if err := c.Delete(ctx, pod); err != nil {
		t.Fatal(err)
	}
	expect("after the old pod", appsv1.RecreateDeploymentStrategyType, false, "Enforced")
	r.Claim.Image += "-3"
	expect("a new image", appsv1.RollingUpdateDeploymentStrategyType, false, "Enforced")
}
