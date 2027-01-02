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
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/appclaim"
	"github.com/mohanraj00/koodam/internal/protect"
)

const (
	// claimContainer is the name of the container that checks the signed claim of a caller.
	claimContainer = "koodam-claim"
	// claimDir has the JWKS file in the check container.
	claimDir = "/etc/koodam-claim"
	// claimJWKSAnnotation has the JWKS of the issuer in the pod. The keys are public. A change
	// of the JWKS changes the pod template, so the Deployment makes new check pods.
	claimJWKSAnnotation = "koodam.dev/claim-jwks"
	// claimPortBase is the first port of the check container.
	claimPortBase = 15080
	// msgClaimName is the message for a template that uses the name of the check container.
	msgClaimName = "the name is reserved for the claim check container"
	// reasonClaimNotApplied is the reason of ClaimCheck=False while the objects of the version
	// stay from an earlier template.
	reasonClaimNotApplied = "NotApplied"
	// reasonClaimOldPods is the reason of ClaimCheck=False until the last pod with the check
	// container of an earlier release stops.
	reasonClaimOldPods = "OldPods"
	// reasonClaimAnonymousPods is the reason of ClaimCheck=False for an App that is not anonymous
	// now, until its last anonymous check pod stops.
	reasonClaimAnonymousPods = "AnonymousPods"
	// anonymousFlag is the flag of a check pod that permits requests with no claim.
	anonymousFlag = "--anonymous"
	// reasonClaimOldPath is the reason of ClaimCheck=False while a version from an earlier release
	// serves with the check container in its pods.
	reasonClaimOldPath = "OldPath"
	// reasonClaimAnonymous is the reason of ClaimCheck=False for an App that gets requests with no
	// claim.
	reasonClaimAnonymous = "Anonymous"
	// condClaimCheck shows if the claim check protects the version.
	condClaimCheck = "ClaimCheck"
)

// AppClaimCheck is the configuration of the signed claim check at the ingress of each App. The
// operator configures it. If Issuer is empty, the versions have no check pods.
type AppClaimCheck struct {
	Issuer, Audience, CallerClaim, TenantClaim string
	// Zone is the zone of the install. ZoneClaim is the claim with the zone of the caller. With
	// a zone claim, the check refuses a caller of a different zone.
	Zone, ZoneClaim string
	// RequireZoneClaim refuses a token with no zone claim.
	RequireZoneClaim bool
	// Headers is the JSON list of the claims that the app container gets in a header
	// (appclaim.ParseClaimHeaders). It is empty with no such claim.
	Headers string
	// JWKS is the JWKS document of the issuer.
	JWKS string
	// Namespace is the namespace of the check pods. Only the operator has access to it.
	Namespace string
	// Image is the image with /app-claim-check.
	Image string
	// TenantToken makes the check container sign a tenant token for the tenant of each request.
	// It has an effect only with a tenant claim.
	TenantToken bool
	// CallerLimits makes the check container put the caller label in the tenant token. The gateway
	// and the egress proxy must have the same option.
	CallerLimits bool
	// Tenants is the configuration for a tenant label with no TenantQuota.
	Tenants AppTenantLimits
	// Protected has the Apps whose spans have no caller and no tenant.
	Protected protect.Apps
	// Anonymous has the Apps that get requests with no claim, by namespace/name. Only the operator
	// selects them.
	Anonymous map[string]appclaim.AnonymousApp
}

// anonymous gives back the limits of the App of a version if it gets requests with no claim.
func (c AppClaimCheck) anonymous(av *corev1beta1.AppVersion) (appclaim.AnonymousApp, bool) {
	a, ok := c.Anonymous[av.Namespace+"/"+av.Spec.AppRef.Name]
	return a, ok
}

func (c AppClaimCheck) enabled() bool { return c.Issuer != "" }

// zoneArgs gives back the zone flags of the check container. An install with no zone has none,
// so its pod template does not change.
func (c AppClaimCheck) zoneArgs() []string {
	if c.Zone == "" {
		return nil
	}
	args := []string{"--zone", c.Zone}
	if c.ZoneClaim != "" {
		args = append(args, "--zone-claim", c.ZoneClaim)
	}
	if c.RequireZoneClaim {
		args = append(args, "--zone-require-claim")
	}
	return args
}

// checkNames refuses a template with a container that has the name of the check container. The
// controller finds the pods of a release with the check in the App pod by this name.
func (c AppClaimCheck) checkNames(pod *corev1.PodSpec) error {
	if !c.enabled() {
		return nil
	}
	var errs field.ErrorList
	for _, ct := range slices.Concat(pod.Containers, pod.InitContainers) {
		if ct.Name == claimContainer {
			errs = append(errs, field.Invalid(field.NewPath("spec", "podTemplate", "spec", "containers"), ct.Name, msgClaimName))
		}
	}
	if len(errs) > 0 {
		return &invalidTemplateError{errs: errs}
	}
	return nil
}

// condition gives back the condition ClaimCheck. The check protects the version only if the
// NetworkPolicy of the version exists: with no policy, a pod of the cluster can call the app
// container directly. policy is the status of the condition TracedEgress. applied shows that
// this reconcile made the objects of the version and of its check equal to the template. Objects
// that stay from an earlier template can send traffic to the app container with no check, so the
// condition is not true for them. oldPods shows that a pod with the check container of an earlier
// release stays. anonymous shows that the App gets requests with no claim.
func (c AppClaimCheck) condition(policy metav1.ConditionStatus, applied, oldPods, anonymous bool, generation int64) metav1.Condition {
	cond := metav1.Condition{Type: condClaimCheck, Status: metav1.ConditionTrue, Reason: "Enforced",
		Message:            "Each request to the version needs a signed claim of the issuer.",
		ObservedGeneration: generation}
	switch {
	case policy != metav1.ConditionTrue:
		cond.Status, cond.Reason = metav1.ConditionFalse, "NoNetworkPolicy"
		cond.Message = "The version has no NetworkPolicy, so a pod of the cluster can call the app container with no claim."
	case !applied:
		cond.Status, cond.Reason = metav1.ConditionFalse, reasonClaimNotApplied
		cond.Message = "The controller did not apply the objects of the version, so the objects can be without the claim check."
	case oldPods:
		cond.Status, cond.Reason = metav1.ConditionFalse, reasonClaimOldPods
		cond.Message = "A pod with the check container of an earlier release stays."
	case anonymous:
		cond.Status, cond.Reason = metav1.ConditionFalse, reasonClaimAnonymous
		cond.Message = "The operator permits requests with no claim for this App (apps.anonymous)."
	}
	return cond
}
