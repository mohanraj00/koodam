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
	"fmt"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/evidence"
)

// The evidence gate of an AppVersion. envtest has no kubelet and no Job controller, so each test
// writes the status of the Deployment, the Job and the gate pod. The versions have no model, so
// they have no key.
var _ = Describe("AppVersion evidence gate", func() {
	const (
		ns        = "default"
		digest    = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		appImage  = "registry.example.com/app@" + digest
		resultSHA = "3333333333333333333333333333333333333333333333333333333333333333"
		gateID    = "gate-20261119-030000-0a1b2c3d"
		releaseID = "release-20261208-030000-0a1b2c3d"
		// healthPath is the path of the readiness probe of the fixture.
		healthPath = "/healthz"
	)
	var (
		ctx  = context.Background()
		rec  *AppVersionReconciler
		now  = time.Date(2026, 11, 19, 3, 0, 0, 0, time.UTC)
		name string
		n    int
	)
	nn := func(s string) types.NamespacedName { return types.NamespacedName{Namespace: ns, Name: s} }
	run := func() {
		GinkgoHelper()
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: nn(name)})
		Expect(err).NotTo(HaveOccurred())
	}
	version := func() *corev1beta1.AppVersion {
		av := &corev1beta1.AppVersion{}
		Expect(k8sClient.Get(ctx, nn(name), av)).To(Succeed())
		return av
	}
	expectEvidence := func(status metav1.ConditionStatus, reason string) *corev1beta1.AppVersion {
		GinkgoHelper()
		av := version()
		c := meta.FindStatusCondition(av.Status.Conditions, corev1beta1.AppVersionEvidence)
		Expect(c).NotTo(BeNil())
		Expect([]string{string(c.Status), c.Reason}).To(Equal([]string{string(status), reason}), c.Message)
		return av
	}
	newVersion := func(image string, gated bool, changes ...func(*corev1beta1.AppVersionGate)) {
		app := &corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: name + "-app", Namespace: ns}}
		Expect(k8sClient.Create(ctx, app)).To(Succeed())
		av := &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: corev1beta1.AppVersionSpec{AppRef: corev1beta1.AppReference{Name: app.Name},
				Template: corev1beta1.AppVersionTemplate{PodTemplate: corev1beta1.PodTemplate{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: corev1beta1.AppContainerName, Image: image,
						Ports: []corev1.ContainerPort{{Name: jobIngHTTPPortName, ContainerPort: 8080}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
							HTTPGet: &corev1.HTTPGetAction{Path: healthPath, Port: intstr.FromString(jobIngHTTPPortName)}}}}}}}}}}
		if gated {
			av.Spec.Gate = &corev1beta1.AppVersionGate{Nookku: corev1beta1.NookkuGate{
				Image: gateTestImage, Root: gateTestRoot, GateFile: gateTestFile, DeadlineSeconds: new(int32(600))}}
			for _, change := range changes {
				change(av.Spec.Gate)
			}
		}
		Expect(k8sClient.Create(ctx, av)).To(Succeed())
		DeferCleanup(func() {
			if av := version(); controllerutil.RemoveFinalizer(av, appFinalizer) {
				Expect(k8sClient.Update(ctx, av)).To(Succeed())
			}
			Expect(k8sClient.Delete(ctx, av)).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, app))).To(Succeed())
		})
	}
	// podsReady writes the Deployment status of a version with each pod Ready.
	podsReady := func() {
		GinkgoHelper()
		d := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, nn("kd-"+name), d)).To(Succeed())
		d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1}
		Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
		run()
	}
	// ready gives back the gate Job that the controller makes after each pod is Ready.
	getJob := func() *batchv1.Job {
		GinkgoHelper()
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, nn("kd-"+name+"-gate"), job)).To(Succeed())
		return job
	}
	ready := func() *batchv1.Job {
		GinkgoHelper()
		podsReady()
		return getJob()
	}
	// end writes the end of the Job to its status: Complete, or Failed.
	end := func(job *batchv1.Job, complete bool) {
		GinkgoHelper()
		t := metav1.NewTime(now)
		cond := func(kind batchv1.JobConditionType) batchv1.JobCondition {
			return batchv1.JobCondition{Type: kind, Status: corev1.ConditionTrue, LastTransitionTime: t}
		}
		job.Status = batchv1.JobStatus{StartTime: &t, Conditions: []batchv1.JobCondition{
			cond(batchv1.JobFailureTarget), cond(batchv1.JobFailed)}}
		if complete {
			job.Status = batchv1.JobStatus{StartTime: &t, CompletionTime: &t, Succeeded: 1,
				Conditions: []batchv1.JobCondition{cond(batchv1.JobSuccessCriteriaMet), cond(batchv1.JobComplete)}}
		}
		Expect(k8sClient.Status().Update(ctx, job)).To(Succeed())
	}
	// pod makes a pod of the Job that succeeded, with the report as its termination message.
	pod := func(job *batchv1.Job, report string, change func(*corev1.PodSpec)) {
		GinkgoHelper()
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{GenerateName: job.Name + "-", Namespace: ns,
			Labels:          map[string]string{batchv1.JobNameLabel: job.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}},
			Spec: *job.Spec.Template.Spec.DeepCopy()}
		if change != nil {
			change(&p.Spec)
		}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, p))).To(Succeed()) })
		p.Status = corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
			Name: gateVerifyContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 0, Message: report}}}}}
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
	}
	report := func(exit int, verdict, subject string) string {
		return fmt.Sprintf(`{"v":1,"exit":%d,"gate":%q,"subject":%q,"verdict":%q,"sha256":%q,"format":1,"nookku":"0.5.9"}`,
			exit, gateID, subject, verdict, resultSHA)
	}
	subject := func() string {
		return evidence.AppVersionSubject(ns, name, version().UID, digest)
	}
	const content = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	contentSubject := func() string {
		return "koodam.dev/appversion/v2:" + ns + "/" + name + ":" + string(version().UID) + ":" + digest + ":" + content
	}
	withContent := func(g *corev1beta1.AppVersionGate) { g.ContentDigest = content }
	withRelease := func(g *corev1beta1.AppVersionGate) {
		g.Nookku.GateFile, g.Nookku.ReleaseGates = "", []string{gateTestOrders, gateTestRefunds}
	}
	releaseReport := func(exit int, verdict, subject string) string {
		return strings.Replace(strings.Replace(report(exit, verdict, subject), `{"v":1`, `{"v":2`, 1),
			`"gate":"`+gateID+`"`, `"record":"`+releaseID+`"`, 1)
	}
	// weight is the weight in effect of the version in an App endpoint with the weight 100.
	weight := func() int32 {
		GinkgoHelper()
		app := &corev1beta1.App{}
		Expect(k8sClient.Get(ctx, nn(name+"-app"), app)).To(Succeed())
		ep := &corev1beta1.AppEndpoint{Port: jobIngHTTPPortName,
			Versions: []corev1beta1.AppEndpointVersion{{Name: name, Weight: new(int32(100))}}}
		status := &corev1beta1.AppEndpointStatus{}
		_, _, _, err := (&AppReconciler{APIReader: k8sClient}).backends(ctx, app, ep, []corev1beta1.AppVersion{*version()}, status)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Weights).To(HaveLen(1))
		return *status.Weights[0].Weight
	}
	// stored writes the record and the condition Passed or Failed to the status, as an earlier
	// controller left them.
	stored := func(subject, verdict, kind string) {
		GinkgoHelper()
		status, reason := "True", corev1beta1.EvidencePassed
		if verdict == "fail" {
			status, reason = "False", corev1beta1.EvidenceFailed
		}
		if kind != "" {
			kind = `"recordKind":"` + kind + `",`
		}
		patch := fmt.Sprintf(`{"status":{"evidence":{"source":"nookku-gate",%s"subject":%q,"verdict":%q,"id":%q,"digest":%q,`+
			`"integrity":"seal","nookkuVersion":"0.5.9","checkedAt":"2026-11-19T03:00:00Z"},"conditions":[{"type":"Evidence",`+
			`"status":%q,"reason":%q,"message":"stored","lastTransitionTime":"2026-11-19T03:00:00Z"}]}}`,
			kind, subject, verdict, gateID, digest, status, reason)
		Expect(k8sClient.Status().Patch(ctx, version(), client.RawPatch(types.MergePatchType, []byte(patch)))).To(Succeed())
	}

	BeforeEach(func() {
		n++
		name = fmt.Sprintf("gated-%d", n)
		rec = &AppVersionReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), APIReader: k8sClient,
			Now: func() time.Time { return now }}
	})

	It("gives a version with no gate no condition Evidence and no Job", func() {
		newVersion(appImage, false)
		run()
		podsReady()
		Expect(meta.FindStatusCondition(version().Status.Conditions, corev1beta1.AppVersionEvidence)).To(BeNil())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, nn("kd-"+name+"-gate"), &batchv1.Job{}))).To(BeTrue())
	})

	It("refuses a gated version with an image that has no digest", func() {
		newVersion("registry.example.com/app:v1", true)
		run()
		expectEvidence(metav1.ConditionFalse, corev1beta1.EvidenceImageNotPinned)
	})

	It("waits for the pods, then makes the gate Job with the subject of the version", func() {
		newVersion(appImage, true)
		run()
		expectEvidence(metav1.ConditionUnknown, corev1beta1.EvidenceWaiting)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, nn("kd-"+name+"-gate"), &batchv1.Job{}))).To(BeTrue())

		job := ready()
		av := expectEvidence(metav1.ConditionUnknown, corev1beta1.EvidenceRunning)
		Expect(metav1.IsControlledBy(job, av)).To(BeTrue())
		Expect(isGatePod(&job.Spec.Template.Spec, av, "kd-"+name+".default.svc:8080")).To(BeTrue())
		argv := job.Spec.Template.Spec.InitContainers[0].Command
		Expect(argv[len(argv)-1]).To(Equal(subject()))
	})

	It("deletes the gate Job in the revoke of a version, and does not say that the Job runs", func() {
		newVersion(appImage, true)
		run()
		ready()
		expectEvidence(metav1.ConditionUnknown, corev1beta1.EvidenceRunning)

		app := &corev1beta1.App{}
		Expect(k8sClient.Get(ctx, nn(name+"-app"), app)).To(Succeed())
		Expect(k8sClient.Delete(ctx, app)).To(Succeed())
		run()
		av := expectEvidence(metav1.ConditionUnknown, corev1beta1.EvidenceWaiting)
		Expect(meta.IsStatusConditionTrue(av.Status.Conditions, corev1beta1.AppVersionRevoked)).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, nn("kd-"+name+"-gate"), &batchv1.Job{}))).To(BeTrue())
	})

	It("accepts a pass, writes the record one time, and keeps it against a later Job", func() {
		newVersion(appImage, true)
		run()
		job := ready()
		pod(job, report(0, "pass", subject()), nil)
		end(job, true)
		run()
		av := expectEvidence(metav1.ConditionTrue, corev1beta1.EvidencePassed)
		Expect(av.Status.Evidence).To(Equal(&corev1beta1.EvidenceRecord{
			Source: corev1beta1.EvidenceSourceNookkuGate, Subject: subject(), Verdict: corev1beta1.EvidencePass,
			RecordKind: corev1beta1.EvidenceGateResult, ID: gateID, Digest: "sha256:" + resultSHA, Integrity: corev1beta1.EvidenceSeal, NookkuVersion: "0.5.9",
			CheckedAt: metav1.NewTime(now.Local())}))

		// The first Job goes. A new Job with the same name and a fail report does not change the record.
		Expect(k8sClient.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))).To(Succeed())
		run()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, nn(job.Name), &batchv1.Job{}))).To(BeTrue())
		later := gateJob(av, "kd-"+name+".default.svc:8080", subject())
		Expect(k8sClient.Create(ctx, later)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, later))).To(Succeed()) })
		pod(later, report(1, "fail", subject()), nil)
		end(later, true)
		run()
		Expect(expectEvidence(metav1.ConditionTrue, corev1beta1.EvidencePassed).Status.Evidence).To(Equal(av.Status.Evidence))
	})

	It("opens the NetworkPolicy of the version to the gate pod only until the gate ends", func() {
		// With the pods of the egress proxy, the version has a default-deny NetworkPolicy.
		rec.Egress = testEgress
		rec.Egress.Namespace, rec.Egress.PodLabels = "egress-system", map[string]string{"gate-test/role": "egress"}
		newVersion(appImage, true)
		run()
		ports := []corev1.ContainerPort{{Name: jobIngHTTPPortName, ContainerPort: 8080}}
		policy := func(s string) *networkingv1.NetworkPolicy {
			np := &networkingv1.NetworkPolicy{}
			Expect(k8sClient.Get(ctx, nn(s), np)).To(Succeed())
			return np
		}
		Expect(policy("kd-" + name).Spec.Ingress).To(Equal([]networkingv1.NetworkPolicyIngressRule{gateIngress(version(), ports)}))
		// The policy of the gate pod does not exist before the Job.
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, nn(gatePolicyName(version())), &networkingv1.NetworkPolicy{}))).To(BeTrue())

		job := ready()
		av := version()
		gate := policy(gatePolicyName(av))
		Expect(metav1.IsControlledBy(gate, av)).To(BeTrue())
		Expect(gate.Spec).To(Equal(rec.gatePolicy(av, ports).Spec))
		// A policy that a user deleted comes back while the Job runs.
		Expect(k8sClient.Delete(ctx, gate)).To(Succeed())
		run()
		expectEvidence(metav1.ConditionUnknown, corev1beta1.EvidenceRunning)
		Expect(policy(gatePolicyName(av)).Spec).To(Equal(rec.gatePolicy(av, ports).Spec))
		pod(job, report(0, "pass", subject()), nil)
		end(job, true)
		run()
		expectEvidence(metav1.ConditionTrue, corev1beta1.EvidencePassed)
		run()
		Expect(policy("kd-" + name).Spec.Ingress).To(BeEmpty())
	})

	It("starts the gate after its policy is active, and shows why a gate pod waits", func() {
		rec.Egress = guardedEgress()
		newVersion(appImage, true)
		run()
		job := ready()
		Expect(job.Spec.Template.Spec.InitContainers[0].Name).To(Equal(startGuardContainer))
		message := func(status metav1.ConditionStatus, reason string) string {
			GinkgoHelper()
			av := expectEvidence(status, reason)
			return meta.FindStatusCondition(av.Status.Conditions, corev1beta1.AppVersionEvidence).Message
		}
		Expect(message(metav1.ConditionUnknown, corev1beta1.EvidenceRunning)).To(Equal("The gate Job runs."))

		// The proxy does not answer, so the guard runs for a long time. Then the deadline ends the Job.
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-waits", Namespace: ns,
			Labels: map[string]string{batchv1.JobNameLabel: job.Name}}, Spec: job.Spec.Template.Spec}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, p))).To(Succeed()) })
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: startGuardContainer, State: corev1.ContainerState{
			Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(now.Add(-time.Minute))}}}}
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
		res, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: nn(name)})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically("<=", startGuardWait))
		Expect(message(metav1.ConditionUnknown, corev1beta1.EvidenceRunning)).To(HaveSuffix(gateGuardWaits))
		Expect(k8sClient.Delete(ctx, p, client.GracePeriodSeconds(0))).To(Succeed())
		end(job, false)
		run()
		Expect(message(metav1.ConditionFalse, corev1beta1.EvidenceJobFailed)).To(HaveSuffix(gateGuardWaits))
	})

	It("writes no event about an earlier gate pod after the gate passed", func() {
		rec.Egress = guardedEgress()
		events := events.NewFakeRecorder(20)
		rec.Recorder = events
		newVersion(appImage, true)
		run()
		job := ready()
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-open", Namespace: ns,
			Labels: map[string]string{batchv1.JobNameLabel: job.Name}}, Spec: job.Spec.Template.Spec}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, p))).To(Succeed()) })
		p.Status.Phase = corev1.PodFailed
		p.Status.InitContainerStatuses = guardPod(nil).Status.InitContainerStatuses
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
		pod(job, report(0, "pass", subject()), nil)
		end(job, true)
		run()
		expectEvidence(metav1.ConditionTrue, corev1beta1.EvidencePassed)
		run()
		close(events.Events)
		for e := range events.Events {
			Expect(e).NotTo(ContainSubstring(reasonPolicyNotActive))
		}
	})

	It("accepts the report only of a pod with the start guard", func() {
		rec.Egress = guardedEgress()
		newVersion(appImage, true)
		run()
		job := ready()
		pod(job, report(0, "pass", subject()), func(p *corev1.PodSpec) { p.InitContainers = p.InitContainers[1:] })
		end(job, true)
		run()
		expectEvidence(metav1.ConditionFalse, corev1beta1.EvidenceNotVerified)
	})

	It("accepts the report of a pod with the start guard, and starts a Job with no guard again", func() {
		newVersion(appImage, true)
		run()
		old := ready()
		rec.Egress = guardedEgress()
		run()
		expectEvidence(metav1.ConditionUnknown, corev1beta1.EvidenceWaiting)
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, old, client.GracePeriodSeconds(0)))).To(Succeed())
		job := ready()
		Expect(job.UID).NotTo(Equal(old.UID))
		pod(job, report(0, "pass", subject()), nil)
		end(job, true)
		run()
		expectEvidence(metav1.ConditionTrue, corev1beta1.EvidencePassed)
	})

	It("waits if a NetworkPolicy with the name of the gate policy is not from the version", func() {
		newVersion(appImage, true)
		other := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "kd-" + name + ".gate", Namespace: ns}}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, other)).To(Succeed()) })
		run()
		podsReady()
		expectEvidence(metav1.ConditionUnknown, corev1beta1.EvidenceWaiting)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, nn("kd-"+name+"-gate"), &batchv1.Job{}))).To(BeTrue())
	})

	DescribeTable("gives each end state of the gate from the status of the Job and the pod",
		func(reason string, complete bool, message func() string, change func(*corev1.PodSpec)) {
			newVersion(appImage, true)
			run()
			job := ready()
			if message != nil {
				pod(job, message(), change)
			}
			end(job, complete)
			run()
			av := expectEvidence(metav1.ConditionFalse, reason)
			Expect(av.Status.Evidence != nil).To(Equal(reason == corev1beta1.EvidenceFailed))
			// A False state is terminal: a later pass of the same Job does not change it.
			pod(job, report(0, "pass", subject()), nil)
			run()
			expectEvidence(metav1.ConditionFalse, reason)
		},
		Entry("a fail", corev1beta1.EvidenceFailed, true, func() string { return report(1, "fail", subject()) }, nil),
		Entry("exit code 2", corev1beta1.EvidenceNotVerified, true, func() string { return report(2, "", "") }, nil),
		Entry("a report that is not JSON", corev1beta1.EvidenceNotVerified, true, func() string { return "Traceback" }, nil),
		Entry("a verdict that does not agree with the exit code", corev1beta1.EvidenceNotVerified, true,
			func() string { return report(1, "pass", subject()) }, nil),
		Entry("a Job with no pod that succeeded", corev1beta1.EvidenceNotVerified, true, nil, nil),
		Entry("a pod with a different verify image", corev1beta1.EvidenceNotVerified, true,
			func() string { return report(0, "pass", subject()) },
			func(p *corev1.PodSpec) { p.Containers[0].Image = gateTestOtherImage }),
		Entry("2 pods with a report", corev1beta1.EvidenceNotVerified, true,
			func() string { pod(getJob(), report(0, "pass", subject()), nil); return report(0, "pass", subject()) }, nil),
		Entry("a subject of a different object", corev1beta1.EvidenceSubjectMismatch, true,
			func() string { return report(0, "pass", evidence.AppVersionSubject(ns, "other", "uid", digest)) }, nil),
		Entry("a Job that failed", corev1beta1.EvidenceJobFailed, false, nil, nil),
	)

	DescribeTable("gives each end state of the release form with a content digest",
		func(status metav1.ConditionStatus, reason string, want int32, complete bool, message func() string) {
			newVersion(appImage, true, withRelease, withContent)
			run()
			job := ready()
			spec, files := job.Spec.Template.Spec, []string{gateTestOrders, gateTestRefunds}
			project := gateWorkDir + "/project"
			Expect(spec.InitContainers[0].Command).To(Equal(append(append([]string{gatePython, "-c", evidence.ReleaseRunScript,
				gateTestRoot, project, name}, files...), contentSubject())))
			Expect(spec.Containers[0].Command).To(Equal(append([]string{gatePython, "-c", evidence.ReleaseVerifyScript,
				project, gateReportPath, gateTestRoot, name}, files...)))
			Expect(weight()).To(BeZero())
			if message != nil {
				pod(job, message(), nil)
			}
			end(job, complete)
			run()
			av := expectEvidence(status, reason)
			Expect(weight()).To(Equal(want))
			c := meta.FindStatusCondition(av.Status.Conditions, corev1beta1.AppVersionEvidence)
			Expect(strings.Contains(c.Message, "deadlineSeconds")).To(Equal(reason == corev1beta1.EvidenceJobFailed), c.Message)
			if reason != corev1beta1.EvidencePassed && reason != corev1beta1.EvidenceFailed {
				Expect(av.Status.Evidence).To(BeNil())
				return
			}
			Expect(av.Status.Evidence.RecordKind).To(Equal(corev1beta1.EvidenceReleaseRecord))
			Expect(av.Status.Evidence.ID).To(Equal(releaseID))
			Expect(av.Status.Evidence.Subject).To(Equal(contentSubject()))
		},
		Entry("a pass", metav1.ConditionTrue, corev1beta1.EvidencePassed, int32(100), true,
			func() string { return releaseReport(0, "pass", contentSubject()) }),
		Entry("a fail", metav1.ConditionFalse, corev1beta1.EvidenceFailed, int32(0), true,
			func() string { return releaseReport(1, "fail", contentSubject()) }),
		Entry("an inconclusive release", metav1.ConditionFalse, corev1beta1.EvidenceInconclusive, int32(0), true,
			func() string { return releaseReport(3, "inconclusive", contentSubject()) }),
		Entry("a release record that cannot be used", metav1.ConditionFalse, corev1beta1.EvidenceNotVerified, int32(0), true,
			func() string { return releaseReport(2, "", "") }),
		Entry("the report of one gate result", metav1.ConditionFalse, corev1beta1.EvidenceNotVerified, int32(0), true,
			func() string { return report(0, "pass", contentSubject()) }),
		Entry("a subject with no content digest", metav1.ConditionFalse, corev1beta1.EvidenceSubjectMismatch, int32(0), true,
			func() string { return releaseReport(0, "pass", subject()) }),
		Entry("a subject with a different content digest", metav1.ConditionFalse, corev1beta1.EvidenceSubjectMismatch, int32(0), true,
			func() string {
				return releaseReport(0, "pass", strings.Replace(contentSubject(), content, digest, 1))
			}),
		Entry("a Job that failed", metav1.ConditionFalse, corev1beta1.EvidenceJobFailed, int32(0), false, nil),
	)

	It("refuses a release report in the single form", func() {
		newVersion(appImage, true)
		run()
		job := ready()
		pod(job, releaseReport(0, "pass", subject()), nil)
		end(job, true)
		run()
		expectEvidence(metav1.ConditionFalse, corev1beta1.EvidenceNotVerified)
	})

	// A controller before v0.7.4 ignores the new fields. It can write a pass for less than the spec
	// declares while the new CRD is in the cluster.
	DescribeTable("accepts a stored record for a spec with a new field only if the record applies",
		func(subjectOf func() string, kind string, want int32, changes ...func(*corev1beta1.AppVersionGate)) {
			newVersion(appImage, true, changes...)
			run()
			stored(subjectOf(), "pass", kind)
			// The App controller gives the weight before this controller writes a condition.
			Expect(weight()).To(Equal(want))
			before := version().Status.Evidence
			run()
			Expect(weight()).To(Equal(want))
			status, reason := metav1.ConditionTrue, corev1beta1.EvidencePassed
			if want == 0 {
				status, reason = metav1.ConditionFalse, corev1beta1.EvidenceSubjectMismatch
			}
			Expect(expectEvidence(status, reason).Status.Evidence).To(Equal(before))
		},
		Entry("a content digest, and a record of v0.7.3 with no content digest", subject, "", int32(0), withContent),
		Entry("a content digest, and a record with the content digest", contentSubject, "gate-result", int32(100), withContent),
		Entry("a content digest, and a release record", contentSubject, "release-record", int32(0), withContent),
		Entry("the release form, and a record of v0.7.3", subject, "", int32(0), withRelease),
		Entry("the release form, and a record of one gate result", subject, "gate-result", int32(0), withRelease),
		Entry("the release form, and a release record", subject, "release-record", int32(100), withRelease),
	)

	// The stored objects of the releases before v0.7.4. v0.4.0 is the first release with the gate, and
	// v0.6.0 is the oldest release with a supported upgrade. Both have v1alpha1 only, and v0.7.3 has the
	// two versions. The fields of the gate and of the record are the same in each of these releases.
	DescribeTable("keeps the condition and the weight of a record from before v0.7.4",
		func(apiVersion, image, verdict string, changed bool) {
			app := &corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: name + "-app", Namespace: ns}}
			Expect(k8sClient.Create(ctx, app)).To(Succeed())
			old := &unstructured.Unstructured{}
			Expect(old.UnmarshalJSON(fmt.Appendf(nil, `{"apiVersion":"core.koodam.dev/%s","kind":"AppVersion",
				"metadata":{"name":%q,"namespace":%q},"spec":{"appRef":{"name":%q},"lifecycle":"Active",
				"gate":{"nookku":{"image":%q,"root":"/project","gateFile":"gates/release.json","deadlineSeconds":1800}},
				"template":{"podTemplate":{"spec":{"containers":[{"name":"app","image":%q,"ports":[{"name":"http","containerPort":8080}],
				"readinessProbe":{"httpGet":{"path":"/healthz","port":"http"}}}]}}}}}`,
				apiVersion, name, ns, app.Name, gateTestImage, image))).To(Succeed())
			Expect(k8sClient.Create(ctx, old)).To(Succeed())
			DeferCleanup(func() {
				if av := version(); controllerutil.RemoveFinalizer(av, appFinalizer) {
					Expect(k8sClient.Update(ctx, av)).To(Succeed())
				}
				Expect(k8sClient.Delete(ctx, version())).To(Succeed())
				Expect(k8sClient.Delete(ctx, app)).To(Succeed())
			})
			run()
			stored(subject(), verdict, "")
			before := version().Status.Evidence
			if changed {
				// Only an admission policy keeps the template immutable, and a cluster can have no such policy.
				av := version()
				av.Spec.Template.PodTemplate.Spec.Containers[0].Image = "registry.example.com/app@" + content
				Expect(k8sClient.Update(ctx, av)).To(Succeed())
			}
			want, status, reason := int32(100), metav1.ConditionTrue, corev1beta1.EvidencePassed
			if verdict == "fail" {
				want, status, reason = 0, metav1.ConditionFalse, corev1beta1.EvidenceFailed
			}
			Expect(weight()).To(Equal(want))
			run()
			av := expectEvidence(status, reason)
			Expect(weight()).To(Equal(want))
			Expect(av.Status.Evidence).To(Equal(before))
			Expect(av.Status.Evidence.RecordKind).To(BeEmpty())
			c := meta.FindStatusCondition(av.Status.Conditions, corev1beta1.AppVersionEvidence)
			Expect(c.LastTransitionTime.UTC()).To(Equal(now))
		},
		Entry("v0.4.0, v0.6.0 and v0.7.3, v1alpha1", "v1alpha1", appImage, "pass", false),
		Entry("v0.4.0, v0.6.0 and v0.7.3, v1alpha1, a fail", "v1alpha1", appImage, "fail", false),
		Entry("v0.4.0, v0.6.0 and v0.7.3, v1alpha1, a tag and a digest", "v1alpha1", "registry.example.com/app:v1@"+digest, "pass", false),
		Entry("v0.4.0, v0.6.0 and v0.7.3, v1alpha1, a changed template", "v1alpha1", appImage, "pass", true),
		Entry("v0.7.3, v1beta1", "v1beta1", appImage, "pass", false),
		Entry("v0.7.3, v1beta1, a fail", "v1beta1", appImage, "fail", false),
		Entry("v0.7.3, v1beta1, a tag and a digest", "v1beta1", "registry.example.com/app:v1@"+digest, "pass", false),
		Entry("v0.7.3, v1beta1, a changed template", "v1beta1", appImage, "pass", true),
	)
})

func TestAppVersionInconclusiveGate(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	digest := "sha256:" + strings.Repeat("1", 64)
	port := corev1.ContainerPort{Name: jobIngHTTPPortName, ContainerPort: 8080}
	app := &corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: "gate-app", Namespace: "gate-ns", UID: "app-uid"}}
	av := &corev1beta1.AppVersion{
		ObjectMeta: metav1.ObjectMeta{Name: "v2", Namespace: app.Namespace, UID: "version-uid"},
		Spec: corev1beta1.AppVersionSpec{
			AppRef: corev1beta1.AppReference{Name: app.Name},
			Gate: &corev1beta1.AppVersionGate{Nookku: corev1beta1.NookkuGate{
				Image: gateTestImage, Root: gateTestRoot, GateFile: gateTestFile,
			}},
		},
		Status: corev1beta1.AppVersionStatus{BoundAppUID: app.UID},
	}
	deploy := &appsv1.Deployment{ObjectMeta: appVersionMeta(av),
		Spec: appsv1.DeploymentSpec{Replicas: new(int32(1)), Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: corev1beta1.AppContainerName,
				Image: "registry.example.com/app@" + digest, Ports: []corev1.ContainerPort{port}}}},
		}},
		Status: appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1},
	}
	svc := &corev1.Service{ObjectMeta: appVersionMeta(av),
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: port.Name, Port: port.ContainerPort}}}}
	subject := evidence.AppVersionSubject(av.Namespace, av.Name, av.UID, digest)
	job := gateJob(av, (&AppVersionReconciler{}).gateTarget(av, deploy), subject)
	job.UID = "job-uid"
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	report := fmt.Sprintf(`{"v":1,"exit":3,"gate":"gate-20261119-030000-0a1b2c3d","subject":%q,"verdict":"inconclusive","sha256":%q,"format":1,"nookku":"1.0.0"}`,
		subject, strings.Repeat("3", 64))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-pod", Namespace: av.Namespace,
		Labels:          map[string]string{batchv1.JobNameLabel: job.Name},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))}},
		Spec: job.Spec.Template.Spec,
		Status: corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{{
			Name: gateVerifyContainer, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode: 0, Message: report}}}}},
	}
	c := fake.NewClientBuilder().WithObjects(deploy, svc, job, pod).Build()
	rec := &AppVersionReconciler{Client: c, APIReader: c}
	g.Expect(rec.applyGate(ctx, av, deploy)).To(Succeed())
	condition := meta.FindStatusCondition(av.Status.Conditions, corev1beta1.AppVersionEvidence)
	g.Expect(condition).NotTo(BeNil())
	g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(condition.Reason).To(Equal(corev1beta1.EvidenceInconclusive))
	g.Expect(condition.Message).To(And(
		ContainSubstring("A cause outside the app made the gate run inconclusive."),
		ContainSubstring("Create a new AppVersion to run the gate again when the cause is gone."),
	))
	g.Expect(av.Status.Evidence).To(BeNil())

	ep := &corev1beta1.AppEndpoint{Port: port.Name,
		Versions: []corev1beta1.AppEndpointVersion{{Name: av.Name, Weight: new(int32(100))}}}
	status := &corev1beta1.AppEndpointStatus{}
	appRec := &AppReconciler{APIReader: c}
	refs, pins, _, err := appRec.backends(ctx, app, ep, []corev1beta1.AppVersion{*av}, status)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(refs).To(BeEmpty())
	g.Expect(pins).To(BeEmpty())
	g.Expect(status.Weights).To(Equal([]corev1beta1.AppEndpointVersion{{Name: av.Name, Weight: new(int32(0))}}))

	before := *condition
	g.Expect(c.Delete(ctx, job)).To(Succeed())
	g.Expect(rec.applyGate(ctx, av, deploy)).To(Succeed())
	g.Expect(meta.FindStatusCondition(av.Status.Conditions, corev1beta1.AppVersionEvidence)).To(Equal(&before))
	g.Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(job), &batchv1.Job{}))).To(BeTrue())
}
