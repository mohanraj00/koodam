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

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/evidence"
)

const (
	// gateDNSNamespace is the namespace of the cluster DNS.
	gateDNSNamespace = "kube-system"
	// gateDNSPort is the port of the cluster DNS.
	gateDNSPort = 53
)

// versionPolicy makes the NetworkPolicy of the app pods.
func (r *AppVersionReconciler) versionPolicy(av *corev1beta1.AppVersion, ports []corev1.ContainerPort) *networkingv1.NetworkPolicy {
	from := r.IngressNamespaces
	if r.Claim.enabled() {
		from = nil
	}
	policy := r.Egress.policy(appVersionMeta(av), appVersionLabels(av), ports, from)
	if policy == nil {
		return nil
	}
	if len(av.Spec.Template.Rules) > 0 {
		for _, rule := range r.APIServerEgress {
			policy.Spec.Egress = append(policy.Spec.Egress, *rule.DeepCopy())
		}
	}
	switch {
	case r.Claim.enabled():
		// Only the check pods of the version can send a request to the app pods. The Gateway and the
		// gate pod send their requests to the check.
		policy.Spec.Ingress = []networkingv1.NetworkPolicyIngressRule{{Ports: gatePorts(ports),
			From: []networkingv1.NetworkPolicyPeer{r.Claim.podPeer(av)}}}
	case gateOpen(av):
		// The gate pod sends test messages to the app pods until the gate ends.
		policy.Spec.Ingress = append(policy.Spec.Ingress, gateIngress(av, ports))
	}
	return policy
}

// gatePassed is true if the weights of the spec apply to the version: the version has no gate, or
// the controller accepted a record with the verdict pass that applies to the spec.
func gatePassed(av *corev1beta1.AppVersion) bool {
	return av.Spec.Gate == nil || (av.Status.Evidence != nil && av.Status.Evidence.Verdict == corev1beta1.EvidencePass &&
		meta.IsStatusConditionTrue(av.Status.Conditions, corev1beta1.AppVersionEvidence) && recordApplies(av))
}

// recordApplies is true if the record of a gated version is a record for its spec. A controller
// before v0.7.4 ignores contentDigest and releaseGates, so it can write a record for less than the
// spec declares. A spec with none of these fields has no such record. Its record always applies,
// so an upgrade never stops the traffic of a version from before v0.7.4.
func recordApplies(av *corev1beta1.AppVersion) bool {
	rec, kind := av.Status.Evidence, gateRecordKind(av)
	if av.Spec.Gate.ContentDigest == "" && kind == corev1beta1.EvidenceGateResult {
		return true
	}
	app := appContainer(&av.Spec.Template.PodTemplate.Spec)
	if app == nil {
		return false
	}
	digest, pinned := evidence.ImageDigest(app.Image)
	return pinned && rec.Subject == gateSubject(av, digest) &&
		(rec.RecordKind == kind || (rec.RecordKind == "" && kind == corev1beta1.EvidenceGateResult))
}

// gateOpen is true while the gate of the version has no end state. Only then the gate pod needs a
// path to the pods of the version.
func gateOpen(av *corev1beta1.AppVersion) bool {
	return av.Spec.Gate != nil && av.Status.Evidence == nil &&
		!meta.IsStatusConditionFalse(av.Status.Conditions, corev1beta1.AppVersionEvidence)
}

func gatePorts(ports []corev1.ContainerPort) []networkingv1.NetworkPolicyPort {
	tcp := corev1.ProtocolTCP
	out := make([]networkingv1.NetworkPolicyPort, 0, len(ports))
	for _, p := range ports {
		out = append(out, networkingv1.NetworkPolicyPort{Protocol: &tcp, Port: new(intstr.FromInt32(p.ContainerPort))})
	}
	return out
}

// gateIngress is the rule of the NetworkPolicy of the version that permits ingress from the gate
// pod of this version, on the ports of the version.
func gateIngress(av *corev1beta1.AppVersion, ports []corev1.ContainerPort) networkingv1.NetworkPolicyIngressRule {
	return networkingv1.NetworkPolicyIngressRule{Ports: gatePorts(ports), From: []networkingv1.NetworkPolicyPeer{{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{gateLabel: av.Name}}}}}
}

// gatePolicyName is the name of the NetworkPolicy of the gate pod. A version name is a DNS label,
// so it has no dot. Thus the name is never the name of the NetworkPolicy of a version, also for a
// version with a name that ends in "-gate".
func gatePolicyName(av *corev1beta1.AppVersion) string { return appVersionName(av) + ".gate" }

// gatePolicy is the NetworkPolicy of the gate pod. The pod gets no ingress. It gets egress only to
// the pods of the version on their ports, to the cluster DNS, and to the test port of the proxy. With the claim check, the pods
// and the ports are those of the check.
func (r *AppVersionReconciler) gatePolicy(av *corev1beta1.AppVersion, ports []corev1.ContainerPort) *networkingv1.NetworkPolicy {
	to := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: appVersionLabels(av)}}
	if r.Claim.enabled() {
		ports, to = claimListenPorts(ports), r.Claim.podPeer(av)
	}
	m := appVersionMeta(av)
	m.Name, m.Labels = gatePolicyName(av), map[string]string{gateLabel: av.Name}
	egress := []networkingv1.NetworkPolicyEgressRule{{Ports: gatePorts(ports), To: []networkingv1.NetworkPolicyPeer{to}}, dnsEgress()}
	if r.Egress.guardsApps() {
		// The start guard tests this port. It accepts and closes each connection.
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{r.Egress.proxyPeer()},
			Ports: gatePorts([]corev1.ContainerPort{{ContainerPort: egressTestPort}})})
	}
	return &networkingv1.NetworkPolicy{ObjectMeta: m, Spec: networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{gateLabel: av.Name}},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		Egress:      egress,
	}}
}

// dnsEgress permits egress to the cluster DNS.
func dnsEgress() networkingv1.NetworkPolicyEgressRule {
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	dns := new(intstr.FromInt32(gateDNSPort))
	return networkingv1.NetworkPolicyEgressRule{
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: dns}, {Protocol: &tcp, Port: dns}},
		To: []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{corev1.LabelMetadataName: gateDNSNamespace}}}}}
}

// applyGatePolicy makes the NetworkPolicy of the gate pod, or makes it equal to want. It gives
// back errNotOwned if a policy with the name is not from av.
func (r *AppVersionReconciler) applyGatePolicy(ctx context.Context, av *corev1beta1.AppVersion,
	want *networkingv1.NetworkPolicy) error {
	err := r.Create(ctx, want.DeepCopy())
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	have := &networkingv1.NetworkPolicy{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(want), have); err != nil {
		return err
	}
	if !metav1.IsControlledBy(have, av) {
		return errNotOwned
	}
	if equality.Semantic.DeepEqual(have.Spec, want.Spec) {
		return nil
	}
	have.Spec = want.Spec
	return r.Update(ctx, have)
}
