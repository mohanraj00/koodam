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
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/gateway"
)

// indexedClient gives a client with no cache the list by tenantQuotaIndex. The API server does
// not know this index.
type indexedClient struct{ client.Client }

func (c indexedClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	o := (&client.ListOptions{}).ApplyOptions(opts)
	quotas, ok := list.(*corev1beta1.TenantQuotaList)
	if !ok || o.FieldSelector == nil {
		return c.Client.List(ctx, list, opts...)
	}
	tenant, found := o.FieldSelector.RequiresExactMatch(tenantQuotaIndex)
	if !found {
		return fmt.Errorf("the list does not use the index %s", tenantQuotaIndex)
	}
	if err := c.Client.List(ctx, list, client.InNamespace(o.Namespace)); err != nil {
		return err
	}
	quotas.Items = slices.DeleteFunc(quotas.Items, func(q corev1beta1.TenantQuota) bool { return q.Spec.Tenant != tenant })
	return nil
}

func syncedQuota(name, tenant string, age time.Duration) *corev1beta1.TenantQuota {
	q := limitsQuota(name, testTeam, tenant, nil)
	q.Finalizers = []string{tenantQuotaFinalizer}
	q.CreationTimestamp = metav1.NewTime(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Add(-age))
	return &q
}

// A reconcile of one TenantQuota and the map of its events read only the TenantQuotas of its tenant.
func TestTenantQuotaListsOnlyItsTenant(t *testing.T) {
	var got []int
	const others = 20
	objs := make([]client.Object, 0, others+2)
	objs = append(objs, syncedQuota("first", "north", time.Hour), syncedQuota("second", "north", 0))
	for i := range others {
		objs = append(objs, syncedQuota(fmt.Sprintf("other-%d", i), fmt.Sprintf("south-%d", i), 0))
	}
	c := fake.NewClientBuilder().WithScheme(ingWorld(t).Scheme()).
		WithIndex(&corev1beta1.TenantQuota{}, tenantQuotaIndex, tenantQuotaLabel).
		WithObjects(objs...).WithStatusSubresource(&corev1beta1.TenantQuota{}).
		WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch,
			list client.ObjectList, opts ...client.ListOption) error {
			err := c.List(ctx, list, opts...)
			if l, ok := list.(*corev1beta1.TenantQuotaList); ok {
				got = append(got, len(l.Items))
			}
			return err
		}}).Build()
	r := &TenantQuotaReconciler{Client: c, Customers: newFakeCustomers()}
	if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(objs[0])}); err != nil {
		t.Fatal(err)
	}
	reqs := r.sameTenant(t.Context(), objs[0])
	if len(reqs) != 1 || reqs[0].Name != "second" {
		t.Errorf("sameTenant gives %v.", reqs)
	}
	if !slices.Equal(got, []int{2, 2}) {
		t.Errorf("The lists have %v objects. Each list must have only the 2 objects of the tenant.", got)
	}
}

// slowCustomers stops in CustomerUsage until the test lets it continue.
type slowCustomers struct {
	*fakeCustomers
	in, out chan struct{}
}

func (s *slowCustomers) CustomerUsage(ctx context.Context, id string) (gateway.CustomerUsage, error) {
	s.in <- struct{}{}
	<-s.out
	return s.fakeCustomers.CustomerUsage(ctx, id)
}

// While the new owner of a tenant is in a reconcile, the delete of the old TenantQuota makes no
// gateway call and waits. After that it finds the owner, and the customer stays.
func TestTenantQuotaDeleteWaitsForTheNewOwner(t *testing.T) {
	now := metav1.Now()
	old, owner := syncedQuota("old", "north", time.Hour), syncedQuota("new", "north", 0)
	old.DeletionTimestamp = &now
	c := fake.NewClientBuilder().WithScheme(ingWorld(t).Scheme()).
		WithIndex(&corev1beta1.TenantQuota{}, tenantQuotaIndex, tenantQuotaLabel).
		WithObjects(old, owner).WithStatusSubresource(&corev1beta1.TenantQuota{}).Build()
	gw := &slowCustomers{fakeCustomers: newFakeCustomers(), in: make(chan struct{}), out: make(chan struct{})}
	r := &TenantQuotaReconciler{Client: c, Customers: gw}
	run := func(q *corev1beta1.TenantQuota) (reconcile.Result, error) {
		return r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(q)})
	}
	done := make(chan error, 1)
	go func() {
		_, err := run(owner)
		done <- err
	}()
	<-gw.in
	res, err := run(old)
	if err != nil || res.RequeueAfter != tenantBusyDelay {
		t.Errorf("The delete gave the result %+v and the error %v while the owner was in a reconcile.", res, err)
	}
	close(gw.out)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if res, err := run(old); err != nil || res.RequeueAfter != 0 {
		t.Errorf("The next try of the delete gave the result %+v and the error %v.", res, err)
	}
	if len(gw.deletes) != 0 || len(gw.specs) != 1 {
		t.Errorf("The gateway got the deletes %v and has %d customers.", gw.deletes, len(gw.specs))
	}
}

// Only the status write of the controller gives no new reconcile.
func TestTenantQuotaChanged(t *testing.T) {
	now := metav1.Now()
	for name, tc := range map[string]struct {
		change func(*corev1beta1.TenantQuota)
		want   bool
	}{
		"status write":       {func(q *corev1beta1.TenantQuota) { q.Status.Requests = 7; q.ResourceVersion = "2" }, false},
		"new generation":     {func(q *corev1beta1.TenantQuota) { q.Generation++ }, true},
		"finalizer removed":  {func(q *corev1beta1.TenantQuota) { q.Finalizers = nil }, true},
		"deletion requested": {func(q *corev1beta1.TenantQuota) { q.DeletionTimestamp = &now }, true},
		"new object":         {func(q *corev1beta1.TenantQuota) { q.UID = "second-uid" }, true},
	} {
		a := syncedQuota("quota", "north", 0)
		b := a.DeepCopy()
		tc.change(b)
		if got := tenantQuotaChanged().Update(event.UpdateEvent{ObjectOld: a, ObjectNew: b}); got != tc.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}
