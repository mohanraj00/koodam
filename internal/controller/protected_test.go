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
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/gateway"
	"github.com/mohanraj00/koodam/internal/protect"
)

func protectShop(t *testing.T) protect.Apps {
	t.Helper()
	apps, err := protect.Parse("team-a/shop")
	if err != nil {
		t.Fatal(err)
	}
	return apps
}

// Only the check pods of the protected App get the flag, and the pods of each other App do not
// change.
func TestClaimCheckProtectedRecords(t *testing.T) {
	const flag, other = "--protected-records", "team-c"
	claim := AppClaimCheck{Issuer: limitsIssuer, JWKS: checkTestJWKS, Namespace: checkTestNS, Image: checkTestImage}
	for name, c := range map[string]struct {
		change func(*corev1beta1.AppVersion)
		want   bool
	}{
		"the App":                           {func(*corev1beta1.AppVersion) {}, true},
		"a different App":                   {func(av *corev1beta1.AppVersion) { av.Spec.AppRef.Name = "books" }, false},
		"the name in a different namespace": {func(av *corev1beta1.AppVersion) { av.Namespace = other }, false},
	} {
		av, app := checkTestVersion()
		c.change(av)
		off, err := claim.deployment(av, app, testEgress.ClusterDomain, "")
		if err != nil {
			t.Fatal(err)
		}
		protected := claim
		protected.Protected = protectShop(t)
		on, err := protected.deployment(av, app, testEgress.ClusterDomain, "")
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(off.Spec.Template.Spec.Containers[0].Args, flag) ||
			slices.Contains(on.Spec.Template.Spec.Containers[0].Args, flag) != c.want {
			t.Errorf("%s: the arguments are %v", name, on.Spec.Template.Spec.Containers[0].Args)
		}
		if (on.Annotations[templateHashAnnotation] != off.Annotations[templateHashAnnotation]) != c.want {
			t.Errorf("%s: the change of the pod template is not correct", name)
		}
	}
}

// The name and the label of each TenantQuota are markers. In the namespace of a protected App, no
// line of the manager and no error has one of them. controller-runtime writes the returned error
// with the logger of the reconcile, and the test does the same.
func TestTenantQuotaProtectedLog(t *testing.T) {
	const name, label, caller, other = "marker-name", "marker-label", "marker-caller", "team-c"
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "tenantquotas"}, name, errors.New(label))
	for _, c := range []struct {
		name       string
		namespace  string
		gatewayErr error
		apiErr     error
		remove     bool
		want       string
	}{
		{name: "a new state", namespace: checkTestApp, want: "The quota state of a tenant changed"},
		{name: "a delete", namespace: checkTestApp, remove: true, want: "Deleted the gateway customer of a tenant"},
		{name: "a gateway error", namespace: checkTestApp, want: "HTTP 500",
			gatewayErr: &gateway.HTTPError{Status: http.StatusInternalServerError, Body: label}},
		{name: "an API error", namespace: checkTestApp, apiErr: conflict, want: "Conflict"},
		{name: "a different namespace", namespace: other, want: "The quota state of a tenant changed"},
		{name: "an API error in a different namespace", namespace: other, apiErr: conflict, want: "Operation cannot be fulfilled"},
	} {
		q := limitsQuota(name, c.namespace, label, func(q *corev1beta1.TenantQuota) {
			q.Spec.Callers = &corev1beta1.TenantCallerLimits{}
		})
		q.Finalizers = []string{tenantQuotaFinalizer}
		cl := fake.NewClientBuilder().WithScheme(ingWorld(t).Scheme()).WithObjects(&q).WithStatusSubresource(&q).
			WithIndex(&corev1beta1.TenantQuota{}, tenantQuotaIndex, tenantQuotaLabel).
			WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string,
				obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if c.apiErr != nil {
					return c.apiErr
				}
				return cl.SubResource(sub).Update(ctx, obj, opts...)
			}}).Build()
		if c.remove {
			if err := cl.Delete(t.Context(), &q); err != nil {
				t.Fatal(err)
			}
		}
		gw := newFakeCustomers()
		gw.err = c.gatewayErr
		id, end := gateway.TenantCustomerID(c.namespace, label), time.Now().Add(time.Hour)
		gw.usage[id] = gateway.CustomerUsage{Requests: 7, PeriodEnd: end}
		gw.limits = map[string]gateway.CallerLimits{id: {}}
		gw.callers = map[string]gateway.CallersUsage{id: {PeriodEnd: end, Count: 1,
			Callers: []gateway.CallerUse{{Caller: caller, Requests: 7, Exceeded: true}}}}
		r := &TenantQuotaReconciler{Client: cl, Customers: gw, Protected: protectShop(t)}
		var lines []string
		base := funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{})
		req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: c.namespace, Name: name}}
		log := r.logConstructor(base)(&req)
		if _, err := r.Reconcile(logf.IntoContext(t.Context(), log), req); err != nil {
			log.Error(err, "Reconciler error")
		}
		text := strings.Join(lines, "\n")
		if !strings.Contains(text, c.want) || !strings.Contains(text, `"namespace"="`+c.namespace+`"`) {
			t.Errorf("%s: the log does not have %q and the namespace: %s", c.name, c.want, text)
		}
		if strings.Contains(text, caller) {
			t.Errorf("%s: the log has the caller: %s", c.name, text)
		}
		// The caller is in the status, so the test examines a reconcile that read it.
		if c.gatewayErr == nil && c.apiErr == nil && !c.remove {
			if err := cl.Get(t.Context(), req.NamespacedName, &q); err != nil || len(q.Status.Callers) != 1 {
				t.Errorf("%s: the status has the callers %v, %v", c.name, q.Status.Callers, err)
			}
		}
		protected := c.namespace == checkTestApp
		if protected && strings.Contains(text, "marker") {
			t.Errorf("%s: the log has a marker: %s", c.name, text)
		}
		if !protected && !strings.Contains(text, `"name"="`+name+`"`) {
			t.Errorf("%s: the default log changed: %s", c.name, text)
		}
		if !protected && c.apiErr == nil && !strings.Contains(text, `"tenant"="`+label+`"`) {
			t.Errorf("%s: the default log has no tenant: %s", c.name, text)
		}
	}
	// The logger of the controller with no request has the fields of the default logger.
	var line string
	r := &TenantQuotaReconciler{}
	log := func() logr.Logger {
		return funcr.New(func(_, args string) { line = args }, funcr.Options{})
	}
	r.logConstructor(log())(nil).Info("start")
	if line != `"level"=0 "msg"="start" "controller"="tenantquota" "controllerGroup"="core.koodam.dev" `+
		`"controllerKind"="TenantQuota"` {
		t.Errorf("the line of the controller is %s", line)
	}
}
