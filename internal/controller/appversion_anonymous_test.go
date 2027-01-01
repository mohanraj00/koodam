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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
