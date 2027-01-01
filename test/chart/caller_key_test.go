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

const callerKeyValues = `
apps: {enabled: true}
workspace: {networkPolicy: {namespaces: [shop]}}
egressProxy:
  enabled: true
  clusterIP: 10.96.0.50
  networkPolicy: {apiServer: [{to: [{ipBlock: {cidr: 10.0.0.1/32}}]}]}
gateway:
  bundled:
    litellm:
      modelList:
      - {model_name: assistant, litellm_params: {model: openai/real-model, api_key: os.environ/OPERATOR_KEY}}
    callerKeys:
      providers: [{name: main, api: openai, url: "https://provider.example:8443/v1"}]
      routes: [{model: assistant, provider: main}]
`

// callerKeyDocs gives the rendered objects of the relay.
func callerKeyDocs(t *testing.T, out, kind string) string {
	t.Helper()
	for _, doc := range objects(t, out, kind) {
		if strings.Contains(doc, "name: koodam-key-relay\n") {
			return doc
		}
	}
	t.Fatalf("the chart has no %s of the relay", kind)
	return ""
}

func TestCallerKeyValues(t *testing.T) {
	out, err := helmTemplate(t, callerKeyValues)
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, out)
	}
	config := litellmConfigMap(t, out)
	_, entry, found := strings.Cut(config, "# The entries for the provider key of a caller.")
	if !found {
		t.Fatal("the gateway has no entry for the key of a caller")
	}
	entry, _, _ = strings.Cut(entry, "litellm_settings:")
	for _, s := range []string{"model_name: caller/assistant", "id: caller/assistant",
		"model: openai/real-model", "num_retries: 0",
		"input_cost_per_token: 0", "output_cost_per_token: 0",
		"koodam-key-relay.koodam-system.svc:8080/providers/main"} {
		if !strings.Contains(entry, s) {
			t.Errorf("the entry does not have %q:\n%s", s, entry)
		}
	}
	if strings.Contains(entry, "OPERATOR_KEY") {
		t.Error("the entry has the key of the operator")
	}
	for _, s := range []string{
		"- koodam_caller_key.handler\n",
		"koodam_caller_key.py: |", "allow_dynamic_callback_disabling: false",
	} {
		if !strings.Contains(config, s) {
			t.Errorf("the gateway configuration does not have %q", s)
		}
	}
	for _, s := range []string{`value: "{\"assistant\":\"main\"}"`,
		"--caller-key-relay=http://koodam-key-relay.koodam-system.svc:8080"} {
		if !strings.Contains(out, s) {
			t.Errorf("the install does not have %q", s)
		}
	}
	deployment := callerKeyDocs(t, out, "Deployment")
	for _, s := range []string{
		"replicas: 1\n", "type: Recreate",
		"automountServiceAccountToken: false", "readOnlyRootFilesystem: true",
	} {
		if !strings.Contains(deployment, s) {
			t.Errorf("the relay does not have %q", s)
		}
	}
	policy := callerKeyDocs(t, out, "NetworkPolicy")
	for _, s := range []string{"component: litellm", "component: egress-proxy", "port: 8443"} {
		if !strings.Contains(policy, s) {
			t.Errorf("the policy of the relay does not have %q", s)
		}
	}
}

func TestNoCallerKeyRoute(t *testing.T) {
	out, err := helmTemplate(t, "")
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, out)
	}
	for _, s := range []string{"key-relay", "koodam_caller_key", "KOODAM_CALLER_KEY_ROUTES", "caller/"} {
		if strings.Contains(out, s) {
			t.Errorf("the install with no route has %q", s)
		}
	}
}

func TestCallerKeyValueErrors(t *testing.T) {
	for name, c := range map[string]struct{ old, new, want string }{
		"proxy off": {"egressProxy:\n  enabled: true",
			"egressProxy:\n  enabled: false",
			"needs gateway.mode bundled"},
		"http": {"https://", "http://", "must be an https URL"},
		"user": {"https://", "https://u:p@", "must be an https URL"},
		"api":  {"api: openai", "api: other", "api must be openai or anthropic"},
		"different api": {"api: openai",
			"api: anthropic",
			"must have a litellm_params.model that starts with anthropic/"},
		"no provider": {"provider: main",
			"provider: other",
			"is not in gateway.bundled.callerKeys.providers"},
		"no model": {"{model: assistant,", "{model: other,", "must be the name of one item"},
		"reserved model": {"      modelList:\n",
			"      modelList:\n      - {model_name: caller/other, litellm_params: {model: openai/x}}\n",
			"must not have the model_name caller/other"},
		"provider name": {"name: main", `name: "a/b"`, "name is not correct"},
		"route 2 times": {"routes: [",
			"routes: [{model: assistant, provider: main}, ",
			"model occurs 2 times"},
		"reserved value": {"    callerKeys:",
			"      extraEnvFromSecrets: [{name: KOODAM_CALLER_KEY_ROUTES, secretName: a, secretKey: b}]\n    callerKeys:",
			"must not be KOODAM_CALLER_KEY_ROUTES"},
	} {
		if !strings.Contains(callerKeyValues, c.old) {
			t.Fatalf("%s: the values do not have %q", name, c.old)
		}
		out, err := helmTemplate(t, strings.Replace(callerKeyValues, c.old, c.new, 1))
		if err == nil || !strings.Contains(out+err.Error(), c.want) {
			t.Errorf("%s: the error is %v, want %q", name, err, c.want)
		}
	}
}
