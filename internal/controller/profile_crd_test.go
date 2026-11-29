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
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

var _ = Describe("Profile costGroups CRD", func() {
	DescribeTable("checks the allowed set", func(groups []string, valid bool) {
		p := &corev1beta1.Profile{ObjectMeta: metav1.ObjectMeta{GenerateName: "cost-crd-"},
			Spec: corev1beta1.ProfileSpec{CostGroups: groups}}
		err := k8sClient.Create(context.Background(), p)
		if err == nil {
			DeferCleanup(func() { Expect(k8sClient.Delete(context.Background(), p)).To(Succeed()) })
		}
		if valid {
			Expect(err).NotTo(HaveOccurred())
			Expect(p.Spec.CostGroups).To(ConsistOf(groups))
		} else {
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "the error is not Invalid: %v", err)
			Expect(err.Error()).To(ContainSubstring("spec.costGroups"))
		}
	},
		Entry("permits valid values", []string{testCostGroupDenied, testCostGroupAllowed, "0", strings.Repeat("a", 63)}, true),
		Entry("refuses a value outside the pattern", []string{"Project_A"}, false),
		Entry("refuses an empty value", []string{""}, false),
		Entry("refuses a long value", []string{strings.Repeat("a", 64)}, false),
		Entry("refuses more than 32 values", func() []string {
			groups := make([]string, 33)
			for i := range groups {
				groups[i] = "group-" + strconv.Itoa(i)
			}
			return groups
		}(), false),
	)
})

var _ = Describe("Profile egress CRD", func() {
	hosts := make([]string, 65)
	for i := range hosts {
		hosts[i] = "host-" + strconv.Itoa(i) + ".example.test"
	}
	DescribeTable("checks spec.egress.allowHosts", func(entries []string, valid bool) {
		p := &corev1beta1.Profile{ObjectMeta: metav1.ObjectMeta{GenerateName: "egress-crd-"},
			Spec: corev1beta1.ProfileSpec{Egress: &corev1beta1.ProfileEgress{AllowHosts: entries}}}
		err := k8sClient.Create(context.Background(), p)
		if valid {
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(k8sClient.Delete(context.Background(), p)).To(Succeed()) })
			Expect(p.Spec.Egress.AllowHosts).To(Equal(entries))
			// A new read keeps an empty list as an empty list, not as a missing field.
			got := &corev1beta1.Profile{}
			Expect(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(p), got)).To(Succeed())
			Expect(got.Spec.Egress).NotTo(BeNil())
			Expect(got.Spec.Egress.AllowHosts).To(Equal(entries))
		} else {
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "the error is not Invalid: %v", err)
			Expect(err.Error()).To(ContainSubstring("spec.egress.allowHosts"))
		}
	},
		Entry("keeps an empty list", []string{}, true),
		Entry("permits 64 hosts", hosts[:64], true),
		Entry("refuses 65 hosts", hosts, false),
		Entry("permits host forms", []string{"API.example.test.:1", "*.example.test:65535", "192.0.2.1",
			"2001:db8::1", "[2001:db8::1]:443", "::ffff:192.0.2.1"}, true),
		Entry("refuses a path", []string{"api.example.test/path"}, false),
		Entry("refuses a scheme", []string{"https://api.example.test"}, false),
		Entry("refuses a space", []string{"api.example.test "}, false),
		Entry("refuses an empty entry", []string{""}, false),
		Entry("refuses port zero", []string{"api.example.test:0"}, false),
		Entry("refuses a port above 65535", []string{"api.example.test:65536"}, false),
		Entry("refuses a malformed IPv6 address", []string{"[2001::db8::1]:443"}, false),
	)
})
