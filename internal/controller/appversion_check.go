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
	"fmt"
	"slices"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

// The claim check of an AppVersion runs in its own pods in the namespace AppClaimCheck.Namespace.
// The route sends each request to the Service of the check, and the check sends a permitted
// request to the Service of the version. An App pod has no check container, so a container of
// the user shares no port with the check. If no check pod can serve, the request fails.
const (
	// claimUIDLabel has the UID of the AppVersion on each object of its check. An owner reference
	// cannot go to a different namespace, so the label shows the owner.
	claimUIDLabel = "koodam.dev/claim-check"
	// These labels are for the reader of the logs. They are not appLabel and appVersionLabel,
	// because the egress proxy finds the pods of an App with those labels.
	claimNamespaceLabel = "koodam.dev/claim-namespace"
	claimAppLabel       = "koodam.dev/claim-app"
	claimVersionLabel   = "koodam.dev/claim-app-version"
	// claimServiceAccount is the ServiceAccount of the check pods. The chart makes it, and it has
	// no token.
	claimServiceAccount = "koodam-claim"
	// reasonClaimCheckNotReady is the reason of a version that waits for its check pods before the
	// controller changes the objects from a release with the check in the App pod.
	reasonClaimCheckNotReady = "ClaimCheckNotReady"
	// reasonClaimCheckFull is the reason of a version whose check pods do not fit in the maximum of
	// its namespace.
	reasonClaimCheckFull = "ClaimCheckFull"
	// reasonClaimCheckFewer is the reason of a version that serves with fewer check pods than it
	// asks for, because of the same maximum.
	reasonClaimCheckFewer = "ClaimCheckFewer"
	// claimCheckWait is the time between two checks of a version that waits for its check pods or
	// for the end of its old pods.
	claimCheckWait = 5 * time.Second
	// groupKey and kindKey are the JSON fields "group" and "kind" of a reference of the Gateway API.
	groupKey = "group"
	kindKey  = "kind"
)

var referenceGrantGVK = schema.GroupVersionKind{Group: gatewayAPIGroup, Version: "v1beta1", Kind: "ReferenceGrant"}

// claimCheckName is the name of each object of the check of a version. The UID makes it unique
// for two versions with the same name in two namespaces.
func claimCheckName(av *corev1beta1.AppVersion) string { return "kd-" + string(av.UID) }

func (c AppClaimCheck) objectMeta(av *corev1beta1.AppVersion) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: claimCheckName(av), Namespace: c.Namespace, Labels: map[string]string{
		claimUIDLabel: string(av.UID), claimNamespaceLabel: av.Namespace,
		claimAppLabel: av.Spec.AppRef.Name, claimVersionLabel: av.Name}}
}

// podPeer selects the check pods of a version in a NetworkPolicy of a different namespace.
func (c AppClaimCheck) podPeer(av *corev1beta1.AppVersion) networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: c.Namespace}},
		PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{claimUIDLabel: string(av.UID)}}}
}

// claimListenPorts gives back one port of the check container for each port of the app container,
// in the same order.
func claimListenPorts(app []corev1.ContainerPort) []corev1.ContainerPort {
	out := make([]corev1.ContainerPort, 0, len(app))
	for i := range app {
		out = append(out, corev1.ContainerPort{ContainerPort: claimPortBase + int32(i), Protocol: corev1.ProtocolTCP})
	}
	return out
}

// service is the Service that the route and the gate pod use. It has the port names and the port
// numbers of the Service of the version.
func (c AppClaimCheck) service(av *corev1beta1.AppVersion, app []corev1.ContainerPort) *corev1.Service {
	ports := make([]corev1.ServicePort, 0, len(app))
	for i, p := range claimListenPorts(app) {
		ports = append(ports, corev1.ServicePort{Name: app[i].Name, Port: app[i].ContainerPort,
			TargetPort: intstr.FromInt32(p.ContainerPort), Protocol: corev1.ProtocolTCP})
	}
	return &corev1.Service{ObjectMeta: c.objectMeta(av), Spec: corev1.ServiceSpec{
		Selector: map[string]string{claimUIDLabel: string(av.UID)}, Ports: ports}}
}

// referenceGrant lets a route in the namespace of the version use the Service of the check.
func (c AppClaimCheck) referenceGrant(av *corev1beta1.AppVersion) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"from": []any{map[string]any{groupKey: httpRouteGVK.Group, kindKey: httpRouteGVK.Kind, "namespace": av.Namespace}},
		"to":   []any{map[string]any{groupKey: "", kindKey: "Service", metaNameKey: claimCheckName(av)}}}}}
	m := c.objectMeta(av)
	u.SetGroupVersionKind(referenceGrantGVK)
	u.SetName(m.Name)
	u.SetNamespace(m.Namespace)
	u.SetLabels(m.Labels)
	return u
}

// policy is the NetworkPolicy of the check pods. They get ingress from the namespaces of the
// Gateway data plane and, while the gate is open, from the gate pod of the version. They get
// egress only to the pods of the version on their ports, and to the cluster DNS.
func (c AppClaimCheck) policy(av *corev1beta1.AppVersion, app []corev1.ContainerPort,
	from []string) *networkingv1.NetworkPolicy {
	listen := gatePorts(claimListenPorts(app))
	var ingress []networkingv1.NetworkPolicyIngressRule
	if len(from) > 0 {
		ingress = append(ingress, networkingv1.NetworkPolicyIngressRule{Ports: listen,
			From: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key: corev1.LabelMetadataName, Operator: metav1.LabelSelectorOpIn, Values: from}}}}}})
	}
	namespace := &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: av.Namespace}}
	if gateOpen(av) {
		ingress = append(ingress, networkingv1.NetworkPolicyIngressRule{Ports: listen,
			From: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: namespace,
				PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{gateLabel: av.Name}}}}})
	}
	return &networkingv1.NetworkPolicy{ObjectMeta: c.objectMeta(av), Spec: networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{claimUIDLabel: string(av.UID)}},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		Ingress:     ingress,
		Egress: []networkingv1.NetworkPolicyEgressRule{
			{Ports: gatePorts(app), To: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: namespace,
				PodSelector: &metav1.LabelSelector{MatchLabels: appVersionLabels(av)}}}},
			dnsEgress(),
		},
	}}
}

// deployment is the Deployment of the check of a version. app is the pod of the version: the
// check pods use its placement, so that they stay on the nodes of the zone of the App. public is
// the public key of the tenant token, or empty.
func (c AppClaimCheck) deployment(av *corev1beta1.AppVersion, app *corev1.PodSpec, domain, public string) (
	*appsv1.Deployment, error) {
	ports := appContainer(app).Ports
	listen := claimListenPorts(ports)
	m := c.objectMeta(av)
	args := []string{"--issuer", c.Issuer, "--audience", c.Audience, "--caller-claim", c.CallerClaim,
		"--tenant-claim", c.TenantClaim, "--jwks-file", claimDir + "/jwks.json",
		"--app", av.Spec.AppRef.Name, "--version", av.Name, "--namespace", av.Namespace,
		"--metrics-port", "15079",
		"--upstream-host", fmt.Sprintf("%s.%s.svc.%s.", appVersionName(av), av.Namespace, domain)}
	args = append(args, c.zoneArgs()...)
	if c.Headers != "" {
		args = append(args, "--claim-headers", c.Headers)
	}
	if c.Protected.Has(av.Namespace, av.Spec.AppRef.Name) {
		args = append(args, "--protected-records")
	}
	anonymous, isAnonymous := c.anonymous(av)
	if isAnonymous {
		args = append(args, anonymousFlag, "--max-body-bytes", strconv.FormatInt(anonymous.MaxBodyBytes, 10))
	}
	for i, p := range ports {
		args = append(args, "--route", fmt.Sprintf("%d=%d", listen[i].ContainerPort, p.ContainerPort))
	}
	tmpl := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: m.Labels,
		Annotations: map[string]string{claimJWKSAnnotation: c.JWKS}}}
	tmpl.Spec = corev1.PodSpec{
		ServiceAccountName: claimServiceAccount, AutomountServiceAccountToken: new(false), EnableServiceLinks: new(false),
		NodeSelector: app.NodeSelector, Tolerations: app.Tolerations,
		// The check finds the Service of the version by name. The default wait for one DNS answer is
		// 5 seconds, the full limit of the check for a new connection to the App. Then one lost DNS
		// packet gives a 502. With these values, 3 tries are in that limit.
		DNSConfig: &corev1.PodDNSConfig{Options: []corev1.PodDNSConfigOption{
			{Name: "timeout", Value: new("1")}, {Name: "attempts", Value: new("3")}}},
		// The seed file has mode 0440 and this group.
		SecurityContext: &corev1.PodSecurityContext{FSGroup: new(appKeyGroup)},
		Volumes: []corev1.Volume{{Name: claimContainer, VolumeSource: corev1.VolumeSource{
			DownwardAPI: &corev1.DownwardAPIVolumeSource{Items: []corev1.DownwardAPIVolumeFile{{Path: "jwks.json",
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.annotations['" + claimJWKSAnnotation + "']"}}}}}}},
	}
	if app.Affinity != nil && app.Affinity.NodeAffinity != nil {
		tmpl.Spec.Affinity = &corev1.Affinity{NodeAffinity: app.Affinity.NodeAffinity}
	}
	mounts := []corev1.VolumeMount{{Name: claimContainer, MountPath: claimDir, ReadOnly: true}}
	if c.limitsEnabled(av) {
		// The volume is the full ConfigMap with no subPath, so the kubelet updates the file.
		args = append(args, "--tenants-file", tenantsDir+"/"+tenantsFile)
		tmpl.Spec.Volumes = append(tmpl.Spec.Volumes, corev1.Volume{Name: tenantsVolume, VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: m.Name}}}})
		mounts = append(mounts, corev1.VolumeMount{Name: tenantsVolume, MountPath: tenantsDir, ReadOnly: true})
	}
	// A request with no claim has no tenant, so the check of an anonymous App signs no token.
	if public != "" && !isAnonymous {
		tmpl.Annotations[tokenKeyIDAnnotation] = tokenKeyID(public)
		args = append(args, "--tenant-token-key-file", tokenDir+"/"+tokenSeedField)
		if c.CallerLimits {
			args = append(args, "--tenant-token-caller")
		}
		tmpl.Spec.Volumes = append(tmpl.Spec.Volumes, corev1.Volume{Name: tokenVolume, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: m.Name, DefaultMode: new(int32(0o440)),
				Items: []corev1.KeyToPath{{Key: tokenSeedField, Path: tokenSeedField}}}}})
		mounts = append(mounts, corev1.VolumeMount{Name: tokenVolume, MountPath: tokenDir, ReadOnly: true})
	}
	tmpl.Spec.Containers = []corev1.Container{{
		Name: claimContainer, Image: c.Image, Command: []string{"/app-claim-check"}, Args: args, Ports: listen,
		VolumeMounts: mounts, SecurityContext: helperSecurityContext(),
		Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi")}},
		// The check binds its ports in order, so the last port shows that it has all of them.
		ReadinessProbe: &corev1.Probe{PeriodSeconds: 5, ProbeHandler: corev1.ProbeHandler{
			TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(listen[len(listen)-1].ContainerPort)}}},
	}}
	hash, err := templateHash(tmpl)
	if err != nil {
		return nil, err
	}
	m.Annotations = map[string]string{templateHashAnnotation: hash}
	return &appsv1.Deployment{ObjectMeta: m, Spec: appsv1.DeploymentSpec{Replicas: new(checkReplicas(av)),
		Selector: &metav1.LabelSelector{MatchLabels: map[string]string{claimUIDLabel: string(av.UID)}}, Template: tmpl}}, nil
}

// getCheck reads the object of this kind of the check of a version into o. It gives back false if
// there is no object, and errNotOwned if the object is not from the version.
func (c AppClaimCheck) getCheck(ctx context.Context, reader client.Reader, av *corev1beta1.AppVersion,
	o client.Object) (bool, error) {
	err := reader.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: claimCheckName(av)}, o)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err == nil && o.GetLabels()[claimUIDLabel] != string(av.UID) {
		return true, errNotOwned
	}
	return err == nil, err
}

// checkPlaces gives back the number of check pods that a version can have. If the maximum of the
// namespace is too small for the number that it asks for, the version keeps the number that it has,
// and a new version gets 0. The controller has 1 worker, thus 2 versions do not take the last
// places at the same time.
func (r *AppVersionReconciler) checkPlaces(ctx context.Context, av *corev1beta1.AppVersion) (int32, error) {
	list := &appsv1.DeploymentList{}
	if err := r.APIReader.List(ctx, list, client.InNamespace(r.Claim.Namespace),
		client.MatchingLabels{claimNamespaceLabel: av.Namespace}); err != nil {
		return 0, err
	}
	want, own, others := checkReplicas(av), int32(0), int64(0)
	for i := range list.Items {
		d := &list.Items[i]
		n := int32(1)
		if d.Spec.Replicas != nil {
			n = *d.Spec.Replicas
		}
		if d.Labels[claimUIDLabel] == string(av.UID) {
			own = n
		} else {
			others += int64(n)
		}
	}
	if others+int64(want) <= maxNamespaceCheckReplicas {
		return want, nil
	}
	return min(own, want), nil
}

// versionOfCheck gives back the version of an object in the check namespace. An object of a
// different namespace with the same labels has no effect.
func (r *AppVersionReconciler) versionOfCheck(_ context.Context, obj client.Object) []reconcile.Request {
	l := obj.GetLabels()
	if obj.GetNamespace() != r.Claim.Namespace || l[claimNamespaceLabel] == "" || l[claimVersionLabel] == "" {
		return nil
	}
	// The list of namespaces can be shorter than at the time of the create.
	if len(r.Namespaces) > 0 && !slices.Contains(r.Namespaces, l[claimNamespaceLabel]) {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: l[claimNamespaceLabel], Name: l[claimVersionLabel]}}}
}

// prepareCheck makes the check pods of a version with their policy, their limits file and their
// seed. A version from a release with the check in the App pod keeps its old path until the new
// check pods are ready: until then prepareCheck gives back reasonClaimCheckNotReady. The public key
// of the tenant token is in the status before a check pod that serves can have the seed. For the
// old path, applyVersion writes it after the path closes. places is the number of check pods.
func (r *AppVersionReconciler) prepareCheck(ctx context.Context, av *corev1beta1.AppVersion,
	old *corev1beta1.AppVersionStatus, deploy *appsv1.Deployment, places int32) (string, error) {
	app := &appsv1.Deployment{}
	found, err := r.getOwned(ctx, av, app)
	if err != nil {
		return refusal(err)
	}
	oldPath := found && hasClaimSidecar(&app.Spec.Template.Spec)

	if err := applyTenantLimits(ctx, r.Client, r.APIReader, r.Claim, av, true); err != nil {
		return refusal(err)
	}
	public := ""
	if r.Claim.tokenEnabled() {
		if public, err = r.tenantTokenKey(ctx, av); err != nil {
			return refusal(err)
		}
	}
	if !oldPath {
		if err := r.publishTokenKey(ctx, av, old, public); err != nil {
			return "", err
		}
	}
	// The policy is first, so that no check pod starts before its policy.
	pod := &deploy.Spec.Template.Spec
	want := r.Claim.policy(av, appContainer(pod).Ports, r.IngressNamespaces)
	policy := &networkingv1.NetworkPolicy{}
	switch found, err := r.Claim.getCheck(ctx, r.APIReader, av, policy); {
	case err != nil:
		return refusal(err)
	case !found:
		err = r.Create(ctx, want)
		if err != nil {
			return refusal(err)
		}
	case !equality.Semantic.DeepEqual(policy.Spec, want.Spec):
		policy.Spec = want.Spec
		if err := r.Update(ctx, policy); err != nil {
			return refusal(err)
		}
	}
	check, err := r.Claim.deployment(av, pod, r.Egress.ClusterDomain, public)
	if err != nil {
		return "", err
	}
	check.Spec.Replicas = &places
	have := &appsv1.Deployment{}
	switch found, err := r.Claim.getCheck(ctx, r.APIReader, av, have); {
	case err != nil:
		return refusal(err)
	case !found:
		if err := r.Create(ctx, check); err != nil {
			return refusal(err)
		}
	case have.Annotations[templateHashAnnotation] != check.Annotations[templateHashAnnotation] ||
		have.Spec.Replicas == nil || *have.Spec.Replicas != *check.Spec.Replicas:
		strategy, err := r.checkStrategy(ctx, av, have)
		if err != nil {
			return "", err
		}
		if have.Spec.Strategy.Type != strategy {
			have.Spec.Strategy = appsv1.DeploymentStrategy{Type: strategy}
		}
		have.Spec.Template, have.Spec.Replicas = check.Spec.Template, check.Spec.Replicas
		metav1.SetMetaDataAnnotation(&have.ObjectMeta, templateHashAnnotation, check.Annotations[templateHashAnnotation])
		if err := r.Update(ctx, have); err != nil {
			return refusal(err)
		}
	}
	if oldPath && !podsReady(have) {
		return reasonClaimCheckNotReady, nil
	}
	return "", nil
}

// permitsAnonymous tells if a check pod permits requests with no claim.
func permitsAnonymous(pod *corev1.PodSpec) bool {
	return slices.ContainsFunc(pod.Containers, func(c corev1.Container) bool { return slices.Contains(c.Args, anonymousFlag) })
}

// anonymousPods tells if a check pod of the version that permits requests with no claim stays.
func (r *AppVersionReconciler) anonymousPods(ctx context.Context, av *corev1beta1.AppVersion) (bool, error) {
	pods := &corev1.PodList{}
	if err := r.APIReader.List(ctx, pods, client.InNamespace(r.Claim.Namespace),
		client.MatchingLabels{claimUIDLabel: string(av.UID)}); err != nil {
		return false, err
	}
	return slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool {
		return permitsAnonymous(&p.Spec) && p.Status.Phase != corev1.PodFailed && p.Status.Phase != corev1.PodSucceeded
	}), nil
}

// checkStrategy gives back how the Deployment have of the check changes its pods. If the App is not
// anonymous now, each anonymous check pod must stop before a new check pod starts. With a rolling
// update, the old pods would send requests with no claim to the App until the new pods are ready.
func (r *AppVersionReconciler) checkStrategy(ctx context.Context, av *corev1beta1.AppVersion,
	have *appsv1.Deployment) (appsv1.DeploymentStrategyType, error) {
	if _, anonymous := r.Claim.anonymous(av); anonymous {
		return appsv1.RollingUpdateDeploymentStrategyType, nil
	}
	// The Deployment can have the flag with no pod yet.
	open := permitsAnonymous(&have.Spec.Template.Spec)
	if !open {
		var err error
		if open, err = r.anonymousPods(ctx, av); err != nil {
			return "", err
		}
	}
	if open {
		return appsv1.RecreateDeploymentStrategyType, nil
	}
	return appsv1.RollingUpdateDeploymentStrategyType, nil
}

// publishTokenKey writes the public key of the tenant token to the status.
func (r *AppVersionReconciler) publishTokenKey(ctx context.Context, av *corev1beta1.AppVersion,
	old *corev1beta1.AppVersionStatus, public string) error {
	av.Status.TenantTokenKey = public
	if err := r.writeStatus(ctx, av, old); err != nil {
		return err
	}
	*old = *av.Status.DeepCopy()
	return nil
}

// openCheck makes the Service of the check after the old path is closed. The App controller sends
// the route to the check when this Service exists.
func (r *AppVersionReconciler) openCheck(ctx context.Context, av *corev1beta1.AppVersion,
	deploy *appsv1.Deployment) (string, error) {
	err := r.Create(ctx, r.Claim.referenceGrant(av))
	if meta.IsNoMatchError(err) {
		// The App controller shows in the route state that a Gateway does not accept the route.
		logf.FromContext(ctx).Info("The cluster has no ReferenceGrant, so a route cannot use the claim check")
	} else if err != nil && !apierrors.IsAlreadyExists(err) {
		return refusal(err)
	}
	want, have := r.Claim.service(av, appContainer(&deploy.Spec.Template.Spec).Ports), &corev1.Service{}
	found, err := r.Claim.getCheck(ctx, r.APIReader, av, have)
	if err != nil {
		return refusal(err)
	}
	if found && equality.Semantic.DeepEqual(have.Spec.Ports, want.Spec.Ports) {
		return "", nil
	}
	if found {
		// The controller has no update grant for a Service.
		uid := have.UID
		if err := r.Delete(ctx, have, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
			return "", err
		}
	}
	return refusal(r.Create(ctx, want))
}

// refusal changes an error of an object into the reason of the condition Provisioned. An error
// that a retry can correct stays an error.
func refusal(err error) (string, error) {
	switch {
	case errors.Is(err, errNotOwned) || errors.Is(err, errTokenSecret):
		return reasonNameConflict, nil
	case permanent(err):
		return reasonRefused, nil
	}
	return "", err
}

// hasClaimSidecar tells if a pod has the check container of a release before the check pods.
func hasClaimSidecar(pod *corev1.PodSpec) bool {
	return slices.ContainsFunc(pod.InitContainers, func(c corev1.Container) bool { return c.Name == claimContainer })
}

// sidecarPods tells if a pod of the version with the check container of an earlier release stays.
func (r *AppVersionReconciler) sidecarPods(ctx context.Context, av *corev1beta1.AppVersion) (bool, error) {
	pods := &corev1.PodList{}
	if err := r.APIReader.List(ctx, pods, client.InNamespace(av.Namespace),
		client.MatchingLabels(appVersionLabels(av))); err != nil {
		return false, err
	}
	return slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool {
		// A pod that ended, for example after an eviction, gets no request and can stay for a long time.
		return hasClaimSidecar(&p.Spec) && p.Status.Phase != corev1.PodFailed && p.Status.Phase != corev1.PodSucceeded
	}), nil
}

// claimOldPath tells if a version served with the claim check before its check pods existed. Only the
// controller writes the status. A user of the App namespace can make a Service or a Deployment that
// looks like one of an earlier release, so these objects are not sufficient for the route.
func claimOldPath(av *corev1beta1.AppVersion) bool {
	c := meta.FindStatusCondition(av.Status.Conditions, condClaimCheck)
	return c != nil && (c.Status == metav1.ConditionTrue || c.Reason == reasonClaimOldPath)
}

// claimCondition writes the condition ClaimCheck of a version, or removes it if the check is off.
// oldPods is true while a pod with the check container of an earlier release stays, or an anonymous
// check pod of an App that is not anonymous now.
func (r *AppVersionReconciler) claimCondition(ctx context.Context, av *corev1beta1.AppVersion,
	policy metav1.ConditionStatus, applied bool) (oldPods bool, err error) {
	if !r.Claim.enabled() {
		meta.RemoveStatusCondition(&av.Status.Conditions, condClaimCheck)
		return false, nil
	}
	if oldPods, err = r.sidecarPods(ctx, av); err != nil {
		return false, err
	}
	_, anonymous := r.Claim.anonymous(av)
	cond := r.Claim.condition(policy, applied, oldPods, anonymous, av.Generation)
	if cond.Reason == reasonClaimNotApplied && oldPods && claimOldPath(av) {
		cond.Reason = reasonClaimOldPath
		cond.Message = "The version serves with the check container of an earlier release until its check pods can serve."
	}
	if !anonymous {
		open, err := r.anonymousPods(ctx, av)
		if err != nil {
			return false, err
		}
		if open && cond.Status == metav1.ConditionTrue {
			cond.Status, cond.Reason = metav1.ConditionFalse, reasonClaimAnonymousPods
			cond.Message = "A check pod that permits requests with no claim stays. The new check pods start after it stops."
		}
		oldPods = oldPods || open
	}
	meta.SetStatusCondition(&av.Status.Conditions, cond)
	return oldPods, nil
}

// gateWaitsForCheck tells if the gate of a version can wait for its check pods. The controller
// does not watch these pods, so it must read them again.
func (r *AppVersionReconciler) gateWaitsForCheck(av *corev1beta1.AppVersion) bool {
	c := meta.FindStatusCondition(av.Status.Conditions, corev1beta1.AppVersionEvidence)
	return r.Claim.enabled() && gateOpen(av) && c != nil && c.Reason == corev1beta1.EvidenceWaiting
}

// checkWait gives back the time to the next reconcile of a version. reason is the reason of the
// condition Provisioned, and after is the time with no wait for the check.
func (r *AppVersionReconciler) checkWait(av *corev1beta1.AppVersion, reason string, after time.Duration) time.Duration {
	if reason == reasonClaimCheckNotReady || r.gateWaitsForCheck(av) {
		return sooner(after, claimCheckWait)
	}
	if reason == reasonClaimCheckFull || reason == reasonClaimCheckFewer {
		return sooner(after, appLiveWait)
	}
	return after
}

// podsReady tells if each pod of a Deployment has the last template and is Ready.
func podsReady(d *appsv1.Deployment) bool {
	n := d.Status
	return d.Spec.Replicas != nil && n.ObservedGeneration >= d.Generation && n.Replicas == *d.Spec.Replicas &&
		n.UpdatedReplicas == *d.Spec.Replicas && n.ReadyReplicas == *d.Spec.Replicas
}

// deleteCheck deletes the objects of the check of a version. The Service is first, so that the
// version gets no new request. The namespace has a policy that permits no traffic, so a check pod
// that stops after its own policy has no network access.
func (r *AppVersionReconciler) deleteCheck(ctx context.Context, av *corev1beta1.AppVersion) error {
	if !r.Claim.enabled() {
		return nil
	}
	grant := &unstructured.Unstructured{}
	grant.SetGroupVersionKind(referenceGrantGVK)
	for _, o := range []client.Object{&corev1.Service{}, grant, &appsv1.Deployment{}, &corev1.Secret{},
		&corev1.ConfigMap{}, &networkingv1.NetworkPolicy{}} {
		found, err := r.Claim.getCheck(ctx, r.APIReader, av, o)
		if meta.IsNoMatchError(err) || errors.Is(err, errNotOwned) || (err == nil && !found) {
			continue
		}
		if err != nil {
			return err
		}
		uid := o.GetUID()
		if err := r.Delete(ctx, o, client.Preconditions{UID: &uid},
			client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}
