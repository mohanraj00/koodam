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
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// dropAll is the capability list that each restricted container drops.
const dropAll corev1.Capability = "ALL"

// TestLiteLLMWaitsForPostgres checks that the LiteLLM pod of the bundled gateway starts only when
// Postgres accepts TCP connections on its Service (#618). The temporary server of the first
// Postgres init has no TCP port, so the LiteLLM migration does not start in that init.
func TestLiteLLMWaitsForPostgres(t *testing.T) {
	out := render(t, "")
	deps := decode[appsv1.Deployment](t, out, "Deployment", "koodam-litellm")
	if len(deps) != 1 {
		t.Fatalf("got %d LiteLLM Deployments, want 1", len(deps))
	}
	pod := deps[0].Spec.Template.Spec
	if len(pod.InitContainers) != 1 || pod.InitContainers[0].Name != "wait-for-postgres" {
		t.Fatalf("got the init containers %+v, want 1 wait-for-postgres", pod.InitContainers)
	}
	c := pod.InitContainers[0]

	pgs := decode[appsv1.Deployment](t, out, "Deployment", "koodam-postgres")
	if len(pgs) != 1 {
		t.Fatalf("got %d Postgres Deployments, want 1", len(pgs))
	}
	if c.Image != pgs[0].Spec.Template.Spec.Containers[0].Image {
		t.Errorf("the wait image %q is not the Postgres image %q", c.Image, pgs[0].Spec.Template.Spec.Containers[0].Image)
	}
	if !regexp.MustCompile(`@sha256:[0-9a-f]{64}$`).MatchString(c.Image) {
		t.Errorf("the wait image %q has no digest", c.Image)
	}

	// The wait uses the host and the port of the Service, the same address as DATABASE_URL.
	svcs := decode[corev1.Service](t, out, "Service", "koodam-postgres")
	if len(svcs) != 1 || len(svcs[0].Spec.Ports) != 1 || svcs[0].Spec.Ports[0].Port != 5432 {
		t.Fatalf("got the Postgres Services %+v, want 1 with port 5432", svcs)
	}
	env := map[string]string{}
	for _, e := range c.Env {
		env[e.Name] = e.Value
	}
	if env["PGHOST"] != "koodam-postgres.koodam-system.svc" || env["PGPORT"] != "5432" {
		t.Errorf("the wait env %v does not name the Postgres Service", env)
	}
	litellm, _ := litellmObjects(t, out)
	for _, e := range litellm.Env {
		if e.Name == "DATABASE_URL" && !strings.Contains(e.Value, "@"+env["PGHOST"]+":"+env["PGPORT"]+"/") {
			t.Errorf("DATABASE_URL %q does not use the host and the port of the wait", e.Value)
		}
	}
	script := strings.Join(c.Command, " ")
	for _, want := range []string{"until pg_isready", `-h "$PGHOST"`, `-p "$PGPORT"`, "sleep"} {
		if !strings.Contains(script, want) {
			t.Errorf("the wait command %q has no %q", script, want)
		}
	}

	sc := c.SecurityContext
	if sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem ||
		sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		sc.Capabilities == nil || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{dropAll}) {
		t.Errorf("the wait container is not restricted: %+v", sc)
	}
	if c.Resources.Limits.Cpu().IsZero() || c.Resources.Limits.Memory().IsZero() ||
		c.Resources.Requests.Cpu().IsZero() || c.Resources.Requests.Memory().IsZero() {
		t.Errorf("the wait container has no fixed resources: %+v", c.Resources)
	}
}
