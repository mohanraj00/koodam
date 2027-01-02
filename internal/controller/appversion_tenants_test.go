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
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/appclaim"
	"github.com/mohanraj00/koodam/internal/gateway"
)

const (
	limitsApp      = "storefront"
	limitsNS       = "tenants-a"
	limitsIssuer   = "https://issuer.example.com"
	limitsTenantA  = "tenant-a"
	limitsTenantB  = "tenant-b"
	limitsClaimKey = "tenant"
)

func limitsQuota(name, ns, tenant string, change func(*corev1beta1.TenantQuota)) corev1beta1.TenantQuota {
	q := corev1beta1.TenantQuota{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: types.UID(ns + "/" + name)},
		Spec: corev1beta1.TenantQuotaSpec{Tenant: tenant}}
	if change != nil {
		change(&q)
	}
	return q
}

func limitsRate(perSecond string, burst *int32) func(*corev1beta1.TenantQuota) {
	return func(q *corev1beta1.TenantQuota) {
		q.Spec.RateLimit = &corev1beta1.TenantRateLimit{RequestsPerSecond: resource.MustParse(perSecond), Burst: burst}
	}
}

func TestPodLimit(t *testing.T) {
	for _, tc := range []struct {
		rate            float64
		burst, replicas int32
		want            appclaim.TenantLimit
	}{
		{rate: 0, burst: 5, replicas: 2, want: appclaim.TenantLimit{}},
		{rate: 6, burst: 0, replicas: 1, want: appclaim.TenantLimit{Rate: 6, Burst: 6}},
		{rate: 6, burst: 9, replicas: 3, want: appclaim.TenantLimit{Rate: 2, Burst: 3}},
		// The burst of a pod is 1 or more, and it does not go below the part of the pod.
		{rate: 0.5, burst: 0, replicas: 4, want: appclaim.TenantLimit{Rate: 0.125, Burst: 1}},
		{rate: 5, burst: 7, replicas: 2, want: appclaim.TenantLimit{Rate: 2.5, Burst: 4}},
		// A version with 0 replicas has the limit of 1 pod.
		{rate: 3, burst: 2, replicas: 0, want: appclaim.TenantLimit{Rate: 3, Burst: 2}},
	} {
		if got := podLimit(tc.rate, tc.burst, tc.replicas); got != tc.want {
			t.Errorf("podLimit(%v, %d, %d) = %+v, want %+v", tc.rate, tc.burst, tc.replicas, got, tc.want)
		}
	}
}

func TestTenantLimitsOfVersion(t *testing.T) {
	av := &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: "v1", Namespace: limitsNS},
		Spec: corev1beta1.AppVersionSpec{AppRef: corev1beta1.AppReference{Name: limitsApp}, Replicas: new(int32(2))}}
	older := metav1.NewTime(metav1.Now().Add(-3600e9))
	quotas := []corev1beta1.TenantQuota{
		// A quota of the namespace with no App, at its limit.
		limitsQuota("a", limitsNS, limitsTenantA, func(q *corev1beta1.TenantQuota) {
			limitsRate("4", new(int32(6)))(q)
			q.Status.Conditions = []metav1.Condition{{Type: corev1beta1.TenantQuotaExceeded, Status: metav1.ConditionTrue}}
		}),
		// A quota for this App, with no limit: the tenant is known.
		limitsQuota("b", limitsNS, limitsTenantB, func(q *corev1beta1.TenantQuota) {
			q.Spec.AppRef = &corev1beta1.AppReference{Name: limitsApp}
		}),
		// Quotas for a different App or namespace and quotas in delete have no effect on this version.
		limitsQuota("c", limitsNS, "other-app", func(q *corev1beta1.TenantQuota) {
			q.Spec.AppRef = &corev1beta1.AppReference{Name: "search"}
		}),
		limitsQuota("d", "tenants-z", "other-namespace", limitsRate("1", nil)),
		limitsQuota("e", limitsNS, "in-delete", func(q *corev1beta1.TenantQuota) { q.DeletionTimestamp = &older }),
		limitsQuota("f", limitsNS, "taken", func(q *corev1beta1.TenantQuota) {
			limitsRate("1", nil)(q)
			q.CreationTimestamp = metav1.Now()
		}),
		limitsQuota("g", "tenants-z", "taken", func(q *corev1beta1.TenantQuota) {
			limitsRate("8", nil)(q)
			q.CreationTimestamp = older
			q.Status.Conditions = []metav1.Condition{{Type: corev1beta1.TenantQuotaExceeded, Status: metav1.ConditionTrue}}
		}),
		limitsQuota("h", limitsNS, "taken", func(q *corev1beta1.TenantQuota) { q.CreationTimestamp = metav1.Now() }),
	}
	claim := AppClaimCheck{Issuer: limitsIssuer, TenantClaim: limitsClaimKey,
		Tenants: AppTenantLimits{DefaultRate: 1, RefuseUnknown: true}}
	got := claim.limits(av, 2, quotas)
	want := appclaim.TenantLimits{RefuseUnknown: true, Default: &appclaim.TenantLimit{Rate: 0.5, Burst: 1},
		Tenants: map[string]appclaim.TenantLimit{
			limitsTenantA: {Rate: 2, Burst: 3, Exceeded: true},
			limitsTenantB: {},
			"taken":       {Rate: 0.5, Burst: 1},
		}}
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if string(a) != string(b) {
		t.Errorf("limits %s, want %s", a, b)
	}
	// The owner of each tenant label is the same when the list is read one time.
	owners := tenantOwners(quotas)
	for _, q := range quotas {
		id := gateway.TenantCustomerID(q.Namespace, q.Spec.Tenant)
		if owners[id] != tenantOwner(quotas, q.Namespace, q.Spec.Tenant) {
			t.Errorf("tenantOwners gives a different owner for customer %q.", id)
		}
	}
	if owners["tenants-a/taken"] != &quotas[5] || owners["tenants-z/taken"] != &quotas[6] || owners["tenants-a/in-delete"] != nil {
		t.Errorf("The owners of the customer IDs are incorrect.")
	}
	av.Namespace = "tenants-z"
	if got := claim.limits(av, 2, quotas).Tenants["taken"]; got != (appclaim.TenantLimit{Rate: 4, Burst: 4, Exceeded: true}) {
		t.Errorf("The limit of the tenant in %s is %+v.", av.Namespace, got)
	}
	// The check container accepts the file.
	if _, err := appclaim.ParseTenantLimits(a); err != nil {
		t.Errorf("the check container refuses the file: %v", err)
	}
	// With no default and no TenantQuota, the file has no tenant and no default.
	empty, _ := json.Marshal(AppClaimCheck{}.limits(av, 1, nil))
	if string(empty) != `{}` {
		t.Errorf("empty limits: %s", empty)
	}
}

// The file has the rate of each caller and the callers at their limit, in a stable order.
func TestCallerLimitsOfVersion(t *testing.T) {
	av := &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: "v1", Namespace: limitsNS},
		Spec: corev1beta1.AppVersionSpec{AppRef: corev1beta1.AppReference{Name: limitsApp}}}
	use := func(caller string, exceeded bool) corev1beta1.TenantCallerUse {
		return corev1beta1.TenantCallerUse{Caller: caller, Exceeded: exceeded}
	}
	callers := func(rate *corev1beta1.TenantRateLimit, uses ...corev1beta1.TenantCallerUse) func(*corev1beta1.TenantQuota) {
		return func(q *corev1beta1.TenantQuota) {
			q.Spec.Callers = &corev1beta1.TenantCallerLimits{RateLimit: rate}
			q.Status.Callers = uses
		}
	}
	claim := AppClaimCheck{Issuer: limitsIssuer, TenantClaim: limitsClaimKey}
	rate := &corev1beta1.TenantRateLimit{RequestsPerSecond: resource.MustParse("4"), Burst: new(int32(6))}
	a := limitsQuota("a", limitsNS, limitsTenantA, callers(rate, use("z", true), use("m", false), use("b", true)))
	b := limitsQuota("b", limitsNS, limitsTenantB, func(q *corev1beta1.TenantQuota) { q.Status.Callers = a.Status.Callers })
	got, _ := json.Marshal(claim.limits(av, 2, []corev1beta1.TenantQuota{b, a}))
	want := `{"tenants":{"tenant-a":{"callers":{"rate":2,"burst":3,"exceeded":["b","z"]}},"tenant-b":{}}}`
	if string(got) != want {
		t.Errorf("limits %s, want %s", got, want)
	}
	if _, err := appclaim.ParseTenantLimits(got); err != nil {
		t.Errorf("the check container refuses the file: %v", err)
	}

	// The labels of the callers of all the tenants have one maximum size, and the order of the
	// quotas and of the callers in a status does not change the file.
	many := make([]corev1beta1.TenantQuota, 0, 20)
	for i := range 20 {
		uses := make([]corev1beta1.TenantCallerUse, 0, maxStatusCallers)
		for j := range maxStatusCallers {
			uses = append(uses, use(fmt.Sprintf("%03d%s", j, strings.Repeat("<", 250)), true))
		}
		name := fmt.Sprintf("t-%02d", i)
		many = append(many, limitsQuota(name, limitsNS, name, callers(rate, uses...)))
	}
	first, _ := json.Marshal(claim.limits(av, 2, many))
	slices.Reverse(many)
	for i := range many {
		slices.Reverse(many[i].Status.Callers)
	}
	second, _ := json.Marshal(claim.limits(av, 2, many))
	if string(first) != string(second) {
		t.Error("The order of the quotas or of the callers changes the file.")
	}
	if len(first) < maxExceededCallers || len(first) > maxExceededCallers+4096 {
		t.Errorf("The file has %d bytes.", len(first))
	}
	if n := len(claim.limits(av, 2, many).Tenants); n != 20 {
		t.Errorf("The file has %d tenants, want 20.", n)
	}
}

// The check container gets the zone flags only if the install has a zone, and the claim headers only if
// the install has them.
func TestClaimOptionalArgs(t *testing.T) {
	const zone, zoneClaim, flag = "zone-a", "zone", "--zone"
	const claimHeaders = `[{"claim":"roles","header":"Koodam-Claim-Roles"}]`
	pod := &corev1.PodSpec{Containers: []corev1.Container{{Name: corev1beta1.AppContainerName,
		Ports: []corev1.ContainerPort{{ContainerPort: 8080}}}}}
	av := &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: "v1"},
		Spec: corev1beta1.AppVersionSpec{AppRef: corev1beta1.AppReference{Name: limitsApp}}}
	for name, tc := range map[string]struct {
		claim AppClaimCheck
		want  []string
	}{
		"no zone": {claim: AppClaimCheck{ZoneClaim: zoneClaim, RequireZoneClaim: true}},
		"zone":    {claim: AppClaimCheck{Zone: zone}, want: []string{flag, zone}},
		"claim":   {claim: AppClaimCheck{Zone: zone, ZoneClaim: zoneClaim}, want: []string{flag, zone, "--zone-claim", zoneClaim}},
		"necessary": {claim: AppClaimCheck{Zone: zone, ZoneClaim: zoneClaim, RequireZoneClaim: true},
			want: []string{flag, zone, "--zone-claim", zoneClaim, "--zone-require-claim"}},
		"claim headers": {claim: AppClaimCheck{Headers: claimHeaders}, want: []string{"--claim-headers", claimHeaders}},
	} {
		tc.claim.Issuer, tc.claim.Image = limitsIssuer, "registry.example.com/koodam:zone"
		d, err := tc.claim.deployment(av, pod, "cluster.local", "")
		if err != nil {
			t.Fatal(err)
		}
		args := d.Spec.Template.Spec.Containers[0].Args
		var got []string
		for _, a := range args {
			if strings.HasPrefix(a, flag) || a == zone || a == zoneClaim || a == "--claim-headers" || a == claimHeaders {
				got = append(got, a)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

// The check container gets the limits file only with a tenant claim.
// A caller can select each version with a weight above 0. Thus the pods of all these versions
// share the rate of a tenant, and 2 versions do not give the tenant 2 times its rate.
func TestTenantRateIsForAllTheVersionsOfTheApp(t *testing.T) {
	version := func(name, app string, replicas int32) *corev1beta1.AppVersion {
		return &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: limitsNS, UID: types.UID(name)},
			Spec: corev1beta1.AppVersionSpec{AppRef: corev1beta1.AppReference{Name: app}, Replicas: &replicas}}
	}
	weights := func(pairs map[string]int32) []corev1beta1.AppEndpointVersion {
		out := make([]corev1beta1.AppEndpointVersion, 0, len(pairs))
		for name, w := range pairs {
			out = append(out, corev1beta1.AppEndpointVersion{Name: name, Weight: &w})
		}
		return out
	}
	app := &corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: limitsApp, Namespace: limitsNS},
		Spec: corev1beta1.AppSpec{Endpoints: []corev1beta1.AppEndpoint{
			{Name: "front", Versions: weights(map[string]int32{"v1": 90, "v2": 0, "v3": 0, "v5": 10})},
			// A weight in one endpoint is sufficient.
			{Name: "back", Versions: weights(map[string]int32{"v2": 1})},
		}}}
	v1, v2 := version("v1", limitsApp, 2), version("v2", limitsApp, 3)
	// These versions get no request of the App: no weight, not in the spec, and a different App.
	v3, v4, other := version("v3", limitsApp, 5), version("v4", limitsApp, 7), version("o1", "search", 11)
	alone := version("alone", "no-app", 4)
	// A version with a weight and a complete revoke has no pods. A revoke that started has pods.
	revoked := func(status metav1.ConditionStatus) []metav1.Condition {
		return []metav1.Condition{{Type: corev1beta1.AppVersionRevoked, Status: status, Reason: "Retired"}}
	}
	v5 := version("v5", limitsApp, 9)
	v5.Status.Conditions = revoked(metav1.ConditionTrue)
	outside := version("outside", limitsApp, 1)
	outside.Namespace = "tenants-z"
	quota := limitsQuota("a", limitsNS, limitsTenantA, limitsRate("10", new(int32(20))))
	c := fake.NewClientBuilder().WithScheme(ingWorld(t).Scheme()).
		WithObjects(app, v1, v2, v3, v4, v5, other, alone, outside, &quota).Build()
	claim := AppClaimCheck{Issuer: limitsIssuer, TenantClaim: limitsClaimKey, Namespace: checkTestNS}
	pod := func(av *corev1beta1.AppVersion) appclaim.TenantLimit {
		t.Helper()
		if err := applyTenantLimits(t.Context(), c, c, claim, av, true); err != nil {
			t.Fatal(err)
		}
		cm := &corev1.ConfigMap{}
		if err := c.Get(t.Context(), types.NamespacedName{Namespace: checkTestNS, Name: claimCheckName(av)}, cm); err != nil {
			t.Fatal(err)
		}
		limits, err := appclaim.ParseTenantLimits([]byte(cm.Data[tenantsFile]))
		if err != nil {
			t.Fatal(err)
		}
		return limits.Tenants[limitsTenantA]
	}
	// The 2 versions with a weight have 5 pods together.
	want := appclaim.TenantLimit{Rate: 2, Burst: 4}
	if a, b := pod(v1), pod(v2); a != want || b != want {
		t.Errorf("The limit of a pod is %+v for v1 and %+v for v2, want %+v.", a, b, want)
	}
	if sum := 2*pod(v1).Rate + 3*pod(v2).Rate; sum != 10 {
		t.Errorf("The pods of the 2 versions permit %v requests for each second, want 10.", sum)
	}
	// A version with no weight has its pods and the pods of the versions with a weight in the sum.
	if got := pod(v3); got != (appclaim.TenantLimit{Rate: 1, Burst: 2}) {
		t.Errorf("The limit of a pod of v3 is %+v.", got)
	}
	// A version with no App has only its pods in the sum.
	if n, err := appReplicas(t.Context(), c, alone); err != nil || n != 4 {
		t.Errorf("The replicas of a version with no App are %d, %v.", n, err)
	}

	// A change of the App or of one version builds the file of each version of the App again.
	r := &TenantLimitsReconciler{Client: c}
	names := func(reqs []reconcile.Request) []string {
		out := make([]string, 0, len(reqs))
		for _, req := range reqs {
			out = append(out, req.Name)
		}
		slices.Sort(out)
		return out
	}
	siblings := []string{"v1", "v2", "v3", "v4", "v5"}
	if got := names(r.appVersions(t.Context(), app)); !slices.Equal(got, siblings) {
		t.Errorf("A change of the App gives the versions %v.", got)
	}
	if got := names(r.appVersions(t.Context(), v2)); !slices.Equal(got, siblings) {
		t.Errorf("A change of a version gives the versions %v.", got)
	}
	if got := names(r.quotaVersions(t.Context(), &quota)); !slices.Equal(got, []string{"alone", "o1", "v1", "v2", "v3", "v4", "v5"}) {
		t.Errorf("A change of a TenantQuota gives the versions %v.", got)
	}
	// Only the end of a revoke is such a change of the status.
	started, done := version("v6", limitsApp, 1), version("v6", limitsApp, 1)
	started.Status.Conditions, done.Status.Conditions = revoked(metav1.ConditionFalse), revoked(metav1.ConditionTrue)
	for name, c := range map[string]struct {
		was, is *corev1beta1.AppVersion
		want    bool
	}{
		"the revoke starts":           {v1, started, false},
		"the revoke is complete":      {started, done, true},
		"a change after the revoke":   {done, done, false},
		"a change with no revoke":     {v1, v2, false},
		"a version with no condition": {v1, done, true},
	} {
		if got := revokeCompleted(event.UpdateEvent{ObjectOld: c.was, ObjectNew: c.is}); got != c.want {
			t.Errorf("%s: revokeCompleted gives %v.", name, got)
		}
	}
}

func TestClaimTenantsVolume(t *testing.T) {
	av := &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: "v1", UID: "limits-uid"},
		Spec: corev1beta1.AppVersionSpec{AppRef: corev1beta1.AppReference{Name: limitsApp}}}
	pod := &corev1.PodSpec{Containers: []corev1.Container{{Name: corev1beta1.AppContainerName,
		Ports: []corev1.ContainerPort{{ContainerPort: 8080}}}}}
	for _, tenantClaim := range []string{"", limitsClaimKey} {
		claim := AppClaimCheck{Issuer: limitsIssuer, TenantClaim: tenantClaim, Image: "registry.example.com/koodam:tenants"}
		d, err := claim.deployment(av, pod, "cluster.local", "")
		if err != nil {
			t.Fatal(err)
		}
		tmpl := d.Spec.Template
		check := tmpl.Spec.Containers[0]
		hasArg := slices.Contains(check.Args, "--tenants-file")
		hasVolume := slices.ContainsFunc(tmpl.Spec.Volumes, func(v corev1.Volume) bool {
			return v.Name == tenantsVolume && v.ConfigMap != nil && v.ConfigMap.Name == "kd-limits-uid"
		})
		hasMount := slices.ContainsFunc(check.VolumeMounts, func(m corev1.VolumeMount) bool {
			return m.Name == tenantsVolume && m.MountPath == tenantsDir && m.ReadOnly && m.SubPath == ""
		})
		if on := tenantClaim != ""; hasArg != on || hasVolume != on || hasMount != on {
			t.Errorf("tenant claim %q: arg %v, volume %v, mount %v", tenantClaim, hasArg, hasVolume, hasMount)
		}
	}
}

var _ = Describe("Tenant limits file", func() {
	ctx := context.Background()
	claim := AppClaimCheck{Issuer: limitsIssuer, TenantClaim: limitsClaimKey}
	var ns string

	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "tl-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
		checks := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "tl-checks-"}}
		Expect(k8sClient.Create(ctx, checks)).To(Succeed())
		claim.Namespace = checks.Name
	})

	newVersion := func(name string) *corev1beta1.AppVersion {
		av := &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: corev1beta1.AppVersionSpec{AppRef: corev1beta1.AppReference{Name: limitsApp},
				Template: corev1beta1.AppVersionTemplate{PodTemplate: corev1beta1.PodTemplate{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: corev1beta1.AppContainerName, Image: "registry.example.com/app:t",
						Ports: []corev1.ContainerPort{{Name: jobIngWebPort, ContainerPort: 8080}},
						ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
							TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8080)}}}}}}}}}}
		Expect(k8sClient.Create(ctx, av)).To(Succeed())
		return av
	}
	file := func(av *corev1beta1.AppVersion) appclaim.TenantLimits {
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: claim.Namespace, Name: claimCheckName(av)}, cm)).To(Succeed())
		Expect(cm.Labels).To(HaveKeyWithValue(claimUIDLabel, string(av.UID)))
		limits, err := appclaim.ParseTenantLimits([]byte(cm.Data[tenantsFile]))
		Expect(err).NotTo(HaveOccurred())
		return *limits
	}

	It("writes the file of a version and changes it with the TenantQuota", func() {
		r := &TenantLimitsReconciler{Client: k8sClient, APIReader: k8sClient, Claim: claim}
		av := newVersion("tl-v1")
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(av)}
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		// Only the AppVersion controller makes the ConfigMap. Thus this controller makes none after
		// the revoke deleted it.
		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: claim.Namespace, Name: claimCheckName(av)}, &corev1.ConfigMap{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(applyTenantLimits(ctx, k8sClient, k8sClient, claim, av, true)).To(Succeed())
		Expect(file(av).Tenants).To(BeEmpty())
		q := &corev1beta1.TenantQuota{ObjectMeta: metav1.ObjectMeta{Name: "tl-q", Namespace: ns},
			Spec: corev1beta1.TenantQuotaSpec{Tenant: "tl-" + ns}}
		limitsRate("2", nil)(q)
		Expect(k8sClient.Create(ctx, q)).To(Succeed())
		Expect(r.quotaVersions(ctx, q)).To(ContainElement(req))
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(file(av).Tenants).To(Equal(map[string]appclaim.TenantLimit{q.Spec.Tenant: {Rate: 2, Burst: 2}}))

		// The mark of the controller goes into the file.
		q.Status.Conditions = []metav1.Condition{{Type: corev1beta1.TenantQuotaExceeded, Status: metav1.ConditionTrue,
			Reason: corev1beta1.ReasonTenantQuotaExceeded, LastTransitionTime: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, q)).To(Succeed())
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(file(av).Tenants[q.Spec.Tenant].Exceeded).To(BeTrue())

		// A reconcile with no change does not write the ConfigMap.
		cm := &corev1.ConfigMap{}
		key := types.NamespacedName{Namespace: claim.Namespace, Name: claimCheckName(av)}
		Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
		version := cm.ResourceVersion
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
		Expect(cm.ResourceVersion).To(Equal(version))
	})

	It("does not change a ConfigMap that is not from the version, and writes no file with no tenant claim", func() {
		av := newVersion("tl-v2")
		foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: claimCheckName(av), Namespace: claim.Namespace},
			Data: map[string]string{tenantsFile: "user data"}}
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		Expect(applyTenantLimits(ctx, k8sClient, k8sClient, claim, av, true)).To(MatchError(errNotOwned))
		r := &TenantLimitsReconciler{Client: k8sClient, APIReader: k8sClient, Claim: claim}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(av)})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(foreign), foreign)).To(Succeed())
		Expect(foreign.Data[tenantsFile]).To(Equal("user data"))

		other := newVersion("tl-v3")
		Expect(applyTenantLimits(ctx, k8sClient, k8sClient,
			AppClaimCheck{Issuer: limitsIssuer, Namespace: claim.Namespace}, other, true)).To(Succeed())
		err = k8sClient.Get(ctx, types.NamespacedName{Namespace: claim.Namespace, Name: claimCheckName(other)}, &corev1.ConfigMap{})
		Expect(client.IgnoreNotFound(err)).To(Succeed())
		Expect(err).To(HaveOccurred())
	})
})
