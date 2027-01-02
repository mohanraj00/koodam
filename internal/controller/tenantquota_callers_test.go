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
	"errors"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/gateway"
)

// callersWorld is one TenantQuota with limits for its callers, and a gateway with the caller hook.
type callersWorld struct {
	*WithT
	t   *testing.T
	c   client.Client
	r   *TenantQuotaReconciler
	gw  *fakeCustomers
	key client.ObjectKey
	id  string
	now time.Time
}

func newCallersWorld(t *testing.T) *callersWorld {
	q := limitsQuota("quota", "library", "branch-north", nil)
	q.Finalizers = []string{tenantQuotaFinalizer}
	q.Spec.Callers = &corev1beta1.TenantCallerLimits{Requests: new(int64(3)), Spend: new(resource.MustParse("200m"))}
	w := &callersWorld{WithT: NewWithT(t), t: t, gw: newFakeCustomers(), key: client.ObjectKeyFromObject(&q),
		id: gateway.TenantCustomerID(q.Namespace, q.Spec.Tenant), now: time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)}
	w.c = fake.NewClientBuilder().WithScheme(ingWorld(t).Scheme()).
		WithIndex(&corev1beta1.TenantQuota{}, tenantQuotaIndex, tenantQuotaLabel).WithObjects(&q).
		WithStatusSubresource(&q).Build()
	end := w.now.Add(14 * time.Hour)
	w.gw.limits = map[string]gateway.CallerLimits{}
	w.gw.usage[w.id] = gateway.CustomerUsage{Spend: 0.3, Requests: 4, PeriodEnd: end}
	w.gw.callers = map[string]gateway.CallersUsage{w.id: {PeriodEnd: end, Count: 2, Callers: []gateway.CallerUse{
		{Caller: "reader-1", Requests: 3, Spend: 0.2000000001, Exceeded: true}, {Caller: "reader-2", Requests: 1, Spend: 0.1}}}}
	w.r = &TenantQuotaReconciler{Client: w.c, Customers: w.gw, Now: func() time.Time { return w.now }}
	return w
}

// run does one reconcile and gives back the object and its condition Ready.
func (w *callersWorld) run() (*corev1beta1.TenantQuota, metav1.Condition, error) {
	w.t.Helper()
	_, err := w.r.Reconcile(w.t.Context(), reconcile.Request{NamespacedName: w.key})
	q := &corev1beta1.TenantQuota{}
	w.Expect(w.c.Get(w.t.Context(), w.key, q)).To(Succeed())
	ready := meta.FindStatusCondition(q.Status.Conditions, corev1beta1.TenantQuotaReady)
	w.Expect(ready).NotTo(BeNil())
	return q, *ready, err
}

func TestTenantQuotaCallers(t *testing.T) {
	w := newCallersWorld(t)
	q, ready, err := w.run()
	w.Expect(err).NotTo(HaveOccurred())
	w.Expect(ready.Reason).To(Equal(reasonTenantSynced))
	w.Expect(w.gw.limits[w.id]).To(Equal(gateway.CallerLimits{Period: 24 * time.Hour, Requests: 3, Spend: 0.2}))
	w.Expect(q.Status.CallerCount).To(Equal(int64(2)))
	w.Expect(q.Status.Callers).To(Equal([]corev1beta1.TenantCallerUse{
		{Caller: "reader-1", Requests: 3, Spend: "0.2", Exceeded: true}, {Caller: "reader-2", Requests: 1, Spend: "0.1"}}))

	// The gateway lost the limits. The next reconcile sets them again.
	delete(w.gw.limits, w.id)
	_, _, err = w.run()
	w.Expect(err).NotTo(HaveOccurred())
	w.Expect(w.gw.limits).To(HaveKey(w.id))

	// With no callers in the spec, the gateway and the status have no record of a caller.
	q.Spec.Callers, q.Generation = nil, q.Generation+1
	w.Expect(w.c.Update(t.Context(), q)).To(Succeed())
	q, ready, err = w.run()
	w.Expect(err).NotTo(HaveOccurred())
	w.Expect(ready.Reason).To(Equal(reasonTenantSynced))
	w.Expect(w.gw.limits).To(BeEmpty())
	w.Expect(q.Status.Callers).To(BeEmpty())
	w.Expect(q.Status.CallerCount).To(BeZero())
}

func TestTenantQuotaCallersStatusMaximum(t *testing.T) {
	w := newCallersWorld(t)
	u := gateway.CallersUsage{Count: 700}
	for i := range 700 {
		u.Callers = append(u.Callers, gateway.CallerUse{Caller: fmt.Sprint("reader-", i)})
	}
	w.gw.callers[w.id] = u
	q, _, err := w.run()
	w.Expect(err).NotTo(HaveOccurred())
	w.Expect(q.Status.Callers).To(HaveLen(maxStatusCallers))
	w.Expect(q.Status.CallerCount).To(Equal(int64(700)))
}

func TestTenantQuotaCallersNotAvailable(t *testing.T) {
	for part, change := range map[string]func(*callersWorld){
		"the egress proxy":                       func(w *callersWorld) { w.r.CallersMissing = "the egress proxy" },
		"the caller hook of the bundled gateway": func(w *callersWorld) { w.gw.limits = nil },
	} {
		w := newCallersWorld(t)
		change(w)
		q, ready, err := w.run()
		w.Expect(err).NotTo(HaveOccurred())
		w.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		w.Expect(ready.Reason).To(Equal(reasonTenantCallers))
		w.Expect(ready.Message).To(ContainSubstring(part))
		w.Expect(w.gw.limits).To(BeEmpty())
		// The limits of the tenant have effect.
		w.Expect(w.gw.specs).To(HaveKey(w.id))
		w.Expect(q.Status.Requests).To(Equal(int64(4)))
		w.Expect(q.Status.Callers).To(BeEmpty())
	}
}

func TestTenantQuotaCallersGatewayError(t *testing.T) {
	w := newCallersWorld(t)
	_, _, err := w.run()
	w.Expect(err).NotTo(HaveOccurred())
	w.gw.callersErr = errors.New("bad value reader-1")
	q, ready, err := w.run()
	w.Expect(err).To(MatchError(errTenantGateway))
	w.Expect(err.Error()).NotTo(ContainSubstring("reader-1"))
	w.Expect(ready.Reason).To(Equal(reasonTenantGateway))
	w.Expect(q.Status.Callers).To(HaveLen(2), "the callers of the current period stay")

	// After the end of the period, the status has no caller, also if the gateway call fails. The
	// customer already has the next period.
	w.now = w.now.Add(15 * time.Hour)
	w.gw.usage[w.id] = gateway.CustomerUsage{PeriodEnd: w.now.Add(23 * time.Hour)}
	q, _, err = w.run()
	w.Expect(err).To(HaveOccurred())
	w.Expect(q.Status.Callers).To(BeEmpty())
	w.Expect(q.Status.CallerCount).To(BeZero())
}

func TestTenantQuotaDeleteRemovesTheCallers(t *testing.T) {
	w := newCallersWorld(t)
	q, _, err := w.run()
	w.Expect(err).NotTo(HaveOccurred())
	w.Expect(w.c.Delete(t.Context(), q)).To(Succeed())
	_, err = w.r.Reconcile(t.Context(), reconcile.Request{NamespacedName: w.key})
	w.Expect(err).NotTo(HaveOccurred())
	w.Expect(w.gw.limits).To(BeEmpty())
	w.Expect(w.gw.deletes).To(Equal([]string{w.id}))
}
