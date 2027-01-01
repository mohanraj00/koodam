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
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// protectedValues is an install with Apps, the egress proxy and the bundled gateway.
const protectedValues = "egressProxy: {enabled: true, clusterIP: 10.96.0.50, networkPolicy: {enabled: false}}\n" +
	"workspace: {networkPolicy: {namespaces: [dev]}}\ngateway: {bundled: {guard: {enabled: true}}}\n" +
	"conversion: {enabled: false}\n"

// container gives the first container of a rendered Deployment.
func container(t *testing.T, out, name string) corev1.Container {
	t.Helper()
	got := decode[appsv1.Deployment](t, out, "Deployment", name)
	if len(got) != 1 {
		t.Fatalf("got %d Deployments %s, want 1", len(got), name)
	}
	return got[0].Spec.Template.Spec.Containers[0]
}

// The manager and the egress proxy get the list only if the Apps are on and the list has an App.
func TestProtectedRecords(t *testing.T) {
	const list = "apps.protectedRecords={dev/shop,dev/books}"
	const flag = "--protected-apps=dev/shop,dev/books"
	for name, set := range map[string][]string{"the default": {setApps}, "the list with no Apps": {list}} {
		out := render(t, protectedValues, set...)
		if strings.Contains(out, "protected-apps") {
			t.Errorf("%s: the chart has the flag", name)
		}
	}
	off, on := render(t, protectedValues, setApps), render(t, protectedValues, setApps, list)
	if annotation(t, off) != annotation(t, on) {
		t.Error("the list starts the gateway again")
	}
	if manager := decode[appsv1.Deployment](t, on, "Deployment", "koodam-controller-manager"); len(manager) != 1 ||
		!slices.Contains(manager[0].Spec.Template.Spec.Containers[0].Args, flag) {
		t.Error("the manager does not get the list")
	}
	// The manager writes tenant names to its log also with no egress proxy.
	if noProxy := render(t, "", setApps, list); !slices.Contains(
		container(t, noProxy, "koodam-controller-manager").Args, flag) {
		t.Error("with no egress proxy, the manager does not get the list")
	}
	if !slices.Contains(container(t, on, proxyName).Args, flag) {
		t.Error("the egress proxy does not get the list")
	}
	for _, name := range []string{"koodam-litellm", "koodam-postgres"} {
		if !reflect.DeepEqual(container(t, off, name), container(t, on, name)) {
			t.Errorf("the list changes the pod of %s", name)
		}
	}
}
