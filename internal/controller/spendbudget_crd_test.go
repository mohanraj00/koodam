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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

// The CRD validation of the SpendBudget. These tests do not run a controller. They only send
// objects to the API server. Each test uses a new namespace, because the name is fixed.
var _ = Describe("SpendBudget CRD", func() {
	ctx := context.Background()

	newBudget := func(change func(*corev1beta1.SpendBudget)) *corev1beta1.SpendBudget {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "budget-crd-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, ns))).To(Succeed()) })
		b := &corev1beta1.SpendBudget{
			ObjectMeta: metav1.ObjectMeta{Name: corev1beta1.SpendBudgetName, Namespace: ns.Name},
			Spec: corev1beta1.SpendBudgetSpec{PeriodLimits: corev1beta1.PeriodLimits{
				Spend: resource.MustParse("10"),
			}},
		}
		if change != nil {
			change(b)
		}
		return b
	}
	create := func(b *corev1beta1.SpendBudget) error {
		err := k8sClient.Create(ctx, b)
		if err == nil {
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, b))).To(Succeed()) })
		}
		return err
	}

	It("accepts the name default and defaults the period to a day", func() {
		b := newBudget(nil)
		Expect(create(b)).To(Succeed())
		Expect(b.Spec.Period).To(Equal(corev1beta1.SpendPeriodDay))
	})

	It("accepts a month period", func() {
		Expect(create(newBudget(func(b *corev1beta1.SpendBudget) { b.Spec.Period = corev1beta1.SpendPeriodMonth }))).
			To(Succeed())
	})

	DescribeTable("refuses an object that is not valid", func(change func(*corev1beta1.SpendBudget), message string) {
		err := create(newBudget(change))
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "the error is not Invalid: %v", err)
		Expect(err.Error()).To(ContainSubstring(message))
	},
		Entry("a name that is not default", func(b *corev1beta1.SpendBudget) { b.Name = "team" },
			"the name of a SpendBudget must be default"),
		Entry("a period that is not Day or Month", func(b *corev1beta1.SpendBudget) { b.Spec.Period = "Hour" }, "spec.period"),
		Entry("a spend limit of 0", func(b *corev1beta1.SpendBudget) { b.Spec.Spend = resource.MustParse("0") },
			"spend must be more than zero"),
		Entry("a spend limit below 0", func(b *corev1beta1.SpendBudget) { b.Spec.Spend = resource.MustParse("-1") },
			"spend must be more than zero"),
		Entry("an egress bytes limit of 0", func(b *corev1beta1.SpendBudget) {
			q := resource.MustParse("0")
			b.Spec.EgressBytes = &q
		}, "egressBytes must be more than zero"),
		Entry("an egress bytes limit below 0", func(b *corev1beta1.SpendBudget) {
			q := resource.MustParse("-1Gi")
			b.Spec.EgressBytes = &q
		}, "egressBytes must be more than zero"),
		Entry("an egress reservation of 0", func(b *corev1beta1.SpendBudget) {
			l, q := resource.MustParse("10Gi"), resource.MustParse("0")
			b.Spec.EgressBytes, b.Spec.EgressBytesPerRun = &l, &q
		}, "egressBytesPerRun must be more than zero"),
		Entry("an egress reservation with no egress bytes limit", func(b *corev1beta1.SpendBudget) {
			q := resource.MustParse("1Gi")
			b.Spec.EgressBytesPerRun = &q
		}, "egressBytesPerRun needs egressBytes"),
		Entry("an egress reservation that is more than the egress bytes limit", func(b *corev1beta1.SpendBudget) {
			l, q := resource.MustParse("10Gi"), resource.MustParse("11Gi")
			b.Spec.EgressBytes, b.Spec.EgressBytesPerRun = &l, &q
		}, "it must not be more than egressBytes"),
		Entry("an action at the cap that is not Refuse or Close", func(b *corev1beta1.SpendBudget) {
			b.Spec.EgressAtCap = "Stop"
		}, "spec.egressAtCap"),
	)

	It("accepts an egress reservation and the close at the cap, and keeps the reservations in the status", func() {
		b := newBudget(func(b *corev1beta1.SpendBudget) {
			l, q := resource.MustParse("10Gi"), resource.MustParse("10Gi")
			b.Spec.EgressBytes, b.Spec.EgressBytesPerRun, b.Spec.EgressAtCap = &l, &q, corev1beta1.EgressAtCapClose
		})
		Expect(create(b)).To(Succeed())
		b.Status.Spend, b.Status.Reserved, b.Status.EgressReserved = "0", "6", 4096
		b.Status.Reservations = []corev1beta1.SpendReservation{{RunID: "uid-egress", Agent: "agent-egress", Budget: "6",
			EgressBytes: 4096}}
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		got := &corev1beta1.SpendBudget{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(b), got)).To(Succeed())
		Expect(got.Spec.EgressBytesPerRun.Value()).To(Equal(int64(10) << 30))
		Expect(got.Spec.EgressAtCap).To(Equal(corev1beta1.EgressAtCapClose))
		Expect(got.Status.EgressReserved).To(Equal(int64(4096)))
		Expect(got.Status.Reservations[0].EgressBytes).To(Equal(int64(4096)))
	})

	It("accepts an egress bytes limit and keeps the egress bytes in the status", func() {
		b := newBudget(func(b *corev1beta1.SpendBudget) {
			q := resource.MustParse("10Gi")
			b.Spec.EgressBytes = &q
		})
		Expect(create(b)).To(Succeed())
		b.Status.Spend, b.Status.Reserved, b.Status.EgressBytes = "0", "0", 1024
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		got := &corev1beta1.SpendBudget{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(b), got)).To(Succeed())
		Expect(got.Spec.EgressBytes.Value()).To(Equal(int64(10) << 30))
		Expect(got.Status.EgressBytes).To(Equal(int64(1024)))
	})

	It("keeps the ledger in the status subresource", func() {
		b := newBudget(nil)
		Expect(create(b)).To(Succeed())
		b.Status.Spend, b.Status.Reserved, b.Status.WaitingRuns = "1.5", "6", 2
		b.Status.Reservations = []corev1beta1.SpendReservation{{RunID: "uid-1", Agent: "agent-1", Budget: "6"}}
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		got := &corev1beta1.SpendBudget{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(b), got)).To(Succeed())
		Expect(got.Status.Spend).To(Equal("1.5"))
		Expect(got.Status.Reservations).To(Equal(b.Status.Reservations))

		got.Spec.Spend = resource.MustParse("20")
		got.Status.Spend = "0"
		Expect(k8sClient.Update(ctx, got)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(b), got)).To(Succeed())
		Expect(got.Status.Spend).To(Equal("1.5"), "a spec update must not change the status")
	})
})
