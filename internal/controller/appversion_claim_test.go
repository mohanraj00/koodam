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
	"testing"

	corev1 "k8s.io/api/core/v1"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

func TestAppUserContainerSecurityContext(t *testing.T) {
	// The pods of an App have no check container, with and without an issuer.
	for _, issuer := range []string{"", limitsIssuer} {
		t.Run("issuer="+issuer, func(t *testing.T) {
			av := &corev1beta1.AppVersion{Spec: corev1beta1.AppVersionSpec{
				Template: corev1beta1.AppVersionTemplate{PodTemplate: corev1beta1.PodTemplate{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: corev1beta1.AppContainerName, Image: "registry.example.com/app:test",
								Ports: []corev1.ContainerPort{{ContainerPort: 8080}}},
							{Name: pauseTestSide, Image: "registry.example.com/side:test"},
						},
						InitContainers: []corev1.Container{
							{Name: "init-user", Image: "registry.example.com/init:test"},
							{Name: "init-side", Image: "registry.example.com/side:test",
								RestartPolicy: new(corev1.ContainerRestartPolicyAlways)},
						},
					},
				}},
			}}
			before := av.DeepCopy()
			r := &AppVersionReconciler{Claim: AppClaimCheck{Issuer: issuer, Image: checkTestImage}}
			d, err := r.deployment(context.Background(), av, "")
			if err != nil {
				t.Fatal(err)
			}
			pod := d.Spec.Template.Spec
			init := pod.InitContainers
			if len(pod.Containers) != 2 || len(init) != 2 {
				t.Fatal("The pod must keep each user container and init container.")
			}
			for _, containers := range [][]corev1.Container{pod.Containers, init} {
				for _, c := range containers {
					sc := c.SecurityContext
					if sc == nil || sc.Capabilities == nil {
						t.Errorf("Container %s must have a capability drop.", c.Name)
						continue
					}
					if !reflect.DeepEqual(sc.Capabilities.Drop, []corev1.Capability{capabilityAll}) || len(sc.Capabilities.Add) != 0 {
						t.Errorf("Container %s must drop all capabilities and add none.", c.Name)
					}
					if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
						t.Errorf("Container %s must not permit privilege escalation.", c.Name)
					}
				}
			}
			if !reflect.DeepEqual(av, before) {
				t.Error("The pod builder must not change the user template.")
			}
		})
	}
}

// A template with the name of the check container is not valid: the controller finds the pods of
// an earlier release by this name.
func TestClaimCheckNames(t *testing.T) {
	for name, spec := range map[string]corev1.PodSpec{
		"container":      {Containers: []corev1.Container{{Name: claimContainer}}},
		"init container": {InitContainers: []corev1.Container{{Name: claimContainer}}},
	} {
		if err := (AppClaimCheck{Issuer: "i"}).checkNames(&spec); !isInvalidTemplate(err) {
			t.Errorf("%s: the template with the reserved name is accepted: %v", name, err)
		}
		if err := (AppClaimCheck{}).checkNames(&spec); err != nil {
			t.Errorf("%s: with the check off, the name is not reserved: %v", name, err)
		}
	}
}
