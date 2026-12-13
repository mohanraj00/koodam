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
	"errors"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/podtemplate"
)

// The names of the main containers. spec.podTemplate uses the same names.
const (
	workspaceContainer = "workspace"
	agentContainer     = "agent"
)

var podTemplatePath = field.NewPath("spec", "podTemplate")

// These are condition reasons that more than one controller writes.
const (
	// reasonInvalidPodTemplate is the reason for a spec.podTemplate that Koodam refuses.
	reasonInvalidPodTemplate = "InvalidPodTemplate"
	// reasonInvalid is the reason for a spec that is not valid.
	reasonInvalid = "Invalid"
	// reasonNameConflict is the reason for an object with the correct name and a different owner.
	reasonNameConflict = "NameConflict"
	// reasonRefused is the reason for an object that the API server refused.
	reasonRefused = "Refused"
)

// metaNamespace and metaUID are the keys of the namespace and the owner UID in the metadata of a
// gateway key.
const (
	metaNamespace = "namespace"
	metaUID       = "uid"
)

// managedByLabel and managedByKoodam mark an object that Koodam manages.
const (
	managedByLabel  = "app.kubernetes.io/managed-by"
	managedByKoodam = "koodam"
)

// invalidTemplateError is a spec.podTemplate that the merge refuses. A retry cannot fix it. The
// message has the field paths and the names only, never a value of env.
type invalidTemplateError struct{ errs field.ErrorList }

// Error writes the field path, the type and the detail of each error. It does not write the
// value, so that a later check that returns a value cannot put a credential in the status.
func (e *invalidTemplateError) Error() string {
	msgs := make([]string, 0, len(e.errs))
	for _, fe := range e.errs {
		msg := fe.Field + ": " + fe.Type.String()
		if fe.Detail != "" {
			msg += ": " + fe.Detail
		}
		msgs = append(msgs, msg)
	}
	return strings.Join(msgs, "; ")
}

// isInvalidTemplate reports whether err is a refused spec.podTemplate, and not an API error that
// a retry can fix.
func isInvalidTemplate(err error) bool {
	var e *invalidTemplateError
	return errors.As(err, &e)
}

// mergedStatefulSet returns the StatefulSet of the Workspace with spec.podTemplate.
func (r *WorkspaceReconciler) mergedStatefulSet(ctx context.Context, ws *corev1beta1.Workspace, user string) (
	*appsv1.StatefulSet, error) {
	sts := r.statefulSet(ws, user)
	tmpl, err := withPodTemplate(ctx, r.APIReader, ws.Namespace, sts.Spec.Template, ws.Spec.PodTemplate,
		workspaceContainer, podTemplatePath)
	if err != nil {
		return nil, err
	}
	r.Egress.apply(&tmpl.Spec, ws.Namespace)
	r.Egress.addStartGuard(&tmpl.Spec, r.Egress.guardsNamespace(ws.Namespace), r.Egress.Port)
	sts.Spec.Template = tmpl
	return sts, nil
}

// withPodTemplate merges the user template t into base. It checks only t for Secret references.
// If t is nil, it returns base. path is the field path of t, and main is the main container name.
func withPodTemplate(ctx context.Context, rd client.Reader, ns string, base corev1.PodTemplateSpec,
	t *corev1beta1.PodTemplate, main string, path *field.Path) (corev1.PodTemplateSpec, error) {
	if t == nil {
		return base, nil
	}
	u := &podtemplate.User{Labels: t.Metadata.Labels, Annotations: t.Metadata.Annotations, Spec: t.Spec}
	out, errs := podtemplate.Merge(base, u, main, path)
	if len(errs) == 0 {
		var err error
		spec := path.Child("spec")
		if errs, err = ownedSecrets(ctx, rd, ns, podtemplate.SecretRefs(&t.Spec, spec)); err != nil {
			return base, err
		}
		claims, err := ownedClaims(ctx, rd, ns, podtemplate.ClaimRefs(&t.Spec, spec))
		if err != nil {
			return base, err
		}
		errs = append(errs, claims...)
	}
	isGuard := func(c corev1.Container) bool { return c.Name == startGuardContainer }
	if slices.ContainsFunc(t.Spec.InitContainers, isGuard) || slices.ContainsFunc(t.Spec.Containers, isGuard) {
		errs = append(errs, field.Forbidden(path.Child("spec"), "Koodam uses the container name "+startGuardContainer+"."))
	}
	if len(errs) > 0 {
		return base, &invalidTemplateError{errs: errs}
	}
	syncPresetPythonChecks(&out.Spec, main)
	return out, nil
}

// ownedSecrets refuses each reference to a Secret that a Koodam object owns, for example the
// gateway key or the host key of a different Workspace. The controller can read these Secrets,
// and the user who writes the template maybe cannot. It reads only the metadata. A Secret that
// does not exist is permitted, because the user can make it later.
func ownedSecrets(ctx context.Context, rd client.Reader, ns string, refs []podtemplate.SecretRef) (
	field.ErrorList, error) {
	return koodamRefs(ctx, rd, ns, "Secret", refs, func(m *metav1.PartialObjectMetadata) bool {
		return koodamOwned(m.OwnerReferences)
	})
}

// ownedClaims refuses each reference to a PersistentVolumeClaim that a Koodam object owns or
// labels, for example the home claim of a different Workspace. The StatefulSet makes the home
// claim, so it has no Koodam owner, but it has the Workspace label. It reads only the metadata. A
// claim that does not exist is permitted here. Validate refuses the reserved home claim names.
func ownedClaims(ctx context.Context, rd client.Reader, ns string, refs []podtemplate.ClaimRef) (
	field.ErrorList, error) {
	return koodamRefs(ctx, rd, ns, "PersistentVolumeClaim", refs, func(m *metav1.PartialObjectMetadata) bool {
		return koodamOwned(m.OwnerReferences) || koodamLabeled(m.Labels)
	})
}

// koodamRefs refuses each reference to an object of the core kind that koodam reports as a Koodam
// object. It reads only the metadata, once for each name. A missing object is permitted.
func koodamRefs(ctx context.Context, rd client.Reader, ns, kind string, refs []podtemplate.SecretRef,
	koodam func(*metav1.PartialObjectMetadata) bool) (field.ErrorList, error) {
	var errs field.ErrorList
	owned := map[string]bool{}
	for _, ref := range refs {
		// The API server refuses the pod with an empty name. A Get with an empty name fails each time.
		if ref.Name == "" {
			continue
		}
		isOwned, seen := owned[ref.Name]
		if !seen {
			m := &metav1.PartialObjectMetadata{}
			m.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind(kind))
			err := rd.Get(ctx, types.NamespacedName{Namespace: ns, Name: ref.Name}, m)
			if err != nil && !apierrors.IsNotFound(err) {
				return nil, err
			}
			isOwned = err == nil && koodam(m)
			owned[ref.Name] = isOwned
		}
		if isOwned {
			errs = append(errs, field.Forbidden(ref.Path, "Koodam owns this "+kind+"."))
		}
	}
	return errs, nil
}

// koodamLabeled reports whether labels has a key in the Koodam domain or the Koodam managed-by value.
func koodamLabeled(labels map[string]string) bool {
	for k, v := range labels {
		if strings.HasPrefix(k, podtemplate.ReservedPrefix) || (k == managedByLabel && v == managedByKoodam) {
			return true
		}
	}
	return false
}

// koodamOwned reports whether one of refs is a Koodam object.
func koodamOwned(refs []metav1.OwnerReference) bool {
	for _, o := range refs {
		if gv, err := schema.ParseGroupVersion(o.APIVersion); err == nil && gv.Group == corev1beta1.GroupVersion.Group {
			return true
		}
	}
	return false
}

// capabilityAll is the capability name that drops each Linux capability of a container.
const capabilityAll corev1.Capability = "ALL"
