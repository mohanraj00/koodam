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
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/mohanraj00/koodam/api/v1alpha1"
	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

// The CRD validation of spec.gate and status.evidence of an AppVersion. These tests do not run a
// controller. They only send objects to the API server. The objects hold no key value.
var _ = Describe("AppVersion gate CRD", func() {
	ctx := context.Background()
	ns := metav1.NamespaceDefault
	const (
		gateImage = "registry.example.com/shop-gate@sha256:" +
			"1111111111111111111111111111111111111111111111111111111111111111"
		gateRoot = "/project"
		gateFile = "gates/release.json"
		digest   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
		gateID   = "gate-20261119-030000-0a1b2c3d"
		// healthPath is the path of the readiness probe of the fixture.
		healthPath = "/healthz"
	)

	newVersion := func(name string, gate *corev1beta1.AppVersionGate) *corev1beta1.AppVersion {
		return &corev1beta1.AppVersion{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: corev1beta1.AppVersionSpec{
				AppRef: corev1beta1.AppReference{Name: appName},
				Gate:   gate,
				Template: corev1beta1.AppVersionTemplate{PodTemplate: corev1beta1.PodTemplate{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{
						Name:  corev1beta1.AppContainerName,
						Image: "registry.example.com/app@" + digest,
						Ports: []corev1.ContainerPort{{Name: jobIngHTTPPortName, ContainerPort: 8080}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
							HTTPGet: &corev1.HTTPGetAction{Path: healthPath, Port: intstr.FromString(jobIngHTTPPortName)},
						}},
					}}},
				}},
			},
		}
	}
	newGate := func() *corev1beta1.AppVersionGate {
		return &corev1beta1.AppVersionGate{Nookku: corev1beta1.NookkuGate{
			Image: gateImage, Root: gateRoot, GateFile: gateFile,
		}}
	}
	create := func(obj *corev1beta1.AppVersion) error {
		err := k8sClient.Create(ctx, obj)
		if err == nil {
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed()) })
		}
		return err
	}
	expectInvalid := func(err error, message string) {
		GinkgoHelper()
		Expect(err).To(HaveOccurred())
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "the error is not Invalid: %v", err)
		Expect(err.Error()).To(ContainSubstring(message))
	}
	newRecordAt := func(checked metav1.Time) *corev1beta1.EvidenceRecord {
		return &corev1beta1.EvidenceRecord{
			Source:        corev1beta1.EvidenceSourceNookkuGate,
			Subject:       "koodam.dev/appversion/v1:default/v:uid:" + digest,
			Verdict:       corev1beta1.EvidenceFail,
			ID:            gateID,
			Digest:        digest,
			Integrity:     corev1beta1.EvidenceSeal,
			NookkuVersion: "0.5.9",
			CheckedAt:     checked,
		}
	}
	newRecord := func() *corev1beta1.EvidenceRecord { return newRecordAt(metav1.Now().Rfc3339Copy()) }

	It("accepts a gate and defaults the deadline", func() {
		v := newVersion("gate-valid", newGate())
		Expect(create(v)).To(Succeed())
		Expect(v.Spec.Gate.Nookku.DeadlineSeconds).To(HaveValue(Equal(int32(1800))))
	})

	It("accepts a version with no gate", func() {
		v := newVersion("gate-none", nil)
		Expect(create(v)).To(Succeed())
		Expect(v.Spec.Gate).To(BeNil())
	})

	It("refuses a gate with a path that is not safe", func() {
		for name, change := range map[string]func(*corev1beta1.NookkuGate){
			"a relative root":       func(g *corev1beta1.NookkuGate) { g.Root = "project" },
			"a root with ..":        func(g *corev1beta1.NookkuGate) { g.Root = "/project/../etc" },
			"a root with a space":   func(g *corev1beta1.NookkuGate) { g.Root = "/my project" },
			"an absolute gate file": func(g *corev1beta1.NookkuGate) { g.GateFile = "/gates/release.json" },
			"a gate file with ..":   func(g *corev1beta1.NookkuGate) { g.GateFile = "gates/../../x.json" },
			"a gate file flag":      func(g *corev1beta1.NookkuGate) { g.GateFile = "--root=/x" },
			"no image":              func(g *corev1beta1.NookkuGate) { g.Image = "" },
			"a deadline of 0":       func(g *corev1beta1.NookkuGate) { g.DeadlineSeconds = new(int32(0)) },
		} {
			gate := newGate()
			change(&gate.Nookku)
			err := create(newVersion("gate-bad", gate))
			Expect(err).To(HaveOccurred(), name)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%s: the error is not Invalid: %v", name, err)
		}
	})

	It("refuses a change, a removal and a late add of the gate", func() {
		v := newVersion("gate-fixed", newGate())
		Expect(create(v)).To(Succeed())
		v.Spec.Gate.Nookku.GateFile = gateTestOtherFile
		expectInvalid(k8sClient.Update(ctx, v), "spec.gate is immutable.")

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(v), v)).To(Succeed())
		v.Spec.Gate = nil
		expectInvalid(k8sClient.Update(ctx, v), "spec.gate is immutable.")

		plain := newVersion("gate-late", nil)
		Expect(create(plain)).To(Succeed())
		plain.Spec.Gate = newGate()
		expectInvalid(k8sClient.Update(ctx, plain), "spec.gate is immutable.")
	})

	// newRelease is a gate in the release form.
	newRelease := func(files ...string) *corev1beta1.AppVersionGate {
		return &corev1beta1.AppVersionGate{ContentDigest: digest,
			Nookku: corev1beta1.NookkuGate{Image: gateImage, Root: gateRoot, ReleaseGates: files}}
	}

	It("accepts the release form and a content digest with each form", func() {
		v := newVersion("gate-release", newRelease(gateTestOrders, gateTestRefunds))
		Expect(create(v)).To(Succeed())
		Expect(v.Spec.Gate.Nookku.ReleaseGates).To(Equal([]string{gateTestOrders, gateTestRefunds}))
		Expect(v.Spec.Gate.ContentDigest).To(Equal(digest))
		single := newGate()
		single.ContentDigest = digest
		Expect(create(newVersion("gate-content", single))).To(Succeed())

		// v1alpha1 has the same fields, so a client of that version does not remove them.
		old := &corev1alpha1.AppVersion{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(v), old)).To(Succeed())
		Expect(old.Spec.Gate.Nookku.ReleaseGates).To(Equal(v.Spec.Gate.Nookku.ReleaseGates))
		Expect(old.Spec.Gate.ContentDigest).To(Equal(digest))
	})

	It("accepts the maximum release form, and the API server accepts its gate Job", func() {
		files := make([]string, 200, 201)
		for i := range files {
			files[i] = fmt.Sprintf("%0512d", i)
		}
		v := newVersion("gate-max", newRelease(files...))
		Expect(create(v)).To(Succeed())
		job := gateJob(v, "kd-gate-max.default.svc:8080", gateSubject(v, digest))
		Expect(k8sClient.Create(ctx, job)).To(Succeed())
		DeferCleanup(func() {
			Expect(k8sClient.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))).To(Succeed())
		})
		Expect(isGatePod(&job.Spec.Template.Spec, v, "kd-gate-max.default.svc:8080")).To(BeTrue())
		expectInvalid(create(newVersion("gate-over", newRelease(append(files, "x")...))), "Too many")
	})

	It("refuses a release form that is not valid", func() {
		const one = "Set one of gateFile and releaseGates."
		both, none := newRelease(gateFile), newRelease()
		both.Nookku.GateFile = gateFile
		expectInvalid(create(newVersion("gate-bad", both)), one)
		expectInvalid(create(newVersion("gate-bad", none)), one)
		for message, file := range map[string]string{
			"must not have a .. part": "gates/../../x.json", "should match": "/gates/x.json", "Too long": strings.Repeat("a", 513)} {
			expectInvalid(create(newVersion("gate-bad", newRelease(gateFile, file))), message)
		}
		expectInvalid(create(newVersion("gate-bad", newRelease("--root=/x"))), "should match")
		expectInvalid(create(newVersion("gate-bad", newRelease(gateFile, gateFile))), "Duplicate value")
		for _, content := range []string{"sha256:abc", strings.ToUpper(digest), digest + "0", strings.Repeat("a", 64)} {
			gate := newRelease(gateFile)
			gate.ContentDigest = content
			Expect(apierrors.IsInvalid(create(newVersion("gate-bad", gate)))).To(BeTrue(), content)
		}
	})

	// sameList is the metadata of an update that does not change the gate.
	sameList := map[string]string{"update": "same-list"}
	// The two API versions have their own schema, so each one must have the rules.
	for _, version := range []string{corev1alpha1.GroupVersion.Version, corev1beta1.GroupVersion.Version} {
		get := func(v *corev1beta1.AppVersion) *unstructured.Unstructured {
			GinkgoHelper()
			got := &unstructured.Unstructured{}
			got.SetGroupVersionKind(corev1beta1.GroupVersion.WithKind("AppVersion"))
			got.SetAPIVersion(corev1beta1.GroupVersion.Group + "/" + version)
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(v), got)).To(Succeed())
			return got
		}

		It("keeps the release form and the content digest immutable in "+version, func() {
			const fixed, order = "spec.gate is immutable.", "The order of releaseGates is a part of it."
			v := newVersion("gate-fixed-"+version, newRelease(gateTestOrders, gateTestRefunds))
			Expect(create(v)).To(Succeed())
			for _, c := range []struct {
				name, message, content, file string
				files                        []any
			}{
				{"a different order", order, digest, "", []any{gateTestRefunds, gateTestOrders}},
				{"a removed gate file", fixed, digest, "", []any{gateTestOrders}},
				{"an added gate file", fixed, digest, "", []any{gateTestOrders, gateTestRefunds, gateTestOtherFile}},
				{"a different gate file", fixed, digest, "", []any{gateTestOrders, gateTestOtherFile}},
				{"no releaseGates", fixed, digest, "", nil},
				{"the single form", fixed, digest, gateFile, nil},
				{"a removed content digest", fixed, "", "", []any{gateTestOrders, gateTestRefunds}},
				{"a different content digest", fixed, strings.Replace(digest, "2", "3", 1), "",
					[]any{gateTestOrders, gateTestRefunds}},
			} {
				By(c.name)
				nookku := map[string]any{"image": gateImage, "root": gateRoot, "deadlineSeconds": int64(1800)}
				if c.files != nil {
					nookku["releaseGates"] = c.files
				}
				if c.file != "" {
					nookku["gateFile"] = c.file
				}
				gate := map[string]any{"nookku": nookku}
				if c.content != "" {
					gate["contentDigest"] = c.content
				}
				got := get(v)
				Expect(unstructured.SetNestedMap(got.Object, gate, "spec", "gate")).To(Succeed())
				expectInvalid(k8sClient.Update(ctx, got), c.message)
			}

			By("a label and an annotation with the same list")
			got := get(v)
			got.SetLabels(sameList)
			got.SetAnnotations(sameList)
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
		})

		// A transition rule runs only on an update, so the create of the maximum list does not test its cost.
		It("compares the maximum list on an update in "+version, func() {
			files := make([]string, 200)
			for i := range files {
				files[i] = fmt.Sprintf("%0512d", i)
			}
			v := newVersion("gate-max-"+version, newRelease(files...))
			Expect(create(v)).To(Succeed())
			got := get(v)
			got.SetLabels(sameList)
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			slices.Reverse(files)
			Expect(unstructured.SetNestedStringSlice(got.Object, files, "spec", "gate", "nookku", "releaseGates")).To(Succeed())
			expectInvalid(k8sClient.Update(ctx, got), "The order of releaseGates is a part of it.")
		})
	}

	It("writes status.evidence one time", func() {
		v := newVersion("gate-record", newGate())
		Expect(create(v)).To(Succeed())
		v.Status.Evidence = newRecord()
		Expect(k8sClient.Status().Update(ctx, v)).To(Succeed())

		// A status update that keeps the record passes.
		v.Status.KeyAlias = "alias"
		Expect(k8sClient.Status().Update(ctx, v)).To(Succeed())

		v.Status.Evidence.Verdict = corev1beta1.EvidencePass
		expectInvalid(k8sClient.Status().Update(ctx, v), "status.evidence is written one time.")

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(v), v)).To(Succeed())
		v.Status.Evidence = nil
		expectInvalid(k8sClient.Status().Update(ctx, v), "status.evidence is written one time.")

		// A patch that removes the full status does not remove the record.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(v), v)).To(Succeed())
		noStatus := client.RawPatch(types.MergePatchType, []byte(`{"status":null}`))
		expectInvalid(k8sClient.Status().Patch(ctx, v, noStatus), "status.evidence is written one time.")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(v), v)).To(Succeed())
		Expect(v.Status.Evidence).To(Equal(newRecordAt(v.Status.Evidence.CheckedAt)))
	})

	It("refuses a record with a field that is not valid", func() {
		for name, change := range map[string]func(*corev1beta1.EvidenceRecord){
			"a source":    func(r *corev1beta1.EvidenceRecord) { r.Source = "user" },
			"a verdict":   func(r *corev1beta1.EvidenceRecord) { r.Verdict = "maybe" },
			"a digest":    func(r *corev1beta1.EvidenceRecord) { r.Digest = "sha256:abc" },
			"a subject":   func(r *corev1beta1.EvidenceRecord) { r.Subject = strings.Repeat("s", 513) },
			"an id":       func(r *corev1beta1.EvidenceRecord) { r.ID = "" },
			"integrity":   func(r *corev1beta1.EvidenceRecord) { r.Integrity = "none" },
			"a kind":      func(r *corev1beta1.EvidenceRecord) { r.RecordKind = "result" },
			"the version": func(r *corev1beta1.EvidenceRecord) { r.NookkuVersion = strings.Repeat("9", 65) },
		} {
			v := newVersion("gate-bad-record", newGate())
			Expect(create(v)).To(Succeed())
			v.Status.Evidence = newRecord()
			change(v.Status.Evidence)
			err := k8sClient.Status().Update(ctx, v)
			Expect(err).To(HaveOccurred(), name)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%s: the error is not Invalid: %v", name, err)
			Expect(k8sClient.Delete(ctx, v)).To(Succeed())
		}
	})
})
