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

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

const (
	registryName = "koodam-model-registry"
	fileDigest   = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	download     = "download: {digest: \"" + fileDigest + "\", size: 2147483648, format: gguf, license: Apache-2.0}"
	smallLocal   = "{model_name: small-local, version: local/small-1, " + download +
		", litellm_params: {model: local/small-1}}"
	fileServer = "modelFiles:\n  enabled: true\n  signingKeySecret: {name: model-signing}\n" +
		"  volume: {persistentVolumeClaim: {claimName: model-files}}\n"
)

// modelList gives the values of a bundled route list with these items.
func modelList(items ...string) string {
	return "gateway: {bundled: {litellm: {modelList: [" + strings.Join(items, ", ") + "]}}}\n"
}

// The chart puts the download key in the registry, and not in the route list.
func TestModelRegistryDownload(t *testing.T) {
	out, err := helmTemplate(t, modelList(smallLocal))
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, out)
	}
	_, config := litellmObjects(t, out)
	if strings.Contains(config, "download") || strings.Contains(config, "gguf") {
		t.Errorf("the route list has the download key:\n%s", config)
	}
	want := `[{"download":{"digest":"` + fileDigest + `","format":"gguf","license":"Apache-2.0",` +
		`"size":2147483648},"model":"small-local","version":"local/small-1"}]`
	if data, _ := registryOf(t, out); data != want {
		t.Errorf("the registry is %q, want %q", data, want)
	}
	if strings.Contains(out, "model-files") {
		t.Error("the model file server is on by default")
	}

	// In the existing mode, gateway.models has the same key.
	out, err = helmTemplate(t, "gateway: {models: [{model_name: small-local, version: local/small-1, "+download+"}]}\n",
		"gateway.mode=existing", "gateway.url=http://gateway.example:4000")
	if data, _ := registryOf(t, out); err != nil || data != want {
		t.Errorf("the existing registry is %q: %v", data, err)
	}
}

func TestModelRegistryDownloadRefusals(t *testing.T) {
	const route = ", litellm_params: {model: local/small-1}}"
	item := func(d string) string {
		return "{model_name: small-local, version: local/small-1, download: " + d + route
	}
	const d = "download"
	for name, tc := range map[string][2]string{
		"no version": {"{model_name: small-local, " + download + ", litellm_params: {model: local/small-1}}",
			"modelList[0].version is necessary for an item with namespaces, retireAfter or download"},
		"not a map": {item("https://files.example/small"), d + " must be a map"},
		"bad digest": {item("{digest: \"sha256:ABC\", size: 1, format: gguf, license: MIT}"),
			d + ".digest must be sha256:"},
		"zero size": {item("{digest: \"" + fileDigest + "\", size: 0, format: gguf, license: MIT}"),
			d + ".size must be the file size in bytes"},
		"fraction size": {item("{digest: \"" + fileDigest + "\", size: 1.5, format: gguf, license: MIT}"),
			d + ".size must be the file size in bytes"},
		"string size": {item("{digest: \"" + fileDigest + "\", size: 2Gi, format: gguf, license: MIT}"),
			d + ".size must be the file size in bytes"},
		"bad format": {item("{digest: \"" + fileDigest + "\", size: 1, format: GGUF, license: MIT}"),
			d + ".format must be"},
		"no license": {item("{digest: \"" + fileDigest + "\", size: 1, format: gguf}"),
			d + ".license must be an SPDX license identifier"},
		"unknown key": {item("{digest: \"" + fileDigest + "\", size: 1, format: gguf, license: MIT, url: x}"),
			d + " has the unknown key url"},
		"two downloads": {smallLocal + ", {model_name: small-local, version: local/small-1, " +
			"litellm_params: {model: local/small-1}}",
			"the items of the model name small-local must have the same version, namespaces, retireAfter and download"},
	} {
		out, err := helmTemplate(t, modelList(tc[0]))
		if err == nil || !strings.Contains(out, tc[1]) {
			t.Errorf("%s is accepted, or the error is not %q: %v\n%s", name, tc[1], err, lastLine(out))
		}
	}
}

// modelFilesOf gives back the Deployment of the model file server.
func modelFilesOf(t *testing.T, out string) appsv1.Deployment {
	t.Helper()
	for _, doc := range objects(t, out, "Deployment") {
		var d appsv1.Deployment
		if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
			t.Fatal(err)
		}
		if d.Name == "koodam-model-files" {
			return d
		}
	}
	t.Fatal("the render has no model file server")
	return appsv1.Deployment{}
}

func TestModelFilesServer(t *testing.T) {
	out, err := helmTemplate(t, modelList(smallLocal)+fileServer)
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, out)
	}
	d := modelFilesOf(t, out)
	pod := d.Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("the model file server gets a ServiceAccount token")
	}
	args := strings.Join(pod.Containers[0].Args, " ")
	for _, a := range []string{"--registry-file=/etc/koodam/models/registry.json",
		"--signing-key-file=/etc/koodam/signing-key/signing-key.pem", "--manifest-validity=24h"} {
		if !strings.Contains(args, a) {
			t.Errorf("the args %q do not have %q", args, a)
		}
	}
	if d.Spec.Template.Annotations["checksum/model-registry"] == "" {
		t.Error("a registry change does not start new pods")
	}
	vols := map[string]bool{}
	for _, v := range pod.Volumes {
		switch {
		case v.ConfigMap != nil && v.ConfigMap.Name == registryName:
			vols["registry"] = true
		case v.Secret != nil && v.Secret.SecretName == "model-signing" && v.Secret.Items[0].Key == "signing-key.pem":
			vols["key"] = true
		case v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == "model-files":
			vols["files"] = true
		}
	}
	if len(vols) != 3 {
		t.Errorf("the volumes are %v, want the registry, the key and the files", vols)
	}
	for _, m := range pod.Containers[0].VolumeMounts {
		if !m.ReadOnly {
			t.Errorf("the mount %s is not read-only", m.Name)
		}
	}
	if !strings.Contains(out, "name: koodam-model-files\n  namespace: koodam-system") {
		t.Error("the render has no Service of the model file server")
	}
}

func TestModelFilesRefusals(t *testing.T) {
	const pin = "{model_name: pinned, version: v/p, litellm_params: {model: v/p}}"
	for name, tc := range map[string][2]string{
		"no download item": {modelList(pin) + fileServer, "modelFiles.enabled needs a registry item with a download key"},
		"no key": {modelList(smallLocal) + strings.Replace(fileServer, "name: model-signing", "name: \"\"", 1),
			"modelFiles.signingKeySecret.name and modelFiles.signingKeySecret.key are necessary"},
		"no volume": {modelList(smallLocal) + strings.Replace(fileServer,
			"{persistentVolumeClaim: {claimName: model-files}}", "{}", 1), "modelFiles.volume is necessary"},
		"long validity": {modelList(smallLocal) + fileServer + "  manifestValidity: 721h\n",
			"modelFiles.manifestValidity must be a duration"},
		"bad validity": {modelList(smallLocal) + fileServer + "  manifestValidity: 1d\n",
			"modelFiles.manifestValidity must be a duration"},
	} {
		out, err := helmTemplate(t, tc[0])
		if err == nil || !strings.Contains(out, tc[1]) {
			t.Errorf("%s is accepted, or the error is not %q: %v\n%s", name, tc[1], err, lastLine(out))
		}
	}
	if out, err := helmTemplate(t, modelList(smallLocal)+fileServer+"  manifestValidity: 720h\n"); err != nil {
		t.Errorf("720h is refused: %v\n%s", err, lastLine(out))
	}
}
