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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/gateway"
)

// The calls that wsGateway records.
const (
	opCreate = "create"
	opRenew  = "renew"
	opBlock  = "block"
	opUsage  = "usage"
	opModels = "models"
)

// wsGateway is a fake gateway for the Workspace tests. atBlock runs at each BlockKey, before
// the block, so a test can see the objects at the time of the block.
type wsGateway struct {
	mu       sync.Mutex
	keys     map[string]bool
	specs    []gateway.KeySpec
	order    []string
	blockErr error
	renewErr error
	atBlock  func()
}

func (g *wsGateway) CreateKey(_ context.Context, s gateway.KeySpec) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.keys[gateway.HashKey(s.Value)] = true
	g.specs = append(g.specs, s)
	g.order = append(g.order, opCreate)
	return nil
}

func (g *wsGateway) RenewKey(_ context.Context, s gateway.KeySpec) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.renewErr != nil {
		return g.renewErr
	}
	if !g.keys[gateway.HashKey(s.Value)] {
		return gateway.ErrKeyNotFound
	}
	g.specs = append(g.specs, s)
	g.order = append(g.order, opRenew)
	return nil
}

func (g *wsGateway) SetKeyModels(context.Context, string, []string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.order = append(g.order, opModels)
	return nil
}

// KeyModels gives the models of the last create or renew of the key.
func (g *wsGateway) KeyModels(_ context.Context, key string) ([]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, s := range slices.Backward(g.specs) {
		if s.Value == key {
			return specModels(s), nil
		}
	}
	return nil, gateway.ErrKeyNotFound
}

func (g *wsGateway) BlockKey(context.Context, string) error {
	if g.atBlock != nil {
		g.atBlock()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.order = append(g.order, opBlock)
	return g.blockErr
}

func (g *wsGateway) Usage(context.Context, string) (gateway.Usage, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.order = append(g.order, opUsage)
	return gateway.Usage{Spend: 0.5, Calls: 2, InputTokens: 10, OutputTokens: 5}, nil
}

var _ = Describe("Workspace gateway key", func() {
	const ns = "default"
	const ttl = 2 * time.Hour
	var (
		ctx  context.Context
		logs *bytes.Buffer
		gw   *wsGateway
		rec  *WorkspaceReconciler
		now  time.Time
		name string
		n    int
	)
	nn := func(s string) types.NamespacedName { return types.NamespacedName{Namespace: ns, Name: s} }
	// restart makes a new reconciler with no renew times in memory, as after a controller restart.
	restart := func() {
		rec = &WorkspaceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), APIReader: k8sClient,
			Image: "img:test", Gateway: gw, GatewayURL: testGatewayURL, KeyTTL: ttl,
			Now: func() time.Time { return now }}
	}
	reconcileOnce := func() (ctrl.Result, error) {
		return rec.Reconcile(ctx, reconcile.Request{NamespacedName: nn(name)})
	}
	mustReconcile := func() ctrl.Result {
		res, err := reconcileOnce()
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	workspace := func() *corev1beta1.Workspace {
		ws := &corev1beta1.Workspace{}
		Expect(k8sClient.Get(ctx, nn(name), ws)).To(Succeed())
		return ws
	}
	edit := func(f func(*corev1beta1.Workspace)) {
		ws := workspace()
		f(ws)
		Expect(k8sClient.Update(ctx, ws)).To(Succeed())
	}
	secretKey := func() string {
		s := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, nn(name+"-gateway"), s)).To(Succeed())
		return string(s.Data[keyField])
	}
	secretGone := func() bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, nn(name+"-gateway"), &corev1.Secret{}))
	}
	replicas := func() int32 {
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		return *sts.Spec.Replicas
	}

	BeforeEach(func() {
		n++
		name = fmt.Sprintf("wsgw-%d", n)
		logs = &bytes.Buffer{}
		ctx = logr.NewContext(context.Background(), funcr.New(func(p, a string) {
			logs.WriteString(p + " " + a + "\n")
		}, funcr.Options{Verbosity: 1}))
		gw = &wsGateway{keys: map[string]bool{}}
		now = time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC)
		restart()
		ws := &corev1beta1.Workspace{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: corev1beta1.WorkspaceSpec{Storage: resource.MustParse("1Gi"),
				Gateway: &corev1beta1.WorkspaceGateway{Model: testGatewayModel, BudgetPerDay: resource.MustParse("5")}},
		}
		Expect(k8sClient.Create(ctx, ws)).To(Succeed())
		DeferCleanup(func() {
			bg := context.Background()
			w := &corev1beta1.Workspace{}
			if k8sClient.Get(bg, nn(name), w) == nil && controllerutil.RemoveFinalizer(w, workspaceFinalizer) {
				Expect(k8sClient.Update(bg, w)).To(Succeed())
			}
			om := func(s string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: s, Namespace: ns} }
			for _, o := range []client.Object{&corev1beta1.Workspace{ObjectMeta: om(name)},
				&corev1.Secret{ObjectMeta: om(name + "-gateway")}, &corev1.Secret{ObjectMeta: om(name + "-ssh-host")},
				&corev1.ConfigMap{ObjectMeta: om(name + "-ssh")}, &appsv1.StatefulSet{ObjectMeta: om(name)}} {
				Expect(client.IgnoreNotFound(k8sClient.Delete(bg, o))).To(Succeed())
			}
		})
	})

	It("makes the key, mounts its Secret and writes only the alias and the hash", func() {
		res := mustReconcile()
		Expect(res.RequeueAfter).To(Equal(ttl / 4))
		ws := workspace()
		key := secretKey()
		Expect(key).To(HavePrefix("sk-kd-"))
		Expect(controllerutil.ContainsFinalizer(ws, workspaceFinalizer)).To(BeTrue())
		Expect(ws.Status.KeyHash).To(Equal(gateway.HashKey(key)))
		Expect(ws.Status.KeyAlias).To(Equal("ws-default-" + name + "-" + ws.Status.KeyHash[:8]))
		Expect(meta.IsStatusConditionTrue(ws.Status.Conditions, condGatewayKey)).To(BeTrue())
		Expect(ws.Status.HostKey).To(HavePrefix("ssh-ed25519 "))

		s := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, nn(name+"-gateway"), s)).To(Succeed())
		Expect(metav1.IsControlledBy(s, ws)).To(BeTrue())
		Expect(s.Immutable).To(HaveValue(BeTrue()))
		Expect(string(s.Data["ANTHROPIC_BASE_URL"])).To(Equal("http://gw.test:4000"))
		Expect(string(s.Data[modelField])).To(Equal(testGatewayModel))

		Expect(gw.order).To(Equal([]string{opCreate}))
		sp := gw.specs[0]
		Expect(sp.Alias).To(Equal(ws.Status.KeyAlias))
		Expect(sp.Budget).To(Equal(5.0))
		Expect(sp.BudgetPeriod).To(Equal(24 * time.Hour))
		Expect(sp.TTL).To(Equal(ttl))

		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(
			corev1.VolumeMount{Name: "gateway", MountPath: "/etc/koodam/gateway", ReadOnly: true}))
		Expect(sts.Spec.Template.Spec.Volumes).To(ContainElement(HaveField("Secret.SecretName", name+"-gateway")))

		status, err := json.Marshal(ws.Status)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(status)).NotTo(ContainSubstring(key))
		Expect(logs.String()).NotTo(ContainSubstring(key))
	})

	It("renews the key after TTL/4 and one time after a restart, and makes no new key", func() {
		mustReconcile()
		key := secretKey()
		now = now.Add(ttl / 8)
		res := mustReconcile()
		Expect(res.RequeueAfter).To(Equal(ttl / 8))
		Expect(gw.order).To(Equal([]string{opCreate}))

		now = now.Add(ttl / 8)
		res = mustReconcile()
		Expect(res.RequeueAfter).To(Equal(ttl / 4))
		Expect(gw.order).To(Equal([]string{opCreate, opRenew}))
		Expect(gw.specs[1].Value).To(Equal(key))
		Expect(gw.specs[1].TTL).To(Equal(ttl))

		restart()
		mustReconcile()
		mustReconcile()
		Expect(gw.order).To(Equal([]string{opCreate, opRenew, opRenew}))
	})

	It("applies the pod when the renew fails, and tries again", func() {
		mustReconcile()
		now = now.Add(ttl / 4)
		gw.renewErr = errors.New("gateway down")
		edit(func(ws *corev1beta1.Workspace) { ws.Spec.Image = "img:new" })
		_, err := reconcileOnce()
		Expect(err).To(MatchError(errRenewFailed))
		c := meta.FindStatusCondition(workspace().Status.Conditions, condGatewayKey)
		Expect(c.Reason).To(Equal(reasonRenewFailed))
		Expect(c.Message).NotTo(ContainSubstring(secretKey()))
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("img:new"))

		gw.renewErr = nil
		mustReconcile()
		Expect(meta.IsStatusConditionTrue(workspace().Status.Conditions, condGatewayKey)).To(BeTrue())
		Expect(gw.order).To(Equal([]string{opCreate, opRenew}))
	})

	It("blocks the key before it scales to 0 on suspend, and makes a new key on resume", func() {
		mustReconcile()
		old := secretKey()
		var replicasAtBlock int32
		var secretAtBlock bool
		gw.atBlock = func() { replicasAtBlock, secretAtBlock = replicas(), !secretGone() }
		edit(func(ws *corev1beta1.Workspace) { ws.Spec.Suspend = true })
		res := mustReconcile()

		Expect(res.RequeueAfter).To(BeZero())
		Expect(replicasAtBlock).To(Equal(int32(1)))
		Expect(secretAtBlock).To(BeTrue())
		Expect(replicas()).To(Equal(int32(0)))
		Expect(secretGone()).To(BeTrue())
		Expect(gw.order).To(Equal([]string{opCreate, opBlock, opUsage}))
		ws := workspace()
		Expect(ws.Status.KeyHash).To(BeEmpty())
		Expect(ws.Status.KeyAlias).To(BeEmpty())
		Expect(ws.Status.Usage).To(Equal(&corev1beta1.WorkspaceUsage{Spend: "0.5", Calls: 2, InputTokens: 10,
			OutputTokens: 5, Source: corev1beta1.UsageFromGateway}))
		Expect(meta.FindStatusCondition(ws.Status.Conditions, condGatewayKey).Reason).To(Equal("Revoked"))
		Expect(controllerutil.ContainsFinalizer(ws, workspaceFinalizer)).To(BeTrue())

		edit(func(ws *corev1beta1.Workspace) { ws.Spec.Suspend = false })
		mustReconcile()
		Expect(secretKey()).NotTo(Equal(old))
		Expect(workspace().Status.KeyHash).To(Equal(gateway.HashKey(secretKey())))
		Expect(replicas()).To(Equal(int32(1)))
	})

	It("keeps the finalizer on a gateway error at delete, and blocks before the Secret goes", func() {
		mustReconcile()
		gw.blockErr = errors.New("gateway down")
		Expect(k8sClient.Delete(ctx, workspace())).To(Succeed())
		_, err := reconcileOnce()
		Expect(err).To(HaveOccurred())
		ws := workspace()
		Expect(controllerutil.ContainsFinalizer(ws, workspaceFinalizer)).To(BeTrue())
		Expect(meta.FindStatusCondition(ws.Status.Conditions, condGatewayKey).Reason).To(Equal(reasonRevoking))
		Expect(secretGone()).To(BeFalse())

		gw.blockErr = nil
		var secretAtBlock bool
		gw.atBlock = func() { secretAtBlock = !secretGone() }
		mustReconcile()
		Expect(secretAtBlock).To(BeTrue())
		Expect(secretGone()).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, nn(name), &corev1beta1.Workspace{}))).To(BeTrue())
	})

	It("mounts the TestKey slot only with the opt-in, and waits for each TestKey revoke", func() {
		mustReconcile()
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Volumes).NotTo(ContainElement(HaveField("Name", "test-gateway")))

		edit(func(ws *corev1beta1.Workspace) {
			ws.Spec.TestKeys = &corev1beta1.WorkspaceTestKeys{MaxBudget: resource.MustParse("1"),
				MaxTTL: metav1.Duration{Duration: time.Hour}}
		})
		mustReconcile()
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		pod := sts.Spec.Template.Spec
		Expect(pod.Volumes).To(ContainElement(corev1.Volume{Name: "test-gateway", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: "kt-" + name + "-testkey", Optional: new(true),
				DefaultMode: new(int32(0o440)), Items: []corev1.KeyToPath{{Key: testKeyValueField, Path: "key"},
					{Key: testKeyAliasField, Path: "alias"}, {Key: testKeyURLField, Path: "base-url"},
					{Key: testKeyModelField, Path: testKeyModelField},
					{Key: testKeyModelsField, Path: testKeyModelsField}}}}}))
		Expect(pod.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "test-gateway",
			MountPath: "/etc/koodam/test-gateway", ReadOnly: true}))

		edit(func(ws *corev1beta1.Workspace) { ws.Spec.TestKeys = nil })
		mustReconcile()
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Volumes).NotTo(ContainElement(HaveField("Name", "test-gateway")),
			"the opt-out removes the slot volume")
		Expect(sts.Spec.Template.Spec.Containers[0].VolumeMounts).NotTo(
			ContainElement(HaveField("Name", "test-gateway")), "the opt-out removes the slot mount")
		edit(func(ws *corev1beta1.Workspace) {
			ws.Spec.TestKeys = &corev1beta1.WorkspaceTestKeys{MaxBudget: resource.MustParse("1"),
				MaxTTL: metav1.Duration{Duration: time.Hour}}
		})
		mustReconcile()

		ws := workspace()
		tk := &corev1beta1.TestKey{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-tk", Namespace: ns},
			Spec: corev1beta1.TestKeySpec{WorkspaceRef: corev1beta1.TestKeyWorkspaceRef{Name: name, UID: ws.UID},
				TestRunID: "teardown", Budget: resource.MustParse("0.5"), TTL: metav1.Duration{Duration: time.Hour}},
		}
		Expect(k8sClient.Create(ctx, tk)).To(Succeed())
		DeferCleanup(k8sClient.Delete, context.Background(), tk)
		tk.Status.KeyHash = gateway.HashKey("sk-kd-teardown")
		Expect(k8sClient.Status().Update(ctx, tk)).To(Succeed())

		Expect(k8sClient.Delete(ctx, ws)).To(Succeed())
		_, err := reconcileOnce()
		Expect(err).To(MatchError(errTestKeysPending))
		Expect(gw.order).To(ContainElement(opBlock), "the Workspace key is blocked first")
		Expect(controllerutil.ContainsFinalizer(workspace(), workspaceFinalizer)).To(BeTrue())

		tk.Status.RevokedAt = &metav1.Time{Time: now}
		Expect(k8sClient.Status().Update(ctx, tk)).To(Succeed())
		mustReconcile()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, nn(name), &corev1beta1.Workspace{}))).To(BeTrue())
	})

	It("stops the pod only after the gateway blocks each TestKey key", func() {
		edit(func(ws *corev1beta1.Workspace) {
			ws.Spec.TestKeys = &corev1beta1.WorkspaceTestKeys{MaxBudget: resource.MustParse("1"),
				MaxTTL: metav1.Duration{Duration: time.Hour}}
		})
		mustReconcile()
		ws := workspace()
		tk := &corev1beta1.TestKey{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-tk", Namespace: ns},
			Spec: corev1beta1.TestKeySpec{WorkspaceRef: corev1beta1.TestKeyWorkspaceRef{Name: name, UID: ws.UID},
				TestRunID: "suspend", Budget: resource.MustParse("0.5"), TTL: metav1.Duration{Duration: time.Hour}},
		}
		Expect(k8sClient.Create(ctx, tk)).To(Succeed())
		DeferCleanup(k8sClient.Delete, context.Background(), tk)
		tk.Status.KeyHash = gateway.HashKey("sk-kd-suspend")
		meta.SetStatusCondition(&tk.Status.Conditions, metav1.Condition{Type: condActive,
			Status: metav1.ConditionFalse, Reason: reasonTKRevoking, Message: "The revoke started."})
		Expect(k8sClient.Status().Update(ctx, tk)).To(Succeed())

		edit(func(ws *corev1beta1.Workspace) { ws.Spec.Suspend = true })
		mustReconcile()
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		Expect(*sts.Spec.Replicas).To(Equal(int32(1)), "the pod stays while the TestKey key is not blocked")
		Expect(meta.FindStatusCondition(workspace().Status.Conditions, condReady).Reason).To(Equal("TestKeysBlocking"))

		meta.SetStatusCondition(&tk.Status.Conditions, metav1.Condition{Type: condActive,
			Status: metav1.ConditionFalse, Reason: reasonTKBlocked, Message: "The gateway blocked the key."})
		Expect(k8sClient.Status().Update(ctx, tk)).To(Succeed())
		mustReconcile()
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		Expect(*sts.Spec.Replicas).To(Equal(int32(0)))
		Expect(workspace().Status.Phase).To(Equal(corev1beta1.WorkspaceSuspended))
	})

	It("shows a pending status, not an error, while a gateway removal waits for a TestKey revoke", func() {
		mustReconcile()
		ws := workspace()
		tk := &corev1beta1.TestKey{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-tk", Namespace: ns},
			Spec: corev1beta1.TestKeySpec{WorkspaceRef: corev1beta1.TestKeyWorkspaceRef{Name: name, UID: ws.UID},
				TestRunID: "gateway-off", Budget: resource.MustParse("0.5"), TTL: metav1.Duration{Duration: time.Hour}},
		}
		Expect(k8sClient.Create(ctx, tk)).To(Succeed())
		DeferCleanup(k8sClient.Delete, context.Background(), tk)
		tk.Status.KeyHash = gateway.HashKey("sk-kd-gateway-off")
		Expect(k8sClient.Status().Update(ctx, tk)).To(Succeed())

		edit(func(ws *corev1beta1.Workspace) { ws.Spec.Gateway = nil })
		mustReconcile()
		ready := meta.FindStatusCondition(workspace().Status.Conditions, condReady)
		Expect(ready.Reason).To(Equal("TestKeysRevoking"))
		Expect(controllerutil.ContainsFinalizer(workspace(), workspaceFinalizer)).To(BeTrue())
	})

	It("blocks the key, deletes the Secret and removes the mount when spec.gateway is removed", func() {
		rec.Egress = testEgress
		mustReconcile()
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		Expect(sts.Spec.Template.Annotations).To(HaveKey(gatewayURLAnnotation))
		edit(func(ws *corev1beta1.Workspace) { ws.Spec.Gateway = nil })
		mustReconcile()
		Expect(gw.order).To(Equal([]string{opCreate, opBlock, opUsage}))
		Expect(secretGone()).To(BeTrue())
		ws := workspace()
		Expect(controllerutil.ContainsFinalizer(ws, workspaceFinalizer)).To(BeFalse())
		Expect(ws.Status.KeyHash).To(BeEmpty())
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Volumes).NotTo(ContainElement(HaveField("Name", "gateway")))
		Expect(sts.Spec.Template.Annotations).NotTo(HaveKey(gatewayURLAnnotation),
			"a removed annotation does not stay in the template")
	})

	It("keeps the key and changes the Secret URL when the egress proxy goes on", func() {
		mustReconcile()
		old := secretKey()
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		Expect(sts.Spec.Template.Annotations).NotTo(HaveKey(gatewayURLAnnotation))
		rec.GatewayURL, rec.Egress = testEgress.GatewayURL(rec.GatewayURL), testEgress
		mustReconcile()
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		Expect(sts.Spec.Template.Annotations).To(HaveKeyWithValue(gatewayURLAnnotation, rec.GatewayURL))
		// An edit by hand adds hostAliases, and the rest of the template stays. The controller
		// removes them.
		sts.Spec.Template.Spec.HostAliases = []corev1.HostAlias{{IP: "203.0.113.1", Hostnames: []string{"api.example.com"}}}
		Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		mustReconcile()
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.HostAliases).To(BeEmpty())
		// An added nameserver goes away too.
		sts.Spec.Template.Spec.DNSConfig.Nameservers = append(sts.Spec.Template.Spec.DNSConfig.Nameservers, "8.8.8.8")
		Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		mustReconcile()
		Expect(k8sClient.Get(ctx, nn(name), sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.DNSConfig.Nameservers).To(Equal([]string{testEgress.IP}))
		Expect(gw.order).To(Equal([]string{opCreate}))
		Expect(secretKey()).To(Equal(old))
		s := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, nn(name+"-gateway"), s)).To(Succeed())
		Expect(string(s.Data[baseURLField])).To(Equal("http://10.96.0.53:3128/llm"))
		Expect(string(s.Data["OPENAI_BASE_URL"])).To(Equal("http://10.96.0.53:3128/llm/v1"))
		Expect(s.Immutable).To(HaveValue(BeTrue()))
	})

	It("makes a new key when the model changes", func() {
		mustReconcile()
		old := secretKey()
		edit(func(ws *corev1beta1.Workspace) { ws.Spec.Gateway.Model = otherModel })
		mustReconcile()
		Expect(gw.order).To(Equal([]string{opCreate, opBlock, opUsage, opCreate}))
		Expect(secretKey()).NotTo(Equal(old))
		s := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, nn(name+"-gateway"), s)).To(Succeed())
		Expect(string(s.Data[modelField])).To(Equal(otherModel))
	})

	It("makes one key that permits each model of gateway.models, and a new key when the list changes", func() {
		edit(func(ws *corev1beta1.Workspace) {
			ws.Spec.Gateway.Model, ws.Spec.Gateway.Models = "", []string{testGatewayModel, otherModel}
		})
		mustReconcile()
		Expect(gw.order).To(Equal([]string{opCreate}))
		Expect(gw.specs[0].Model).To(Equal(testGatewayModel))
		Expect(gw.specs[0].Models).To(Equal([]string{otherModel}))
		s := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, nn(name+"-gateway"), s)).To(Succeed())
		// The first model is the model of the harnesses.
		Expect(string(s.Data[modelField])).To(Equal(testGatewayModel))
		Expect(s.Annotations).To(HaveKeyWithValue(modelsAnnotation, `["`+testGatewayModel+`","`+otherModel+`"]`))

		By("keeping the key while the list does not change")
		old := secretKey()
		mustReconcile()
		Expect(secretKey()).To(Equal(old))
		Expect(gw.order).To(Equal([]string{opCreate}))

		By("blocking the key before the new key, when a model goes out of the list")
		edit(func(ws *corev1beta1.Workspace) { ws.Spec.Gateway.Models = []string{testGatewayModel} })
		mustReconcile()
		Expect(gw.order).To(Equal([]string{opCreate, opBlock, opUsage, opCreate}))
		Expect(secretKey()).NotTo(Equal(old))
		Expect(gw.specs[len(gw.specs)-1].Models).To(BeEmpty())
	})

	It("keeps the key of a Secret with no models annotation, and refuses a gateway with no model", func() {
		mustReconcile()
		old := secretKey()
		// A Secret from before the list has no annotation. Its key permits the one model.
		s := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, nn(name+"-gateway"), s)).To(Succeed())
		Expect(keyModels(&corev1.Secret{Data: s.Data})).To(Equal([]string{testGatewayModel}))
		mustReconcile()
		Expect(secretKey()).To(Equal(old))

		ws := &corev1beta1.Workspace{}
		Expect(k8sClient.Get(ctx, nn(name), ws)).To(Succeed())
		for _, g := range []corev1beta1.WorkspaceGateway{
			{BudgetPerDay: resource.MustParse("5")},
			{Model: "a", Models: []string{"b"}, BudgetPerDay: resource.MustParse("5")},
			{Models: []string{"a", "a"}, BudgetPerDay: resource.MustParse("5")},
		} {
			ws.Spec.Gateway = &g
			Expect(apierrors.IsInvalid(k8sClient.Update(ctx, ws))).To(BeTrue(), "%v", g)
		}
	})
})
