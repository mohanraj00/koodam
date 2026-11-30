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

// The home PVC of a Workspace has the name home-<workspace>-0. A pod template cannot refer to a
// claim name of this form, also if the claim does not exist yet. A pod that waits for a missing
// claim can bind the home claim of a Workspace that Koodam makes later.
const (
	HomeClaimPrefix = "home-"
	HomeClaimSuffix = "-0"
)

// ClaimRef is a reference to a PersistentVolumeClaim in a pod spec, with the path of its name field.
type ClaimRef = SecretRef

// ClaimRefs returns each PersistentVolumeClaim reference in the volumes of s.
func ClaimRefs(s *corev1.PodSpec, path *field.Path) []ClaimRef {
	var refs []ClaimRef
	for i, v := range s.Volumes {
		if v.PersistentVolumeClaim != nil {
			refs = append(refs, ClaimRef{Name: v.PersistentVolumeClaim.ClaimName,
				Path: path.Child("volumes").Index(i).Child("persistentVolumeClaim", "claimName")})
		}
	}
	return refs
}

// reservedClaims refuses references to the reserved claim names, even if the claim does not exist.
func reservedClaims(s *corev1.PodSpec, path *field.Path) field.ErrorList {
	var errs field.ErrorList
	for _, ref := range ClaimRefs(s, path) {
		if strings.HasPrefix(ref.Name, HomeClaimPrefix) && strings.HasSuffix(ref.Name, HomeClaimSuffix) {
			errs = append(errs, field.Forbidden(ref.Path, "The claim names that start with "+HomeClaimPrefix+
				" and end with "+HomeClaimSuffix+" are reserved for the home of a Workspace."))
		}
	}
	return errs
}
