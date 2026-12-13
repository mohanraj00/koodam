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
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/startguard"
)

const (
	guardImage       = "example.com/koodam:v1"
	sideImage        = "example.com/side:v1"
	releaseNamespace = "guard-system"
	egressComponent  = "egress"
)

// guardedEgress has the proxy, the NetworkPolicy of the App pods and the start guard.
func guardedEgress() EgressProxy {
	e := testEgress
	e.Namespace, e.PodLabels = releaseNamespace, map[string]string{"part": egressComponent}
	e.Guard = StartGuard{Image: guardImage, Namespaces: []string{egressSpace}}
	return e
}

// firstIsGuard checks that the guard is the first init container of the pod, and that it is there
// one time.
func firstIsGuard(t *testing.T, pod *corev1.PodSpec) {
	t.Helper()
	n := 0
	for _, c := range pod.InitContainers {
		if c.Name == startGuardContainer {
			n++
		}
	}
	if n != 1 || pod.InitContainers[0].Name != startGuardContainer {
		t.Fatalf("the guard is not the first init container one time: %+v", pod.InitContainers)
	}
	c := pod.InitContainers[0]
	want := []string{"/start-guard", "--permitted=10.96.0.53:3128", "--forbidden=10.96.0.53:8081"}
	if len(c.Command) != 3 || c.Command[0] != want[0] || c.Command[1] != want[1] || c.Command[2] != want[2] {
		t.Errorf("got the command %q, want %q", c.Command, want)
	}
	if c.Image != guardImage || c.RestartPolicy != nil || len(c.Env) != 0 || len(c.EnvFrom) != 0 ||
		len(c.VolumeMounts) != 0 || c.SecurityContext == nil || !*c.SecurityContext.RunAsNonRoot {
		t.Errorf("the guard container is wrong: %+v", c)
	}
}

// userSidecar is a native sidecar of the user. It starts before the main container.
func userSidecar() []corev1.Container {
	always := corev1.ContainerRestartPolicyAlways
	return []corev1.Container{{Name: "user-sidecar", Image: sideImage, RestartPolicy: &always}}
}

func TestStartGuardIsBeforeEachOtherContainer(t *testing.T) {
	e := guardedEgress()
	pod := &corev1.PodSpec{InitContainers: append([]corev1.Container{{Name: "first"}}, userSidecar()...)}
	e.addStartGuard(pod, e.guardsNamespace(egressSpace), e.Port)
	firstIsGuard(t, pod)
	if len(pod.InitContainers) != 3 {
		t.Errorf("the guard replaced a container: %+v", pod.InitContainers)
	}
}

func TestStartGuardOfTheWorkspace(t *testing.T) {
	ws := &corev1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "w", Namespace: egressSpace},
		Spec: corev1beta1.WorkspaceSpec{PodTemplate: &corev1beta1.PodTemplate{Spec: corev1.PodSpec{
			InitContainers: userSidecar()}}}}
	r := &WorkspaceReconciler{Image: testWorkspaceImage, APIReader: fake.NewClientBuilder().Build(), Egress: guardedEgress()}
	sts, err := r.mergedStatefulSet(t.Context(), ws, testProfile)
	if err != nil {
		t.Fatal(err)
	}
	firstIsGuard(t, &sts.Spec.Template.Spec)
}

// The guard needs a policy that forbids the health port. With no such policy, it never ends.
func TestStartGuardNeedsThePolicy(t *testing.T) {
	noProxy, noImage, noLabels := guardedEgress(), guardedEgress(), guardedEgress()
	noProxy.IP, noImage.Guard.Image, noLabels.PodLabels = "", "", nil
	for name, tc := range map[string]struct {
		e         EgressProxy
		namespace string
		app, pod  bool
	}{
		"guarded":                 {guardedEgress(), egressSpace, true, true},
		"namespace with no chart": {guardedEgress(), "no-policy", true, false},
		"no proxy":                {noProxy, egressSpace, false, false},
		"guard off":               {noImage, egressSpace, false, false},
		"no App policy":           {noLabels, egressSpace, false, true},
	} {
		if got := tc.e.guardsApps(); got != tc.app {
			t.Errorf("%s: guardsApps is %t", name, got)
		}
		if got := tc.e.guardsNamespace(tc.namespace); got != tc.pod {
			t.Errorf("%s: guardsNamespace is %t", name, got)
		}
	}
	pod := &corev1.PodSpec{}
	guardedEgress().addStartGuard(pod, false, 3128)
	if len(pod.InitContainers) != 0 {
		t.Errorf("the pod with no policy has the guard")
	}
}

func TestStartGuardCondition(t *testing.T) {
	now := time.Now()
	labels := map[string]string{WorkspaceLabel: "w"}
	running := func(d time.Duration) corev1.ContainerState {
		return corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(now.Add(-d))}}
	}
	ended := func(code int32) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: "text of a pod"}}
	}
	for name, tc := range map[string]struct {
		state, last corev1.ContainerState
		want        string
	}{
		"ended":                  {state: ended(0)},
		"ended after a restart":  {state: ended(0), last: ended(startguard.ExitOpen)},
		"short run":              {state: running(5 * time.Second)},
		"long run":               {state: running(time.Minute), want: reasonProxyNotReachable},
		"open":                   {state: ended(startguard.ExitOpen), want: reasonPolicyNotActive},
		"open and waits":         {last: ended(startguard.ExitOpen), want: reasonPolicyNotActive},
		"open and runs again":    {state: running(time.Second), last: ended(startguard.ExitOpen), want: reasonPolicyNotActive},
		"a different error code": {state: ended(1)},
	} {
		t.Run(name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: egressSpace, Labels: labels},
				Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
					{Name: startGuardContainer, State: tc.state, LastTerminationState: tc.last}}}}
			rd := fake.NewClientBuilder().WithObjects(pod).WithStatusSubresource(pod).Build()
			conds := []metav1.Condition{{Type: condStartGuard, Status: metav1.ConditionFalse, Reason: "Old"}}
			if found, err := setStartGuard(t.Context(), rd, egressSpace, labels, &conds, 4, now); err != nil || !found {
				t.Fatal(found, err)
			}
			c := meta.FindStatusCondition(conds, condStartGuard)
			if tc.want == "" {
				if c != nil {
					t.Fatalf("got the condition %+v, want none", c)
				}
				return
			}
			if c == nil || c.Reason != tc.want || c.Status != metav1.ConditionFalse || c.ObservedGeneration != 4 {
				t.Fatalf("got the condition %+v, want the reason %s", c, tc.want)
			}
			if c.Message == "" || c.Message == "text of a pod" {
				t.Errorf("the message must be a fixed text: %q", c.Message)
			}
		})
	}
}

// guardPod is a pod whose guard ended with ExitOpen.
func guardPod(labels map[string]string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: egressSpace, Labels: labels},
		Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: startGuardContainer,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: startguard.ExitOpen}}}}}}
}

func TestStartGuardStateOfTheAgent(t *testing.T) {
	a := &corev1beta1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: egressSpace}}
	pod := guardPod(map[string]string{batchv1.JobNameLabel: runName(a), agentLabel: a.Name})
	rec := events.NewFakeRecorder(5)
	r := &AgentReconciler{APIReader: fake.NewClientBuilder().WithObjects(pod).WithStatusSubresource(pod).Build(), Recorder: rec}
	gone := &AgentReconciler{APIReader: fake.NewClientBuilder().Build()}
	job := &batchv1.Job{}
	guardedEgress().addStartGuard(&job.Spec.Template.Spec, true, 3128)
	const failed, succeeded = corev1beta1.AgentFailed, corev1beta1.AgentSucceeded
	check := func(step string, r *AgentReconciler, job *batchv1.Job, phase corev1beta1.AgentPhase, done bool,
		wait time.Duration, changed, shown bool) {
		t.Helper()
		gotWait, gotChanged, err := r.startGuardState(t.Context(), a, job, phase, done)
		c := meta.FindStatusCondition(a.Status.Conditions, condStartGuard)
		if err != nil || gotWait != wait || gotChanged != changed || (c != nil) != shown {
			t.Errorf("%s: got the wait %s, changed %t, the condition %+v and %v", step, gotWait, gotChanged, c, err)
		}
	}
	check("a Job with no guard", r, &batchv1.Job{}, "", false, 0, false, false)
	check("the pod does not start", r, job, "", false, startGuardWait, true, true)
	check("the pod is the same", r, job, "", false, startGuardWait, false, true)
	if n := len(rec.Events); n != 1 {
		t.Fatalf("got %d events for one state, want 1", n)
	}
	if e := <-rec.Events; !strings.HasPrefix(e, "Warning "+reasonPolicyNotActive+" A pod does not start: ") {
		t.Errorf("got the event %q", e)
	}
	check("the deadline deleted the pod", gone, job, failed, true, 0, false, true)
	ready := job.DeepCopy()
	ready.Status.Ready = new(int32(1))
	check("the pod runs", r, ready, "", false, 0, true, false)
	check("the guard failed the run", r, job, failed, true, startGuardWait, true, true)
	check("the run succeeded", r, job, succeeded, true, 0, true, false)

	// A read of the pods that fails must not hold back the end of the run, because the end blocks the key.
	noPods := &AgentReconciler{APIReader: interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("no pods")
		}})}
	check("the pods are not readable at the end", noPods, job, failed, true, 0, false, false)
	if _, _, err := noPods.startGuardState(t.Context(), a, job, "", false); err == nil {
		t.Error("the error of the read is lost while the run is not at its end")
	}

	// The guard waited, then it ended, and the container of the user failed.
	a.Status.Conditions = []metav1.Condition{{Type: condStartGuard, Status: metav1.ConditionFalse, Reason: reasonProxyNotReachable}}
	pod.Status.InitContainerStatuses[0].State.Terminated.ExitCode = 0
	passed := &AgentReconciler{APIReader: fake.NewClientBuilder().WithObjects(pod).WithStatusSubresource(pod).Build()}
	check("the container failed after the guard", passed, job, failed, true, startGuardWait, true, false)
}

// The name of the guard is reserved, so the API server does not refuse the pod for a double name.
func TestStartGuardNameIsReserved(t *testing.T) {
	for _, spec := range []corev1.PodSpec{
		{InitContainers: []corev1.Container{{Name: startGuardContainer, Image: sideImage}}},
		{Containers: []corev1.Container{{Name: startGuardContainer, Image: sideImage}}},
		{InitContainers: userSidecar()},
	} {
		ws := &corev1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "w", Namespace: egressSpace},
			Spec: corev1beta1.WorkspaceSpec{PodTemplate: &corev1beta1.PodTemplate{Spec: spec}}}
		r := &WorkspaceReconciler{Image: testWorkspaceImage, APIReader: fake.NewClientBuilder().Build(), Egress: guardedEgress()}
		_, err := r.mergedStatefulSet(t.Context(), ws, testProfile)
		user := len(spec.InitContainers) == 1 && spec.InitContainers[0].Name != startGuardContainer
		if isInvalidTemplate(err) == user || (err == nil) != user {
			t.Errorf("%+v: got the error %v", spec, err)
		}
	}
}

func TestStartGuardStateOfTheVersion(t *testing.T) {
	av := &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: "v", Namespace: egressSpace}}
	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: appVersionName(av), Namespace: egressSpace},
		Spec: appsv1.DeploymentSpec{Replicas: new(int32(1))}}
	pod := guardPod(appVersionLabels(av))
	for _, ready := range []int32{0, 1} {
		deploy.Status = appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: ready}
		c := fake.NewClientBuilder().WithObjects(deploy, pod).WithStatusSubresource(deploy, pod).Build()
		rec := events.NewFakeRecorder(2)
		r := &AppVersionReconciler{Client: c, APIReader: c, Egress: guardedEgress(), Recorder: rec}
		wait, err := r.startGuardState(t.Context(), av)
		got := meta.FindStatusCondition(av.Status.Conditions, condStartGuard)
		if err != nil || (wait == startGuardWait) != (ready == 0) || (got != nil) != (ready == 0) ||
			len(rec.Events) != 1-int(ready) {
			t.Errorf("ready %d: got the wait %s, the condition %+v and %v", ready, wait, got, err)
		}
	}
}
