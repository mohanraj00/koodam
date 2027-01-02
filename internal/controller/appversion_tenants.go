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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/appclaim"
	"github.com/mohanraj00/koodam/internal/gateway"
)

const (
	// tenantsVolume is the name of the volume with the limits file in a check pod.
	tenantsVolume = "koodam-tenants"
	// tenantsDir has the limits file in the check container.
	tenantsDir = "/etc/koodam-tenants"
	// tenantsFile is the key of the limits file in the ConfigMap.
	tenantsFile = "tenants.json"
	// maxExceededCallers is the largest size of the labels of the callers at their limit in one
	// limits file, in bytes of JSON. A ConfigMap has 1 MiB at most, and the limits of the tenants
	// must always have space.
	maxExceededCallers = 256 << 10
)

// AppTenantLimits is the configuration of the install for a tenant label with no TenantQuota.
type AppTenantLimits struct {
	// DefaultRate is the rate limit of such a tenant, in requests for each second. 0 gives no
	// rate limit.
	DefaultRate float64
	// DefaultBurst is the burst of such a tenant. If it is 0, it is the rate, with a minimum of 1.
	DefaultBurst int32
	// RefuseUnknown refuses such a tenant with the reason UnknownTenant.
	RefuseUnknown bool
}

// tenantsEnabled tells if the check container reads a limits file. The check has a tenant label
// only with a tenant claim.
func (c AppClaimCheck) tenantsEnabled() bool { return c.enabled() && c.TenantClaim != "" }

// limitsEnabled tells if the check of a version reads a limits file. An anonymous App has its own
// limit in the file, also with no tenant claim.
func (c AppClaimCheck) limitsEnabled(av *corev1beta1.AppVersion) bool {
	_, anonymous := c.anonymous(av)
	return c.tenantsEnabled() || (c.enabled() && anonymous)
}

// podLimit gives back the limit of one pod: the rate and the burst divided by the replicas. Thus
// the pods of an App permit the rate of the tenant together. The burst of a pod is 1 or more,
// so the sum of the bursts can be more than the burst of the tenant.
func podLimit(rate float64, burst, replicas int32) appclaim.TenantLimit {
	if rate <= 0 {
		return appclaim.TenantLimit{}
	}
	if burst <= 0 {
		burst = int32(math.Min(math.Max(1, math.Ceil(rate)), math.MaxInt32))
	}
	n := float64(max(replicas, 1))
	return appclaim.TenantLimit{Rate: rate / n, Burst: int(math.Max(1, math.Ceil(float64(burst)/n)))}
}

// tenantOwners returns the owner of each customer ID in one pass. It must agree with tenantOwner.
func tenantOwners(all []corev1beta1.TenantQuota) map[string]*corev1beta1.TenantQuota {
	owners := make(map[string]*corev1beta1.TenantQuota, len(all))
	for i := range all {
		q := &all[i]
		if !q.DeletionTimestamp.IsZero() {
			continue
		}
		id := gateway.TenantCustomerID(q.Namespace, q.Spec.Tenant)
		if owner := owners[id]; owner == nil || tenantQuotaOrder(q, owner) < 0 {
			owners[id] = q
		}
	}
	return owners
}

// maxCheckReplicas is the largest number of check pods of a version. The check pods of all the
// Apps are in one namespace, so the ResourceQuota of the namespace of the App does not count them.
// Without this maximum, the owner of one version could ask for an unlimited number of them.
const maxCheckReplicas = 10

// maxNamespaceCheckReplicas is the largest number of check pods of all the versions of one
// namespace. The number of versions has no limit, so the maximum of a version is not sufficient.
const maxNamespaceCheckReplicas = 100

// checkReplicas gives back the number of check pods of a version. The rate of a tenant is divided
// by this number.
func checkReplicas(av *corev1beta1.AppVersion) int32 {
	return min(versionReplicas(av), maxCheckReplicas)
}

// versionReplicas gives back the number of pods of a version. For a version with a scale, it is
// the maximum. Thus the pods of a tenant never get more than its rate together.
func versionReplicas(av *corev1beta1.AppVersion) int32 {
	if av.Spec.Scale != nil {
		return av.Spec.Scale.MaxReplicas
	}
	if av.Spec.Replicas != nil {
		return *av.Spec.Replicas
	}
	return 1
}

// appReplicas gives back the number of check pods that share the rate of a tenant with those of a
// version: the check pods of the version, and of each other version of its App with a weight above
// 0 in the spec of an endpoint and no complete revoke. A caller can select each such version with the header
// Koodam-App-Version. With a rate for each version, a tenant gets the rate one time for each
// version. If the replicas are not in proportion to the weights, a tenant gets less than its
// rate.
func appReplicas(ctx context.Context, c client.Client, av *corev1beta1.AppVersion) (int32, error) {
	total := int64(checkReplicas(av))
	app := &corev1beta1.App{}
	err := c.Get(ctx, types.NamespacedName{Namespace: av.Namespace, Name: av.Spec.AppRef.Name}, app)
	if apierrors.IsNotFound(err) {
		return int32(total), nil
	}
	if err != nil {
		return 0, err
	}
	weighted := map[string]bool{}
	for _, e := range app.Spec.Endpoints {
		for _, v := range e.Versions {
			if v.Weight != nil && *v.Weight > 0 {
				weighted[v.Name] = true
			}
		}
	}
	list := &corev1beta1.AppVersionList{}
	if err := c.List(ctx, list, client.InNamespace(av.Namespace)); err != nil {
		return 0, err
	}
	for i := range list.Items {
		v := &list.Items[i]
		if v.Name == av.Name || v.Spec.AppRef.Name != app.Name || !weighted[v.Name] {
			continue
		}
		// A version in delete has pods until they stop, so it is in the sum. After a complete
		// revoke, a version has no pods, and it can stay in the spec of the App with its weight.
		if !revokeComplete(v) {
			total += int64(checkReplicas(v))
		}
	}
	return int32(min(total, math.MaxInt32)), nil
}

// revokeComplete tells if the controller blocked the key of a version and deleted its Deployment.
func revokeComplete(av *corev1beta1.AppVersion) bool {
	return meta.IsStatusConditionTrue(av.Status.Conditions, corev1beta1.AppVersionRevoked)
}

// revokeCompleted tells if an update completed the revoke of a version. The pods of the other
// versions of the App then share the rate of a tenant without the pods of this version.
func revokeCompleted(e event.UpdateEvent) bool {
	was, ok := e.ObjectOld.(*corev1beta1.AppVersion)
	is, ok2 := e.ObjectNew.(*corev1beta1.AppVersion)
	return ok && ok2 && !revokeComplete(was) && revokeComplete(is)
}

// limits returns the limits file of a version. It uses the owner of each tenant label in the
// namespace if the owner applies to the App. The pods counted by appReplicas share the rate.
func (c AppClaimCheck) limits(av *corev1beta1.AppVersion, replicas int32,
	quotas []corev1beta1.TenantQuota) appclaim.TenantLimits {
	out := appclaim.TenantLimits{RefuseUnknown: c.Tenants.RefuseUnknown, Tenants: map[string]appclaim.TenantLimit{}}
	if c.Tenants.DefaultRate > 0 {
		out.Default = new(podLimit(c.Tenants.DefaultRate, c.Tenants.DefaultBurst, replicas))
	}
	// The limits of the tenants stay in the file: an old pod with the claim check reads it until the
	// new pods are ready.
	if a, ok := c.anonymous(av); ok {
		burst := int32(0)
		if a.Burst != nil {
			burst = *a.Burst
		}
		out.App = new(podLimit(a.RequestsPerSecond, burst, replicas))
	}
	owners := tenantOwners(quotas)
	space := maxExceededCallers
	for _, i := range tenantOrder(quotas) {
		q := &quotas[i]
		if q.Namespace != av.Namespace || (q.Spec.AppRef != nil && q.Spec.AppRef.Name != av.Spec.AppRef.Name) {
			continue
		}
		if owners[gateway.TenantCustomerID(q.Namespace, q.Spec.Tenant)] != q {
			continue
		}
		var limit appclaim.TenantLimit
		if rl := q.Spec.RateLimit; rl != nil {
			limit = quotaLimit(rl, replicas)
		}
		limit.Exceeded = meta.IsStatusConditionTrue(q.Status.Conditions, corev1beta1.TenantQuotaExceeded)
		if q.Spec.Callers != nil {
			limit.Callers, space = callerLimits(q, replicas, space)
		}
		out.Tenants[q.Spec.Tenant] = limit
	}
	return out
}

// tenantOrder gives the index of each quota in the order of the tenant labels. The cache gives a
// list in no order. Thus the same quotas always give the same file.
func tenantOrder(quotas []corev1beta1.TenantQuota) []int {
	order := make([]int, len(quotas))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Compare(quotas[a].Spec.Tenant, quotas[b].Spec.Tenant)
	})
	return order
}

// callerLimits gives back the limits of each caller of a tenant in one pod, and the space that
// stays for the callers of the other tenants. With no space, a caller at its limit is not in the
// file. The gateway then refuses its model calls, and the claim check does not refuse its requests.
func callerLimits(q *corev1beta1.TenantQuota, replicas int32, space int) (*appclaim.CallerLimits, int) {
	out := &appclaim.CallerLimits{}
	if rl := q.Spec.Callers.RateLimit; rl != nil {
		pod := quotaLimit(rl, replicas)
		out.Rate, out.Burst = pod.Rate, pod.Burst
	}
	exceeded := make([]string, 0, len(q.Status.Callers))
	for _, c := range q.Status.Callers {
		if c.Exceeded {
			exceeded = append(exceeded, c.Caller)
		}
	}
	// The status has the order of the spend. A change of this order must not change the file, also
	// when the space is not sufficient for all the callers.
	slices.Sort(exceeded)
	for _, caller := range exceeded {
		// The label in the file has JSON escapes, a comma and the quotes.
		text, _ := json.Marshal(caller)
		if space < len(text)+1 {
			break
		}
		space -= len(text) + 1
		out.Exceeded = append(out.Exceeded, caller)
	}
	return out, space
}

// quotaLimit gives back a rate limit of a quota for one pod.
func quotaLimit(rl *corev1beta1.TenantRateLimit, replicas int32) appclaim.TenantLimit {
	burst := int32(0)
	if rl.Burst != nil {
		burst = *rl.Burst
	}
	return podLimit(rl.RequestsPerSecond.AsApproximateFloat64(), burst, replicas)
}

// applyTenantLimits writes the ConfigMap with the limits file of a version in the namespace of
// the check pods. The kubelet updates the file in the pods, and the check container reads it again.
// It gives back errNotOwned if a ConfigMap with the name is not from the version. Only the
// AppVersion controller sets create: it also deletes the ConfigMap in the revoke, and no owner
// reference deletes a ConfigMap that a different controller makes after that.
func applyTenantLimits(ctx context.Context, c client.Client, reader client.Reader, claim AppClaimCheck,
	av *corev1beta1.AppVersion, create bool) error {
	if !claim.limitsEnabled(av) {
		return nil
	}
	list := &corev1beta1.TenantQuotaList{}
	if err := c.List(ctx, list, client.InNamespace(av.Namespace)); err != nil {
		return err
	}
	replicas, err := appReplicas(ctx, c, av)
	if err != nil {
		return err
	}
	data, err := json.Marshal(claim.limits(av, replicas, list.Items))
	if err != nil {
		return err
	}
	want := &corev1.ConfigMap{ObjectMeta: claim.objectMeta(av), Data: map[string]string{tenantsFile: string(data)}}
	// The cache of the manager has only the ConfigMaps of the Workspaces.
	have := &corev1.ConfigMap{}
	found, err := claim.getCheck(ctx, reader, av, have)
	switch {
	case err != nil:
		return err
	case !found && !create:
		return nil
	case !found:
		return c.Create(ctx, want)
	case have.Data[tenantsFile] == want.Data[tenantsFile] && len(have.Data) == 1:
		return nil
	}
	have.Data = want.Data
	return c.Update(ctx, have)
}

// TenantLimitsReconciler keeps the limits file of each AppVersion equal to the TenantQuotas. It
// is a separate controller, because a change of a TenantQuota must not start the key work of the
// AppVersion controller. The base role has the ConfigMap grants that it uses.
type TenantLimitsReconciler struct {
	client.Client
	// APIReader reads the ConfigMap directly, not from the cache.
	APIReader client.Reader
	// Claim is the signed claim check at the ingress of each App.
	Claim AppClaimCheck
}

// Reconcile writes the limits file of one AppVersion.
func (r *TenantLimitsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	av := &corev1beta1.AppVersion{}
	if err := r.Get(ctx, req.NamespacedName, av); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !av.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	err := applyTenantLimits(ctx, r.Client, r.APIReader, r.Claim, av, false)
	if errors.Is(err, errNotOwned) {
		// The AppVersion controller shows this state in the condition Provisioned.
		logf.FromContext(ctx).Info("A ConfigMap with the name of the tenant limits is not from the AppVersion")
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, err
}

// quotaVersions returns the AppVersions in the namespace of a TenantQuota that changed.
func (r *TenantLimitsReconciler) quotaVersions(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.versions(ctx, obj.GetNamespace(), "")
}

// appVersions gives each AppVersion of an App after a change of the App or of one of its
// versions. The weights of the App and the replicas of each version decide the rate of a pod.
func (r *TenantLimitsReconciler) appVersions(ctx context.Context, obj client.Object) []reconcile.Request {
	switch o := obj.(type) {
	case *corev1beta1.App:
		return r.versions(ctx, o.Namespace, o.Name)
	case *corev1beta1.AppVersion:
		return r.versions(ctx, o.Namespace, o.Spec.AppRef.Name)
	}
	return nil
}

// versions returns the AppVersions of an App in a namespace. With no App, it returns all
// AppVersions in the namespace.
func (r *TenantLimitsReconciler) versions(ctx context.Context, namespace, app string) []reconcile.Request {
	list := &corev1beta1.AppVersionList{}
	if err := r.List(ctx, list, client.InNamespace(namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list the AppVersions for the tenant limits")
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		if app == "" || list.Items[i].Spec.AppRef.Name == app {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
		}
	}
	return reqs
}

// SetupWithManager sets up the controller with the Manager.
func (r *TenantLimitsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1beta1.AppVersion{}).
		Watches(&corev1beta1.TenantQuota{}, handler.EnqueueRequestsFromMapFunc(r.quotaVersions)).
		// Only a change of the spec changes the weights of an App or the replicas of a version.
		Watches(&corev1beta1.App{}, handler.EnqueueRequestsFromMapFunc(r.appVersions),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// The end of a revoke is a change of the status.
		Watches(&corev1beta1.AppVersion{}, handler.EnqueueRequestsFromMapFunc(r.appVersions),
			builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{},
				predicate.Funcs{UpdateFunc: revokeCompleted}))).
		Named("tenantlimits").
		Complete(r)
}
