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
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlopts "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/gateway"
	"github.com/mohanraj00/koodam/internal/protect"
	"github.com/mohanraj00/koodam/internal/tenanttoken"
)

const (
	// tenantQuotaFinalizer keeps a TenantQuota until the gateway customer is deleted or another
	// TenantQuota in the namespace owns the label.
	tenantQuotaFinalizer = "core.koodam.dev/tenantquota-customer"
	// tenantQuotaController is the name of the controller in the log and the metrics.
	tenantQuotaController = "tenantquota"
	// DefaultTenantUsageInterval is the time between 2 reads of the use of a tenant.
	DefaultTenantUsageInterval = 30 * time.Second
	// DefaultTenantUsageWorkers is the maximum count of tenants that the controller reads at one time.
	DefaultTenantUsageWorkers = 8
	// tenantQuotaIndex is the cache index of the tenant label. A list with this index and a
	// namespace gives only the TenantQuotas of one tenant.
	tenantQuotaIndex = "spec.tenant"
	// tenantBusyDelay is the wait before the next try when a different TenantQuota of the same
	// tenant is in a reconcile.
	tenantBusyDelay = time.Second

	reasonTenantSynced    = "Synced"
	reasonTenantDuplicate = "DuplicateTenant"
	reasonTenantReserved  = "ReservedTenant"
	reasonTenantGateway   = "GatewayError"
	reasonTenantWithin    = "WithinQuota"
	reasonTenantCapped    = "RequestCountCapped"
	reasonTenantCallers   = "CallersNotAvailable"

	// maxStatusCallers is the maximum count of callers in the status.
	maxStatusCallers = 500
)

// TenantQuotaReconciler makes the gateway customer for each namespace and tenant label. It
// writes the use of the current period to the status of the TenantQuota. The claim check of an
// App reads the condition QuotaExceeded.
//
// The App role has the grants of this controller. The verb update on tenantquotas adds and
// removes the finalizer. The controller makes no object for a TenantQuota.
type TenantQuotaReconciler struct {
	client.Client
	// Customers is the gateway with the tenant customers.
	Customers gateway.Customers
	// Interval is the time between 2 reads of the use. If it is 0, the controller uses
	// DefaultTenantUsageInterval.
	Interval time.Duration
	// Workers is the maximum count of reconciles at one time, and thus the bound of the load on
	// the gateway. If it is 0, the controller uses DefaultTenantUsageWorkers.
	Workers int
	// Now is the clock. If it is nil, the controller uses time.Now.
	Now func() time.Time
	// CallersMissing names the part of the install that the limits of a caller need and that is not
	// there. If it is empty, the install has each part that the manager knows.
	CallersMissing string
	// Protected has the Apps with protected records.
	Protected protect.Apps
	// busy has the ID of each customer that is in a reconcile.
	busy sync.Map
}

// +kubebuilder:rbac:groups=core.koodam.dev,resources=tenantquotas,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=core.koodam.dev,resources=tenantquotas/status,verbs=update
// +kubebuilder:rbac:groups=core.koodam.dev,resources=tenantquotas/finalizers,verbs=update

// Reconcile makes the gateway customer equal to the spec and reads its use.
func (r *TenantQuotaReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	res, err := r.reconcile(ctx, req)
	return res, r.logError(req.Namespace, err)
}

func (r *TenantQuotaReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	q := &corev1beta1.TenantQuota{}
	if err := r.Get(ctx, req.NamespacedName, q); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if q.Spec.Tenant == tenanttoken.NoTenant {
		return ctrl.Result{}, r.reserved(ctx, q)
	}
	// Two TenantQuotas can have one customer. Only one of them makes gateway calls at a time, and it
	// finds the owner after it has the customer. Thus the delete of an old TenantQuota cannot remove
	// the customer that a new owner made.
	id := gateway.TenantCustomerID(q.Namespace, q.Spec.Tenant)
	if _, held := r.busy.LoadOrStore(id, true); held {
		return ctrl.Result{RequeueAfter: tenantBusyDelay}, nil
	}
	defer r.busy.Delete(id)
	owner, err := r.owner(ctx, q.Namespace, q.Spec.Tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !q.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.release(ctx, q, owner)
	}
	if !controllerutil.ContainsFinalizer(q, tenantQuotaFinalizer) {
		// The finalizer is in the object before the gateway gets a customer. The update starts the
		// next reconcile.
		controllerutil.AddFinalizer(q, tenantQuotaFinalizer)
		return ctrl.Result{}, r.Update(ctx, q)
	}
	if owner == nil || owner.UID != q.UID {
		return ctrl.Result{}, r.noEffect(ctx, q, reasonTenantDuplicate,
			"An older TenantQuota in the namespace has this tenant label. This TenantQuota has no effect.")
	}
	old := q.Status.DeepCopy()
	synced := tenantSynced(q)
	usage, err := r.sync(ctx, q)
	missing := ""
	if err == nil {
		r.setUsage(ctx, q, usage)
		missing, err = r.syncCallers(ctx, q, synced)
	}
	if err != nil {
		r.dropOldCallers(q, old)
		// The message is fixed text, because a gateway error can have data of the gateway. The
		// condition QuotaExceeded keeps its last value.
		r.setReady(q, metav1.ConditionFalse, reasonTenantGateway, "A call to the gateway failed. The controller tries again.")
		if werr := r.writeStatus(ctx, q, old); werr != nil {
			return ctrl.Result{}, werr
		}
		return ctrl.Result{}, tenantGatewayError(err)
	}
	if missing == "" {
		r.setReady(q, metav1.ConditionTrue, reasonTenantSynced, "The gateway has the customer of the tenant with the limits of the spec.")
	} else {
		r.setReady(q, metav1.ConditionFalse, reasonTenantCallers,
			"The limits of the callers have no effect, because this part is missing: "+missing+". The limits of the tenant have effect.")
	}
	if err := r.writeStatus(ctx, q, old); err != nil {
		return ctrl.Result{}, err
	}
	interval := r.Interval
	if interval <= 0 {
		interval = DefaultTenantUsageInterval
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}

// reserved is the reconcile of a TenantQuota with the reserved label. The API refuses such an
// object, but an object can be older than that rule. The gateway customer of this label counts
// each model call with no tenant. Thus the controller makes no gateway call for the object: it
// sets no limits, and a delete of the object does not delete the customer.
func (r *TenantQuotaReconciler) reserved(ctx context.Context, q *corev1beta1.TenantQuota) error {
	if controllerutil.RemoveFinalizer(q, tenantQuotaFinalizer) {
		// The update starts the next reconcile.
		return r.Update(ctx, q)
	}
	if !q.DeletionTimestamp.IsZero() {
		return nil
	}
	return r.noEffect(ctx, q, reasonTenantReserved,
		"The tenant label is reserved for the model calls with no tenant. This TenantQuota has no effect.")
}

// noEffect writes the status of a TenantQuota that has no effect: no use, no condition
// QuotaExceeded, and Ready=False with the reason.
func (r *TenantQuotaReconciler) noEffect(ctx context.Context, q *corev1beta1.TenantQuota, reason, message string) error {
	old := q.Status.DeepCopy()
	q.Status = corev1beta1.TenantQuotaStatus{Conditions: q.Status.Conditions}
	meta.RemoveStatusCondition(&q.Status.Conditions, corev1beta1.TenantQuotaExceeded)
	r.setReady(q, metav1.ConditionFalse, reason, message)
	return r.writeStatus(ctx, q, old)
}

// owner returns the oldest TenantQuota with the tenant label in the namespace that is not in
// delete. The name decides between 2 objects with the same creation time.
func (r *TenantQuotaReconciler) owner(ctx context.Context, namespace, tenant string) (*corev1beta1.TenantQuota, error) {
	all, err := r.quotas(ctx, namespace, tenant)
	return tenantOwner(all, namespace, tenant), err
}

// quotas returns each TenantQuota with the tenant label in the namespace.
func (r *TenantQuotaReconciler) quotas(ctx context.Context, namespace, tenant string) ([]corev1beta1.TenantQuota, error) {
	list := &corev1beta1.TenantQuotaList{}
	err := r.List(ctx, list, client.InNamespace(namespace), client.MatchingFields{tenantQuotaIndex: tenant})
	return list.Items, err
}

// tenantQuotaLabel gives the value of tenantQuotaIndex.
func tenantQuotaLabel(obj client.Object) []string {
	if q, ok := obj.(*corev1beta1.TenantQuota); ok {
		return []string{q.Spec.Tenant}
	}
	return nil
}

// tenantOwner returns the owner of a tenant label in a namespace, or nil.
func tenantOwner(all []corev1beta1.TenantQuota, namespace, tenant string) *corev1beta1.TenantQuota {
	var owner *corev1beta1.TenantQuota
	for i := range all {
		q := &all[i]
		if q.Namespace != namespace || q.Spec.Tenant != tenant || !q.DeletionTimestamp.IsZero() {
			continue
		}
		if owner == nil || tenantQuotaOrder(q, owner) < 0 {
			owner = q
		}
	}
	return owner
}

func tenantQuotaOrder(a, b *corev1beta1.TenantQuota) int {
	if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
		return c
	}
	return strings.Compare(a.Name, b.Name)
}

// release deletes the gateway customer of a TenantQuota in delete, then removes the finalizer.
// If another TenantQuota in the namespace has the label, it sets the limits and the customer
// keeps its spend.
func (r *TenantQuotaReconciler) release(ctx context.Context, q, owner *corev1beta1.TenantQuota) error {
	if !controllerutil.ContainsFinalizer(q, tenantQuotaFinalizer) {
		return nil
	}
	if owner == nil {
		id := gateway.TenantCustomerID(q.Namespace, q.Spec.Tenant)
		if err := r.Customers.DeleteCallers(ctx, id); err != nil {
			return tenantGatewayError(err)
		}
		if err := r.Customers.DeleteCustomer(ctx, id); err != nil {
			return tenantGatewayError(err)
		}
		r.logTenant(ctx, q, "Deleted the gateway customer of a tenant")
	}
	controllerutil.RemoveFinalizer(q, tenantQuotaFinalizer)
	return r.Update(ctx, q)
}

// sync makes the gateway customer equal to the spec and reads the use of the current period.
// After the gateway accepted the limits of a generation, a reconcile only reads the use. If the
// gateway then has no customer, the controller makes the customer again.
func (r *TenantQuotaReconciler) sync(ctx context.Context, q *corev1beta1.TenantQuota) (gateway.CustomerUsage, error) {
	spec := tenantCustomer(q)
	if tenantSynced(q) {
		usage, err := r.Customers.CustomerUsage(ctx, spec.ID)
		if !errors.Is(err, gateway.ErrCustomerNotFound) {
			return usage, err
		}
	}
	if err := r.Customers.SetCustomer(ctx, spec); err != nil {
		return gateway.CustomerUsage{}, err
	}
	return r.Customers.CustomerUsage(ctx, spec.ID)
}

// tenantSynced tells if the gateway accepted the limits of the current generation.
func tenantSynced(q *corev1beta1.TenantQuota) bool {
	ready := meta.FindStatusCondition(q.Status.Conditions, corev1beta1.TenantQuotaReady)
	return ready != nil && ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == q.Generation
}

// syncCallers makes the limits of the callers in the gateway equal to the spec, and writes the use
// of the callers to the status. synced tells if the gateway has the limits of the generation. The
// result names the part of the install that is missing, or is empty.
func (r *TenantQuotaReconciler) syncCallers(ctx context.Context, q *corev1beta1.TenantQuota, synced bool) (string, error) {
	id := gateway.TenantCustomerID(q.Namespace, q.Spec.Tenant)
	if q.Spec.Callers == nil || r.CallersMissing != "" {
		q.Status.Callers, q.Status.CallerCount = nil, 0
		if !synced {
			if err := r.Customers.DeleteCallers(ctx, id); err != nil {
				return "", err
			}
		}
		if q.Spec.Callers == nil {
			return "", nil
		}
		return r.CallersMissing, nil
	}
	var usage gateway.CallersUsage
	err := gateway.ErrCallersNotFound
	if synced {
		usage, err = r.Customers.CallersUsage(ctx, id)
	}
	if errors.Is(err, gateway.ErrCallersNotFound) {
		limits := gateway.CallerLimits{Period: tenantPeriod(q)}
		if q.Spec.Callers.Requests != nil {
			limits.Requests = *q.Spec.Callers.Requests
		}
		if q.Spec.Callers.Spend != nil {
			limits.Spend = q.Spec.Callers.Spend.AsApproximateFloat64()
		}
		err = r.Customers.SetCallers(ctx, id, limits)
		if errors.Is(err, gateway.ErrNoCallerHook) {
			q.Status.Callers, q.Status.CallerCount = nil, 0
			return "the caller hook of the bundled gateway", nil
		}
		if err == nil {
			usage, err = r.Customers.CallersUsage(ctx, id)
		}
	}
	if err != nil {
		return "", err
	}
	q.Status.Callers, q.Status.CallerCount = nil, usage.Count
	for _, c := range usage.Callers[:min(len(usage.Callers), maxStatusCallers)] {
		q.Status.Callers = append(q.Status.Callers, corev1beta1.TenantCallerUse{Caller: c.Caller,
			Requests: c.Requests, Spend: tenantSpend(c.Spend), Exceeded: c.Exceeded})
	}
	return "", nil
}

// dropOldCallers removes the callers of a period that ended from the status, for a reconcile that
// cannot read the gateway. old is the status before the reconcile.
func (r *TenantQuotaReconciler) dropOldCallers(q *corev1beta1.TenantQuota, old *corev1beta1.TenantQuotaStatus) {
	if q.Spec.Callers == nil || old.PeriodEnd == nil || !r.now().Before(old.PeriodEnd.Time) {
		q.Status.Callers, q.Status.CallerCount = nil, 0
	}
}

// errTenantGateway is the error of a gateway call that failed, with no text of the gateway.
var errTenantGateway = errors.New("a call to the gateway failed")

// tenantGatewayError gives back the error that a reconcile returns for a gateway error. The text
// of a gateway error can have data of the gateway, and controller-runtime writes a returned error
// to the manager log. Thus the result has fixed text and, for an HTTP answer, the status.
func tenantGatewayError(err error) error {
	if he, ok := errors.AsType[*gateway.HTTPError](err); ok {
		return fmt.Errorf("%w: HTTP %d", errTenantGateway, he.Status)
	}
	return errTenantGateway
}

// tenantCustomer gives back the gateway customer of a TenantQuota.
func tenantCustomer(q *corev1beta1.TenantQuota) gateway.CustomerSpec {
	spec := gateway.CustomerSpec{ID: gateway.TenantCustomerID(q.Namespace, q.Spec.Tenant), Period: tenantPeriod(q)}
	if q.Spec.Spend != nil {
		spec.Budget = q.Spec.Spend.AsApproximateFloat64()
	}
	if q.Spec.RateLimit != nil {
		// The gateway counts for each minute. A rate below 1 for each minute is 1.
		perMinute := q.Spec.RateLimit.RequestsPerSecond.AsApproximateFloat64() * 60
		spec.RequestsPerMinute = int64(math.Max(1, math.Ceil(perMinute)))
	}
	return spec
}

func tenantPeriod(q *corev1beta1.TenantQuota) time.Duration {
	if q.Spec.Period == corev1beta1.TenantQuotaPeriodHour {
		return time.Hour
	}
	return 24 * time.Hour
}

// tenantSpend gives back a spend for the status. The gateway adds small float values, and 6 decimal
// places keep the status stable.
func tenantSpend(v float64) string {
	return strconv.FormatFloat(math.Round(v*1e6)/1e6, 'f', -1, 64)
}

// setUsage writes the use to the status and sets the condition QuotaExceeded. A change of this
// condition goes to the log with the typed reason.
func (r *TenantQuotaReconciler) setUsage(ctx context.Context, q *corev1beta1.TenantQuota, u gateway.CustomerUsage) {
	q.Status.Requests = u.Requests
	q.Status.Spend = tenantSpend(u.Spend)
	q.Status.PeriodEnd = &metav1.Time{Time: u.PeriodEnd.Truncate(time.Second)}
	var limits []string
	// A count that the gateway stopped at its maximum is a minimum. At the limit or above it, the
	// tenant is at the limit. Below the limit, the count cannot show the state of the tenant.
	capped := false
	if q.Spec.Requests != nil {
		switch {
		case u.Requests >= *q.Spec.Requests:
			limits = append(limits, "requests")
		case u.RequestsCapped:
			capped = true
		}
	}
	if q.Spec.Spend != nil && u.Spend >= q.Spec.Spend.AsApproximateFloat64() {
		limits = append(limits, "spend")
	}
	cond := metav1.Condition{Type: corev1beta1.TenantQuotaExceeded, Status: metav1.ConditionFalse,
		Reason: reasonTenantWithin, Message: "The tenant is below each limit of the current period.",
		ObservedGeneration: q.Generation}
	switch {
	case len(limits) > 0:
		cond.Status, cond.Reason = metav1.ConditionTrue, corev1beta1.ReasonTenantQuotaExceeded
		cond.Message = "The tenant is at this limit of the current period: " + strings.Join(limits, ", ") + "."
	case capped:
		cond.Status, cond.Reason = metav1.ConditionUnknown, reasonTenantCapped
		cond.Message = "The gateway stopped the count of the requests at its maximum, below the limit of the spec. " +
			"The requests of the status are a minimum."
	}
	if meta.SetStatusCondition(&q.Status.Conditions, cond) {
		r.logTenant(ctx, q, "The quota state of a tenant changed", "reason", cond.Reason,
			"requests", q.Status.Requests, "spend", q.Status.Spend)
	}
}

// logError gives back the error for the manager log. An error of the Kubernetes API has the name of
// the TenantQuota, and the name can be the tenant label. Thus in the namespace of a protected App,
// the error has only the reason of the API.
func (r *TenantQuotaReconciler) logError(namespace string, err error) error {
	if err == nil || errors.Is(err, errTenantGateway) || !r.Protected.InNamespace(namespace) {
		return err
	}
	return fmt.Errorf("a call to the Kubernetes API failed: reason %q", apierrors.ReasonForError(err))
}

// logConstructor gives back the logger of a reconcile. It has the fields of the default logger of
// controller-runtime, but no name of a TenantQuota in the namespace of a protected App.
func (r *TenantQuotaReconciler) logConstructor(base logr.Logger) func(*reconcile.Request) logr.Logger {
	base = base.WithValues("controller", tenantQuotaController, "controllerGroup", corev1beta1.GroupVersion.Group,
		"controllerKind", "TenantQuota")
	return func(req *reconcile.Request) logr.Logger {
		switch {
		case req == nil:
			return base
		case r.Protected.InNamespace(req.Namespace):
			return base.WithValues("namespace", req.Namespace)
		}
		return base.WithValues("TenantQuota", klog.KRef(req.Namespace, req.Name),
			"namespace", req.Namespace, "name", req.Name)
	}
}

// logTenant writes a line about a tenant. In the namespace of a protected App, the line has no
// tenant label.
func (r *TenantQuotaReconciler) logTenant(ctx context.Context, q *corev1beta1.TenantQuota, message string, fields ...any) {
	if !r.Protected.InNamespace(q.Namespace) {
		fields = append(fields, "tenant", q.Spec.Tenant)
	}
	logf.FromContext(ctx).Info(message, fields...)
}

func (r *TenantQuotaReconciler) setReady(q *corev1beta1.TenantQuota, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&q.Status.Conditions, metav1.Condition{Type: corev1beta1.TenantQuotaReady, Status: status,
		Reason: reason, Message: message, ObservedGeneration: q.Generation})
}

// writeStatus writes the status only if it changed. ObservedTime is the time of this write.
func (r *TenantQuotaReconciler) writeStatus(ctx context.Context, q *corev1beta1.TenantQuota,
	old *corev1beta1.TenantQuotaStatus) error {
	q.Status.ObservedTime = old.ObservedTime
	if equality.Semantic.DeepEqual(*old, q.Status) {
		return nil
	}
	q.Status.ObservedTime = &metav1.Time{Time: r.now().Truncate(time.Second)}
	return r.Status().Update(ctx, q)
}

func (r *TenantQuotaReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// sameTenant returns the other TenantQuotas with the same tenant label in the namespace.
// Thus a TenantQuota gets the label when the owner goes.
func (r *TenantQuotaReconciler) sameTenant(ctx context.Context, obj client.Object) []reconcile.Request {
	q, ok := obj.(*corev1beta1.TenantQuota)
	if !ok {
		return nil
	}
	all, err := r.quotas(ctx, q.Namespace, q.Spec.Tenant)
	if err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for i := range all {
		if o := &all[i]; o.UID != q.UID {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(o)})
		}
	}
	return reqs
}

// tenantQuotaChanged ignores an update of only the status. The controller writes the status after
// each read with a new value, and that event would start a second read of the same use.
func tenantQuotaChanged() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		if e.ObjectOld == nil || e.ObjectNew == nil {
			return false
		}
		return e.ObjectOld.GetUID() != e.ObjectNew.GetUID() ||
			e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
			e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero() ||
			!slices.Equal(e.ObjectOld.GetFinalizers(), e.ObjectNew.GetFinalizers())
	}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *TenantQuotaReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &corev1beta1.TenantQuota{}, tenantQuotaIndex,
		tenantQuotaLabel); err != nil {
		return err
	}
	workers := r.Workers
	if workers <= 0 {
		workers = DefaultTenantUsageWorkers
	}
	changed := builder.WithPredicates(tenantQuotaChanged())
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(ctrlopts.Options{MaxConcurrentReconciles: workers}).
		For(&corev1beta1.TenantQuota{}, changed).
		Watches(&corev1beta1.TenantQuota{}, handler.EnqueueRequestsFromMapFunc(r.sameTenant), changed).
		Named(tenantQuotaController).
		WithLogConstructor(r.logConstructor(mgr.GetLogger())).
		Complete(r)
}
