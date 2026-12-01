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

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

func TestEntryKubeconfig(t *testing.T) {
	dir := t.TempDir()
	one := filepath.Join(dir, "kube 1", "config")
	two := filepath.Join(dir, "kube2.yaml")
	sep := string(filepath.ListSeparator)
	t.Chdir(dir)
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, flag, env, want string
		many                  bool
	}{
		{name: "no KUBECONFIG"},
		{name: "one path", env: one, want: one},
		{name: "a path with a space", env: one, want: one},
		{name: "empty list items", env: sep + one + sep, want: one},
		{name: "a relative path", env: "kube2.yaml", want: filepath.Join(wd, "kube2.yaml")},
		{name: "more than one path", env: one + sep + two, many: true},
		{name: "the flag wins", flag: two, env: one, want: two},
		{name: "the flag wins over many paths", flag: two, env: one + sep + two, want: two},
	} {
		got, many, err := entryKubeconfig(c.flag, c.env)
		if err != nil || got != c.want || many != c.many {
			t.Errorf("%s: got %q, %v, %v; want %q, %v", c.name, got, many, err, c.want, c.many)
		}
	}
}

func TestSSHSetupPinsTheKubeconfigOfKUBECONFIG(t *testing.T) {
	p, _ := sshHome(t)
	path := filepath.Join(t.TempDir(), "my kube", "config")
	t.Setenv("KUBECONFIG", path)
	kube := newKube(t, nil, testWorkspace(hostKey, corev1beta1.WorkspaceRunning))
	out, err := runSSHEnv(&env{kube: kube, namespace: testNS, context: "ctx"}, "", "ssh", "setup", wsName, "--yes")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	q, err := proxyArg("kubeconfig path", path)
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, read(t, p.hostFile()), " --context 'ctx' --kubeconfig "+q+" tunnel "+testNS+"/main\n")
	if strings.Contains(out, "Warning") {
		t.Errorf("setup warned with 1 path:\n%s", out)
	}
}

func TestSSHSetupWarnsForManyKUBECONFIGPaths(t *testing.T) {
	p, _ := sshHome(t)
	dir := t.TempDir()
	t.Setenv("KUBECONFIG", filepath.Join(dir, "a")+string(filepath.ListSeparator)+filepath.Join(dir, "b"))
	kube := newKube(t, nil, testWorkspace(hostKey, corev1beta1.WorkspaceRunning))
	out, err := runSSHEnv(&env{kube: kube, namespace: testNS, context: "ctx"}, "", "ssh", "setup", wsName, "--yes")
	if err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	}
	wantAll(t, out, "Warning: KUBECONFIG has more than 1 path", "--kubeconfig")
	wantAll(t, read(t, p.hostFile()), " --context 'ctx' tunnel "+testNS+"/main\n")
}
