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

package podtemplate

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// ReservedSecretPrefix is the name prefix of the Secrets that hold the gateway key of an Agent
// run. A pod template cannot refer to these Secrets, thus a run cannot read the key of a
// different run in the same namespace.
const ReservedSecretPrefix = "kd-"

// TestKeySecretPrefix is the name prefix of the TestKey slot Secrets. It is not
// ReservedSecretPrefix, so a slot name is never the run Secret name "kd-<agent>" of an Agent.
// A pod template cannot refer to these Secrets.
const TestKeySecretPrefix = "kt-"

// These are the names of the Secrets that Koodam makes for a Workspace or for the CLI login. A
// pod template cannot refer to these names, also if the Secret does not exist yet.
const (
	LoginSecret         = "koodam-login"
	GatewaySecretSuffix = "-gateway"
	HostKeySecretSuffix = "-ssh-host"
)

// SecretRef is a reference to a Secret in a pod spec, with the path of its name field.
type SecretRef struct {
	Name string
	Path *field.Path
}

// SecretRefs returns each Secret reference in the volumes, the projected volumes, env and envFrom
// of each container and init container of s. Validate refuses ephemeral containers.
func SecretRefs(s *corev1.PodSpec, path *field.Path) []SecretRef {
	var refs []SecretRef
	add := func(name string, p *field.Path) { refs = append(refs, SecretRef{Name: name, Path: p}) }
	for i, v := range s.Volumes {
		p := path.Child("volumes").Index(i)
		if v.Secret != nil {
			add(v.Secret.SecretName, p.Child("secret", "secretName"))
		}
		if v.Projected != nil {
			for j, src := range v.Projected.Sources {
				if src.Secret != nil {
					add(src.Secret.Name, p.Child("projected", "sources").Index(j).Child("secret", "name"))
				}
			}
		}
	}
	containers := func(cs []corev1.Container, p *field.Path) {
		for i, c := range cs {
			cp := p.Index(i)
			for j, e := range c.Env {
				if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
					add(e.ValueFrom.SecretKeyRef.Name, cp.Child("env").Index(j).Child("valueFrom", "secretKeyRef", "name"))
				}
			}
			for j, e := range c.EnvFrom {
				if e.SecretRef != nil {
					add(e.SecretRef.Name, cp.Child("envFrom").Index(j).Child("secretRef", "name"))
				}
			}
		}
	}
	containers(s.InitContainers, path.Child("initContainers"))
	containers(s.Containers, path.Child("containers"))
	return refs
}

// reservedSecrets refuses references to reserved Secret names, even if the Secret does not exist.
func reservedSecrets(s *corev1.PodSpec, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	for _, ref := range SecretRefs(s, path) {
		if ref.Name == LoginSecret || strings.HasSuffix(ref.Name, GatewaySecretSuffix) ||
			strings.HasSuffix(ref.Name, HostKeySecretSuffix) {
			errs = append(errs, field.Forbidden(ref.Path, "The Secret name "+LoginSecret+" and the names that end with "+
				GatewaySecretSuffix+" or "+HostKeySecretSuffix+" are reserved for a Workspace."))
			continue
		}
		for _, prefix := range []string{ReservedSecretPrefix, TestKeySecretPrefix} {
			if strings.HasPrefix(ref.Name, prefix) {
				errs = append(errs, field.Forbidden(ref.Path,
					"The pod template cannot refer to a Secret with the prefix "+prefix+"."))
			}
		}
	}
	return errs
}
