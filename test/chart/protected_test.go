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
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// protectedValues is an install with Apps, the egress proxy and the guard of the gateway.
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

// Each part gets its protected configuration only if the Apps are on and the list has an App.
func TestProtectedRecords(t *testing.T) {
	const list = "apps.protectedRecords={dev/shop,dev/books}"
	const flag, apps = "--protected-apps=dev/shop,dev/books", "dev/shop,dev/books"
	words := []string{"protected-apps", "protected-log.json", "name: KOODAM_PROTECTED_APPS", "disable_error_logs",
		"disable_add_user_agent_to_request_tags", "log_min_messages"}
	for name, set := range map[string][]string{"the default": {setApps}, "the list with no Apps": {list}} {
		out := render(t, protectedValues, set...)
		for _, word := range words {
			if strings.Contains(out, word) {
				t.Errorf("%s: the chart has %q", name, word)
			}
		}
		if got := container(t, out, "koodam-litellm").Args; !slices.Equal(got,
			[]string{"--config", "/etc/litellm/config.yaml", "--port", "4000"}) {
			t.Errorf("%s: the gateway has the arguments %q", name, got)
		}
	}
	off, on := render(t, protectedValues, setApps), render(t, protectedValues, setApps, list)
	if annotation(t, off) == annotation(t, on) {
		t.Error("the list does not start the gateway again")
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
	// A new database pod can lose its data, so the list must not change the pod.
	if !reflect.DeepEqual(container(t, off, "koodam-postgres"), container(t, on, "koodam-postgres")) {
		t.Error("the list changes the database pod")
	}
	gateway := container(t, on, "koodam-litellm")
	if !slices.Equal(gateway.Args[4:], []string{"--log_config", "/etc/litellm/protected-log.json"}) ||
		!slices.Contains(gateway.Env, corev1.EnvVar{Name: "KOODAM_PROTECTED_APPS", Value: apps}) {
		t.Errorf("the gateway has the arguments %q", gateway.Args)
	}
	if !slices.ContainsFunc(gateway.Env, func(e corev1.EnvVar) bool {
		return strings.HasSuffix(e.Value, ":5432/litellm?options=-c%20log_min_messages%3Dfatal")
	}) {
		t.Error("the database can log an error of a statement of the gateway")
	}
	files := decode[corev1.ConfigMap](t, on, "ConfigMap", "koodam-litellm")[0].Data
	for _, word := range words[3:5] {
		if !strings.Contains(files["config.yaml"], "\n  "+word+": true\n") {
			t.Errorf("the gateway configuration does not have %q:\n%s", word, files["config.yaml"])
		}
	}
	// No logger of the gateway has a handler that writes.
	var log struct {
		Handlers map[string]map[string]string
		Root     struct{ Handlers []string }
		Loggers  map[string]struct {
			Handlers  []string
			Propagate *bool
		}
	}
	if err := json.Unmarshal([]byte(files["protected-log.json"]), &log); err != nil {
		t.Fatal(err)
	}
	if len(log.Handlers) != 1 || log.Handlers["none"]["class"] != "logging.NullHandler" ||
		!slices.Equal(log.Root.Handlers, []string{"none"}) {
		t.Errorf("the log configuration has a handler that writes: %+v", log)
	}
	for _, name := range []string{"uvicorn", "uvicorn.access", "uvicorn.error", "LiteLLM", "LiteLLM Proxy",
		"LiteLLM Router"} {
		l, ok := log.Loggers[name]
		if !ok || !slices.Equal(l.Handlers, []string{"none"}) || l.Propagate == nil || *l.Propagate {
			t.Errorf("the logger %s can write: %+v", name, l)
		}
	}
	// A variable from a Secret must not replace the list.
	env := protectedValues + "apps: {enabled: true}\n"
	env = strings.Replace(env, "bundled: {", "bundled: {litellm: {extraEnvFromSecrets: [{name: KOODAM_PROTECTED_APPS, "+
		"secretName: s, secretKey: k}]}, ", 1)
	if out, err := helmTemplate(t, env); err == nil || !strings.Contains(out, "must not be KOODAM_PROTECTED_APPS") {
		t.Errorf("a Secret can set the list of the gateway: %v", err)
	}
}
