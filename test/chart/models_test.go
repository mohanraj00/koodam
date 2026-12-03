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
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

const registryFlag = "--model-registry-file=/etc/koodam/models/registry.json"

// registryOf gives back the registry ConfigMap data and the manager Deployment of a render.
func registryOf(t *testing.T, out string) (string, appsv1.Deployment) {
	t.Helper()
	data := ""
	for _, doc := range objects(t, out, "ConfigMap") {
		var cm corev1.ConfigMap
		if err := yaml.Unmarshal([]byte(doc), &cm); err != nil {
			t.Fatal(err)
		}
		if cm.Name == "koodam-model-registry" {
			data = cm.Data["registry.json"]
		}
	}
	var manager appsv1.Deployment
	for _, doc := range objects(t, out, "Deployment") {
		var d appsv1.Deployment
		if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
			t.Fatal(err)
		}
		if d.Name == "koodam-controller-manager" {
			manager = d
		}
	}
	return data, manager
}

// The chart removes the registry keys from the route list, and gives the registry to the
// manager as a file. Each item of a model name has the same keys.
func TestModelRegistryBundled(t *testing.T) {
	const list = "gateway:\n  bundled:\n    litellm:\n      modelList:\n" +
		"      - {model_name: small, version: provider/small-2026-01, namespaces: [team-a, team-a], " +
		"retireAfter: 2026-12-01T00:00:00Z, litellm_params: {model: provider/small-2026-01}}\n" +
		"      - {model_name: small, version: provider/small-2026-01, namespaces: [team-a], " +
		"retireAfter: 2026-12-01T00:00:00Z, litellm_params: {model: provider/small-2026-01, rpm: 5}}\n" +
		"      - {model_name: pinned, version: provider/pinned-1, litellm_params: {model: provider/pinned-1}}\n" +
		"      - {model_name: free, litellm_params: {model: provider/free}}\n"
	out, err := helmTemplate(t, list)
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, out)
	}
	_, config := litellmObjects(t, out)
	for _, key := range []string{"version:", "namespaces:", "retireAfter:", "team-a"} {
		if strings.Contains(config, key) {
			t.Errorf("the route list has %q:\n%s", key, config)
		}
	}
	for _, s := range []string{"model: provider/small-2026-01", "model: provider/pinned-1", "model: provider/free"} {
		if !strings.Contains(config, s) {
			t.Errorf("the route list does not have %q", s)
		}
	}
	data, manager := registryOf(t, out)
	var got []map[string]any
	if err := json.Unmarshal([]byte(data), &got); err != nil {
		t.Fatalf("the registry is not JSON: %v: %q", err, data)
	}
	want := []map[string]any{
		{"model": "small", "version": "provider/small-2026-01", "namespaces": []any{"team-a"},
			"retireAfter": "2026-12-01T00:00:00Z"},
		{"model": "pinned", "version": "provider/pinned-1"},
	}
	if g, w := mustJSON(t, got), mustJSON(t, want); g != w {
		t.Errorf("the registry is %s, want %s", g, w)
	}
	pod := manager.Spec.Template
	if !strings.Contains(strings.Join(pod.Spec.Containers[0].Args, " "), registryFlag) ||
		pod.Annotations["checksum/model-registry"] == "" {
		t.Errorf("the manager does not read the registry: %v %v", pod.Spec.Containers[0].Args, pod.Annotations)
	}
	mounted := false
	for _, v := range pod.Spec.Volumes {
		mounted = mounted || (v.ConfigMap != nil && v.ConfigMap.Name == "koodam-model-registry")
	}
	if !mounted {
		t.Error("the manager does not mount the registry ConfigMap")
	}

	// With no version, the install has no registry.
	plain, err := helmTemplate(t, "gateway: {bundled: {litellm: {modelList: "+
		"[{model_name: free, litellm_params: {model: provider/free}}]}}}\n")
	if data, _ := registryOf(t, plain); err != nil || data != "" || strings.Contains(plain, registryFlag) {
		t.Errorf("the install with no version has a registry: %v", err)
	}

	// The registry has only the items of the zone of the install.
	zoned, err := helmTemplate(t, "zone: {name: zone-a}\ngateway: {bundled: {litellm: {modelList: ["+
		"{model_name: a, zone: zone-a, version: v/a, litellm_params: {model: v/a}}, "+
		"{model_name: b, zone: zone-b, version: v/b, litellm_params: {model: v/b}}]}}}\n")
	if data, _ := registryOf(t, zoned); err != nil || data != `[{"model":"a","version":"v/a"}]` {
		t.Errorf("the registry of zone-a is %q: %v", data, err)
	}
}

// The chart refuses an item that does not pin its version.
func TestModelRegistryRefusals(t *testing.T) {
	const route = "litellm_params: {model: v/small}"
	const noVersion = "modelList[0].version is necessary"
	for name, tc := range map[string][2]string{
		"namespaces and no version": {"{model_name: small, namespaces: [team-a], " + route + "}",
			noVersion},
		"retireAfter and no version": {"{model_name: small, retireAfter: 2026-12-01T00:00:00Z, " + route + "}",
			noVersion},
		"version not a string": {"{model_name: small, version: 7, " + route + "}",
			noVersion},
		"route not the version": {"{model_name: small, version: v/other, " + route + "}",
			"modelList[0].litellm_params.model must be equal to gateway.bundled.litellm.modelList[0].version"},
		"no route": {"{model_name: small, version: v/small}",
			"modelList[0].litellm_params.model must be equal"},
		"no model name": {"{version: v/small, " + route + "}", "modelList[0].model_name is necessary"},
		"empty namespaces": {"{model_name: small, version: v/small, namespaces: [], " + route + "}",
			"modelList[0].namespaces must be a list"},
		"bad namespace": {"{model_name: small, version: v/small, namespaces: [Team_A], " + route + "}",
			"modelList[0].namespaces must be a list"},
		"bad time": {"{model_name: small, version: v/small, retireAfter: \"2026-12-01\", " + route + "}",
			"modelList[0].retireAfter must be an RFC 3339 time"},
		"two versions": {"{model_name: small, version: v/small, " + route + "}, " +
			"{model_name: small, litellm_params: {model: v/old}}",
			"the items of the model name small must have the same version"},
	} {
		out, err := helmTemplate(t, "gateway: {bundled: {litellm: {modelList: ["+tc[0]+"]}}}\n")
		if err == nil || !strings.Contains(out, tc[1]) {
			t.Errorf("%s is accepted, or the error is not %q: %v\n%s", name, tc[1], err, lastLine(out))
		}
	}
	out, err := helmTemplate(t, "gateway: {models: [{model_name: small, version: v/small}]}\n")
	if err == nil || !strings.Contains(out, "gateway.models is for the existing mode") {
		t.Errorf("gateway.models is accepted in the bundled mode: %v", err)
	}
}

// For an existing gateway, gateway.models gives the registry with no route.
func TestModelRegistryExisting(t *testing.T) {
	existing := []string{"gateway.mode=existing", "gateway.url=http://gateway.example:4000"}
	out, err := helmTemplate(t, "gateway:\n  models:\n  - {model_name: small, version: provider/small-2026-01, "+
		"namespaces: [team-a], retireAfter: 2026-12-01T00:00:00Z}\n", existing...)
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, out)
	}
	data, manager := registryOf(t, out)
	want := `[{"model":"small","namespaces":["team-a"],"retireAfter":"2026-12-01T00:00:00Z",` +
		`"version":"provider/small-2026-01"}]`
	if data != want || !strings.Contains(strings.Join(manager.Spec.Template.Spec.Containers[0].Args, " "), registryFlag) {
		t.Errorf("the registry is %q, want %q", data, want)
	}
	for name, tc := range map[string][2]string{
		"no version": {"[{model_name: small}]", "gateway.models[0].version is necessary"},
		"a route": {"[{model_name: small, version: v/s, litellm_params: {model: v/s}}]",
			"gateway.models[0] has litellm_params"},
		"two items": {"[{model_name: s, version: v/s}, {model_name: s, version: v/t}]",
			"is in gateway.models more than one time"},
		"not a list":    {"{model_name: s}", "gateway.models must be a list"},
		"not a map":     {"[small]", "gateway.models[0] must be a map"},
		"bad time":      {"[{model_name: s, version: v/s, retireAfter: soon}]", "gateway.models[0].retireAfter must be"},
		"no model_name": {"[{version: v/s}]", "gateway.models[0].model_name is necessary"},
	} {
		out, err := helmTemplate(t, "gateway: {models: "+tc[0]+"}\n", existing...)
		if err == nil || !strings.Contains(out, tc[1]) {
			t.Errorf("%s is accepted, or the error is not %q: %v\n%s", name, tc[1], err, lastLine(out))
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}
