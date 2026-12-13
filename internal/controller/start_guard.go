/*
Copyright 2026.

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
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/startguard"
)

const (
	// startGuardContainer is the first init container of a pod with a policy of Koodam.
	startGuardContainer = "koodam-start-guard"
	// egressForbiddenPort is a test port of the proxy pods and of the proxy Service. The proxy accepts
	// and closes each connection, and the policy of each pod with a guard forbids the port.
	// It must match charts/koodam/templates/egress-proxy.yaml.
	egressForbiddenPort = 8081
	// egressTestPort is the port of the proxy that accepts and closes each connection, for the gate pods. The
	// policy of a gate pod permits it. The gate pod has no path to the other ports of the proxy,
	// and the two ports of the test must be on the same pod: if the proxy is not available, then
	// no port answers, and the guard waits.
	egressTestPort = 8083

	// condStartGuard is False while the guard keeps a pod from its start. In each other case, the
	// resource does not have the condition.
	condStartGuard          = "StartGuard"
	reasonPolicyNotActive   = "PolicyNotActive"
	reasonProxyNotReachable = "EgressProxyNotReachable"
	// actionStartGuard is the action of the event of the two reasons.
	actionStartGuard = "WaitForNetworkPolicy"

	// reasonPodNotReady is the reason of the condition Ready of a Workspace whose pod is not ready.
	reasonPodNotReady = "PodNotReady"

	// startGuardSlow is the time after which a guard that runs is a problem to show. The
	// controller does not watch the pods, so it reads them again after startGuardWait.
	startGuardSlow = 15 * time.Second
	startGuardWait = 20 * time.Second
)

// StartGuard is the init container that lets the containers of the user start only after the
// NetworkPolicy of the pod is active. An empty Image is off.
type StartGuard struct {
	// Image has /start-guard. It is the image of the controller.
	Image string
	// Namespaces are the namespaces in which the chart makes the NetworkPolicy of the Agent and
	// Workspace pods.
	Namespaces []string
}

// hasPolicy tells if each AppVersion gets a NetworkPolicy from policy.
func (e EgressProxy) hasPolicy() bool { return e.IP != "" && e.Namespace != "" && len(e.PodLabels) > 0 }

// guardsApps tells if the App pods get the start guard.
func (e EgressProxy) guardsApps() bool { return e.Guard.Image != "" && e.hasPolicy() }

// guardsNamespace tells if the Agent and Workspace pods of a namespace get the start guard.
func (e EgressProxy) guardsNamespace(namespace string) bool {
	return e.Guard.Image != "" && e.IP != "" && slices.Contains(e.Guard.Namespaces, namespace)
}

// addStartGuard puts the guard before each other init container, also before a sidecar of the
// user. The caller calls it after the merge of the pod template. permitted is a port of the proxy
// that the policy of the pod permits.
func (e EgressProxy) addStartGuard(pod *corev1.PodSpec, on bool, permitted int) {
	if !on {
		return
	}
	addr := func(port int) string { return net.JoinHostPort(e.IP, strconv.Itoa(port)) }
	pod.InitContainers = append([]corev1.Container{{
		Name: startGuardContainer, Image: e.Guard.Image,
		Command: []string{"/start-guard", "--permitted=" + addr(permitted), "--forbidden=" + addr(egressForbiddenPort)},
		Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi")}},
		SecurityContext: helperSecurityContext(),
	}}, pod.InitContainers...)
}

// cutGateGuard gives back the spec of a gate pod with no start guard. ok is false if the spec does
// not have exactly the guard that the controller puts there: the same image and argv, with no env,
// no mount and no change into a sidecar, which does not hold back the next container.
func (e EgressProxy) cutGateGuard(pod corev1.PodSpec) (rest corev1.PodSpec, ok bool) {
	want := corev1.PodSpec{}
	e.addStartGuard(&want, e.guardsApps(), egressTestPort)
	if len(want.InitContainers) == 0 {
		return pod, true
	}
	if len(pod.InitContainers) == 0 {
		return pod, false
	}
	got, guard := pod.InitContainers[0], want.InitContainers[0]
	pod.InitContainers = pod.InitContainers[1:]
	return pod, got.Name == guard.Name && got.Image == guard.Image && slices.Equal(got.Command, guard.Command) &&
		len(got.Args) == 0 && len(got.Env) == 0 && len(got.EnvFrom) == 0 && len(got.VolumeMounts) == 0 &&
		got.RestartPolicy == nil && len(got.RestartPolicyRules) == 0
}

// The text about the guard of a gate pod, at the end of the message of the condition Evidence.
const (
	gateGuardOpen  = " The pod did not start: "
	gateGuardWaits = " The pod cannot connect to the egress proxy. It starts after the proxy answers and each NetworkPolicy permits the connection."
)

// gateGuardNote gives back the text about the guard in the newest state of the gate pods, or "".
func (r *AppVersionReconciler) gateGuardNote(ctx context.Context, av *corev1beta1.AppVersion, job *batchv1.Job) (string, error) {
	if !r.Egress.guardsApps() {
		return "", nil
	}
	var conds []metav1.Condition
	_, err := setStartGuard(ctx, r.APIReader, av.Namespace, map[string]string{batchv1.JobNameLabel: job.Name}, &conds, 0, r.now())
	if err != nil || len(conds) == 0 {
		return "", err
	}
	note := gateGuardWaits
	if conds[0].Reason == reasonPolicyNotActive {
		note = gateGuardOpen + startguard.ErrOpen.Error() + "."
	}
	if last := meta.FindStatusCondition(av.Status.Conditions, corev1beta1.AppVersionEvidence); last == nil ||
		!strings.HasSuffix(last.Message, note) {
		startGuardEvent(r.Recorder, av, nil, conds)
	}
	return note, nil
}

// startGuardEvent writes a Warning event on the workload if the reason of the condition StartGuard
// in conds is new. rec can be nil.
func startGuardEvent(rec events.EventRecorder, obj runtime.Object, old, conds []metav1.Condition) {
	c, last := meta.FindStatusCondition(conds, condStartGuard), meta.FindStatusCondition(old, condStartGuard)
	if rec == nil || c == nil || (last != nil && last.Reason == c.Reason) {
		return
	}
	rec.Eventf(obj, nil, corev1.EventTypeWarning, c.Reason, actionStartGuard, "%s", eventNote(c.Message))
}

// setStartGuard reads the pods with the labels and writes the condition StartGuard, or removes it.
// The message has no text of a pod. found is false if no pod is there.
func setStartGuard(ctx context.Context, rd client.Reader, namespace string, labels map[string]string,
	conds *[]metav1.Condition, generation int64, now time.Time) (found bool, err error) {
	pods := &corev1.PodList{}
	if err := rd.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels(labels)); err != nil {
		return false, err
	}
	reason := ""
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp != nil {
			continue
		}
		found = true
		// The open policy is the more important reason, because it does not go away by itself.
		if got := startGuardReason(&pods.Items[i], now); got != "" && reason != reasonPolicyNotActive {
			reason = got
		}
	}
	c := metav1.Condition{Type: condStartGuard, Status: metav1.ConditionFalse, Reason: reason, ObservedGeneration: generation}
	switch reason {
	case "":
		meta.RemoveStatusCondition(conds, condStartGuard)
		return found, nil
	case reasonPolicyNotActive:
		c.Message = "A pod does not start: " + startguard.ErrOpen.Error() + "."
	case reasonProxyNotReachable:
		c.Message = "A pod cannot connect to the egress proxy. It starts after the proxy answers and each NetworkPolicy permits the connection."
	}
	meta.SetStatusCondition(conds, c)
	return found, nil
}

// startGuardReason gives back the reason why the guard keeps the pod from its start, or "".
func startGuardReason(pod *corev1.Pod, now time.Time) string {
	open := func(s corev1.ContainerState) bool {
		return s.Terminated != nil && s.Terminated.ExitCode == startguard.ExitOpen
	}
	for _, s := range pod.Status.InitContainerStatuses {
		switch {
		case s.Name != startGuardContainer || (s.State.Terminated != nil && s.State.Terminated.ExitCode == 0):
		case open(s.State) || open(s.LastTerminationState):
			return reasonPolicyNotActive
		case s.State.Running != nil && now.Sub(s.State.Running.StartedAt.Time) >= startGuardSlow:
			return reasonProxyNotReachable
		}
	}
	return ""
}

// startGuardState writes the condition StartGuard of a run whose pod is not ready or failed. It
// gives back the time after which the controller must read the pod again, and if the condition
// changed.
func (r *AgentReconciler) startGuardState(ctx context.Context, a *corev1beta1.Agent, job *batchv1.Job,
	phase corev1beta1.AgentPhase, done bool) (time.Duration, bool, error) {
	guarded := slices.ContainsFunc(job.Spec.Template.Spec.InitContainers,
		func(c corev1.Container) bool { return c.Name == startGuardContainer })
	if !guarded {
		return 0, false, nil
	}
	old := slices.Clone(a.Status.Conditions)
	ready := job.Status.Ready != nil && *job.Status.Ready > 0
	switch {
	case done && phase == corev1beta1.AgentSucceeded, !done && ready:
		meta.RemoveStatusCondition(&a.Status.Conditions, condStartGuard)
		return 0, !conditionsEqual(old, a.Status.Conditions), nil
	}
	found, err := setStartGuard(ctx, r.APIReader, a.Namespace, map[string]string{batchv1.JobNameLabel: runName(a), agentLabel: a.Name},
		&a.Status.Conditions, a.Generation, r.now())
	if done && (err != nil || !found) {
		// The deadline of the Job deletes the pod, and then the old condition is the only record. An error
		// of this read must not hold back the end of the run, because the end blocks the key.
		a.Status.Conditions = old
		return 0, false, nil
	}
	startGuardEvent(r.Recorder, a, old, a.Status.Conditions)
	return startGuardWait, !conditionsEqual(old, a.Status.Conditions), err
}

// startGuardState writes the condition StartGuard of a version whose pods are not all ready. It
// gives back the time after which the controller must read the pods again.
func (r *AppVersionReconciler) startGuardState(ctx context.Context, av *corev1beta1.AppVersion) (time.Duration, error) {
	deploy := &appsv1.Deployment{}
	err := r.Get(ctx, client.ObjectKey{Namespace: av.Namespace, Name: appVersionName(av)}, deploy)
	if client.IgnoreNotFound(err) != nil {
		return 0, err
	}
	if err != nil || !r.Egress.guardsApps() || podsReady(deploy) {
		meta.RemoveStatusCondition(&av.Status.Conditions, condStartGuard)
		if r.Egress.guardsApps() && gateOpen(av) {
			// The condition Evidence shows the guard of the gate pod.
			return startGuardWait, nil
		}
		return 0, nil
	}
	old := slices.Clone(av.Status.Conditions)
	_, err = setStartGuard(ctx, r.APIReader, av.Namespace, appVersionLabels(av), &av.Status.Conditions, av.Generation, r.now())
	startGuardEvent(r.Recorder, av, old, av.Status.Conditions)
	return startGuardWait, err
}

// startGuardState writes the condition StartGuard of a Workspace whose pod is not ready. reason is
// the reason of the condition Ready. It gives back the time after which the controller must read
// the pod again.
func (r *WorkspaceReconciler) startGuardState(ctx context.Context, ws *corev1beta1.Workspace, reason string) (
	time.Duration, error) {
	if reason != reasonPodNotReady || !r.Egress.guardsNamespace(ws.Namespace) {
		meta.RemoveStatusCondition(&ws.Status.Conditions, condStartGuard)
		return 0, nil
	}
	old := slices.Clone(ws.Status.Conditions)
	_, err := setStartGuard(ctx, r.APIReader, ws.Namespace, map[string]string{WorkspaceLabel: ws.Name}, &ws.Status.Conditions,
		ws.Generation, r.now())
	startGuardEvent(r.Recorder, ws, old, ws.Status.Conditions)
	return startGuardWait, err
}
