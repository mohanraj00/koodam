/*
Copyright 2026.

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
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/gateway"
)

// The model names and the namespace of the registry tests.
const (
	mSmall  = "small"
	mBig    = "model-big"
	mPinned = "model-pinned"
	mFree   = "model-free"
	mTeam   = "registry-team"
)

// modelRetire is the retirement time of the registry of the tests.
var modelRetire = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// modelPolicy loads a registry with these entries, as the manager loads the file of the chart.
func modelPolicy(t interface {
	Helper()
	Fatal(...any)
}, entries ...ModelEntry) *ModelPolicy {
	t.Helper()
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	p, err := LoadModelPolicy(data)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// invalidWorkspaceTemplate gives a Workspace pod template that is not valid: its volume has the
// name of a volume of the controller.
func invalidWorkspaceTemplate() *corev1beta1.PodTemplate {
	return &corev1beta1.PodTemplate{Spec: corev1.PodSpec{
		Volumes: []corev1.Volume{{Name: "globals", VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
	}}
}

// retiring gives a registry entry of the model with the retirement time at.
func retiring(model string, at time.Time) ModelEntry {
	return ModelEntry{Model: model, Version: "v/" + model, RetireAfter: &at}
}

// onlyIn gives a registry entry of the model that only the namespace ns can use.
func onlyIn(model, ns string) ModelEntry {
	return ModelEntry{Model: model, Version: "v/" + model, Namespaces: []string{ns}}
}

// The registry accepts a valid download key, and refuses a download key that is not valid. The
// download key does not change the refusals of the controller.
func TestModelPolicyDownload(t *testing.T) {
	const digest = `"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`
	good := `{"digest":` + digest + `,"size":2147483648,"format":"gguf","license":"Apache-2.0"}`
	p, err := LoadModelPolicy([]byte(`[{"model":"m","version":"v/m","namespaces":["` + mTeam +
		`"],"download":` + good + `}]`))
	if err != nil {
		t.Fatal(err)
	}
	if _, reason, _ := p.Check("other", []string{"m"}, modelRetire); reason != reasonModelNotPermitted {
		t.Fatalf("reason = %q, want %s", reason, reasonModelNotPermitted)
	}
	for name, d := range map[string]string{
		"no digest":     `{"size":1,"format":"gguf","license":"MIT"}`,
		"upper digest":  strings.Replace(good, "abcdef\"", "ABCDEF\"", 1),
		"zero size":     strings.Replace(good, "2147483648", "0", 1),
		"string size":   strings.Replace(good, "2147483648", `"2Gi"`, 1),
		"no format":     strings.Replace(good, `,"format":"gguf"`, "", 1),
		"bad license":   strings.Replace(good, "Apache-2.0", "Apache 2.0", 1),
		"unknown field": strings.Replace(good, `"size"`, `"url":"https://x","size"`, 1),
		"not a map":     `"https://x"`,
	} {
		if _, err := LoadModelPolicy([]byte(`[{"model":"m","version":"v/m","download":` + d + `}]`)); err == nil {
			t.Errorf("the registry with a download key with %s is accepted", name)
		}
	}
}

func TestModelPolicyCheck(t *testing.T) {
	for name, data := range map[string]string{
		"not JSON":         `{`,
		"unknown field":    `[{"model":"m","version":"v/m","zone":"a"}]`,
		"no version":       `[{"model":"m"}]`,
		"two entries":      `[{"model":"m","version":"v/m"},{"model":"m","version":"v/n"}]`,
		"empty namespaces": `[{"model":"m","version":"v/m","namespaces":[]}]`,
		"bad time":         `[{"model":"m","version":"v/m","retireAfter":"soon"}]`,
	} {
		if _, err := LoadModelPolicy([]byte(data)); err == nil {
			t.Errorf("the registry with %s is accepted", name)
		}
	}
	small := onlyIn(mSmall, mTeam)
	small.RetireAfter = &modelRetire
	p := modelPolicy(t, small, ModelEntry{Model: mPinned, Version: "v/pinned"})
	before := modelRetire.Add(-time.Hour)
	for _, tc := range []struct {
		ns            string
		models        []string
		now           time.Time
		permitted     []string
		reason, words string
	}{
		{mTeam, []string{mSmall, mPinned, mFree}, before, []string{mSmall, mPinned, mFree}, "", ""},
		{"team-b", []string{mSmall, mFree}, before, []string{mFree}, reasonModelNotPermitted,
			`The model "small" is not permitted in the namespace "team-b".`},
		{mTeam, []string{mSmall}, modelRetire, nil, reasonModelRetired,
			`The model "small" is retired since 2026-12-01T00:00:00Z.`},
		{"team-b", []string{mSmall}, modelRetire, nil, reasonModelNotPermitted,
			`The model "small" is not permitted in the namespace "team-b".`},
	} {
		permitted, reason, words := p.Check(tc.ns, tc.models, tc.now)
		if !slices.Equal(permitted, tc.permitted) || reason != tc.reason || words != tc.words {
			t.Errorf("Check(%s, %v) = %v, %q, %q", tc.ns, tc.models, permitted, reason, words)
		}
	}
	if d := p.untilRetire([]string{mFree, mSmall}, before); d != time.Hour {
		t.Errorf("the time until the retirement is %v", d)
	}
	// A list with a retired model is a key that the controller did not narrow yet (#631).
	if d := p.untilRetire([]string{mFree, mSmall}, modelRetire); d != retireDue {
		t.Errorf("a retired model gives the requeue %v, want %v", d, retireDue)
	}
	ab, b := []string{"a", "b"}, []string{"b"}
	if p.mustSend("h", ab, ab) || !p.mustSend("h", ab, b) {
		t.Error("mustSend is not true only for a narrower list")
	}
	p.setSent("h", b)
	if p.mustSend("h", ab, b) || !p.mustSend("other", ab, b) {
		t.Error("mustSend is true for a list that the key has")
	}
	p.setKeyModels("h", b)
	if got, ok := p.knownKeyModels("h"); !ok || !slices.Equal(got, b) {
		t.Errorf("the key models are %v, %v", got, ok)
	}
	p.forgetKey("h")
	if _, ok := p.knownKeyModels("h"); ok || !p.mustSend("h", ab, b) {
		t.Error("forgetKey keeps the key")
	}
	var none *ModelPolicy
	if permitted, reason, _ := none.Check("team-b", ab, modelRetire); !slices.Equal(permitted, ab) || reason != "" ||
		none.untilRetire(ab, before) != 0 || none.mustSend("h", ab, b) {
		t.Error("no registry must permit each model")
	}
}

// modelGateway records the models of each key call. It keeps no key value.
type modelGateway struct {
	created, renewed, set [][]string
	blocked               int
	// keyModels is the answer of KeyModels, and reads counts the KeyModels calls.
	keyModels []string
	reads     int
}

func specModels(s gateway.KeySpec) []string { return append([]string{s.Model}, s.Models...) }

func (g *modelGateway) CreateKey(_ context.Context, s gateway.KeySpec) error {
	g.created = append(g.created, specModels(s))
	return nil
}

func (g *modelGateway) RenewKey(_ context.Context, s gateway.KeySpec) error {
	g.renewed = append(g.renewed, specModels(s))
	return nil
}

func (g *modelGateway) SetKeyModels(_ context.Context, _ string, models []string) error {
	g.set = append(g.set, models)
	return nil
}

func (g *modelGateway) KeyModels(context.Context, string) ([]string, error) {
	g.reads++
	return g.keyModels, nil
}

func (g *modelGateway) BlockKey(context.Context, string) error { g.blocked++; return nil }

func (g *modelGateway) Usage(context.Context, string) (gateway.Usage, error) {
	return gateway.Usage{Blocked: true}, nil
}

// An Agent gets no key for a model that the registry refuses.
func TestAgentModelRefusal(t *testing.T) {
	for _, tc := range []struct {
		entry  ModelEntry
		reason string
	}{
		{onlyIn(mSmall, "other"), reasonModelNotPermitted},
		{retiring(mSmall, modelRetire.Add(-time.Second)), reasonModelRetired},
	} {
		a := ingAgent()
		a.Spec.Model = mSmall
		c, g := ingWorld(t, a), &modelGateway{}
		r := &AgentReconciler{Client: c, Scheme: c.Scheme(), APIReader: c, Gateway: g, GatewayURL: testGatewayURL,
			Grace: time.Minute, Models: modelPolicy(t, tc.entry), Now: func() time.Time { return modelRetire }}
		ingReconcile(t, r)
		a = ingLive(t, c)
		cond := meta.FindStatusCondition(a.Status.Conditions, condProvisioned)
		if a.Status.Phase != corev1beta1.AgentFailed || cond == nil || cond.Reason != tc.reason ||
			len(g.created) != 0 || a.Status.KeyHash != "" || ingHas(t, c, &corev1.Secret{}) {
			t.Errorf("%s: the Agent is %s with the condition %v, and the gateway got %v", tc.reason,
				a.Status.Phase, cond, g.created)
		}
	}
}

// At the retirement time, the key of a running Agent loses the retired model. A run with no
// permitted model stops, and the revoke blocks its key.
func TestAgentKeyAtRetirement(t *testing.T) {
	a := ingAgent()
	a.Spec.Model, a.Spec.Models = "", []string{mSmall, mBig}
	secret := ingEnroll(t, a, corev1beta1.AgentRunning)
	c, g := ingWorld(t, a, secret, ingJob(a)), &modelGateway{keyModels: []string{mSmall, mBig}}
	now := modelRetire.Add(-time.Minute)
	r := &AgentReconciler{Client: c, Scheme: c.Scheme(), APIReader: c, Gateway: g, GatewayURL: testGatewayURL,
		Grace: time.Minute, Now: func() time.Time { return now },
		Models: modelPolicy(t, retiring(mSmall, modelRetire), retiring(mBig, modelRetire.Add(time.Hour)))}
	res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: ingKey})
	if err != nil || res.RequeueAfter != time.Minute || len(g.set) != 0 {
		t.Fatalf("before the retirement: %v, %v, %v", res, err, g.set)
	}
	now = modelRetire
	for range 2 {
		ingReconcile(t, r)
	}
	if len(g.set) != 1 || !slices.Equal(g.set[0], []string{mBig}) || ingLive(t, c).Status.Phase != corev1beta1.AgentRunning {
		t.Fatalf("at the retirement, the key got %v", g.set)
	}
	now = modelRetire.Add(time.Hour)
	ingReconcile(t, r)
	a = ingLive(t, c)
	cond := meta.FindStatusCondition(a.Status.Conditions, condRevoked)
	if a.Status.Phase != corev1beta1.AgentFailed || cond == nil || cond.Reason != reasonModelRetired || g.blocked == 0 ||
		len(g.set) != 1 {
		t.Fatalf("with no permitted model, the Agent is %s with %v, and %d blocks", a.Status.Phase, cond, g.blocked)
	}
}

// A change of the spec after the key exists does not add a model to the key: the narrowing uses
// the models of the gateway key.
func TestAgentSpecChangeAddsNoModel(t *testing.T) {
	a := ingAgent()
	a.Spec.Model, a.Spec.Models = "", []string{mSmall, mBig}
	secret := ingEnroll(t, a, corev1beta1.AgentRunning)
	a.Spec.Models = []string{mSmall, mFree}
	c, g := ingWorld(t, a, secret, ingJob(a)), &modelGateway{keyModels: []string{mSmall, mBig}}
	r := &AgentReconciler{Client: c, Scheme: c.Scheme(), APIReader: c, Gateway: g, GatewayURL: testGatewayURL,
		Grace: time.Minute, Now: func() time.Time { return modelRetire },
		Models: modelPolicy(t, onlyIn(mSmall, "other"))}
	ingReconcile(t, r)
	if len(g.set) != 1 || !slices.Equal(g.set[0], []string{mBig}) {
		t.Fatalf("the key got %v, not the models of the key without %s", g.set, mSmall)
	}
}

// A run Secret from before the models annotation has only the first model. The narrowing reads the
// models of the key from the gateway.
func TestAgentOldSecretUsesGatewayModels(t *testing.T) {
	a := ingAgent()
	a.Spec.Model, a.Spec.Models = "", []string{mSmall, mBig}
	secret := ingEnroll(t, a, corev1beta1.AgentRunning)
	secret.Annotations = nil
	c, g := ingWorld(t, a, secret, ingJob(a)), &modelGateway{keyModels: []string{mSmall, mBig}}
	r := &AgentReconciler{Client: c, Scheme: c.Scheme(), APIReader: c, Gateway: g, GatewayURL: testGatewayURL,
		Grace: time.Minute, Now: func() time.Time { return modelRetire },
		Models: modelPolicy(t, retiring(mBig, modelRetire))}
	ingReconcile(t, r)
	if len(g.set) != 1 || !slices.Equal(g.set[0], []string{mSmall}) {
		t.Fatalf("the key got %v, want [%s]", g.set, mSmall)
	}
}

// A namespace user can change the models annotation of the run Secret. The narrowing uses the
// models of the gateway key, so a changed annotation adds no model to the key, and an annotation
// that is not valid does not hide a model of the key (#632).
func TestAgentKeyModelsIgnoreTheAnnotation(t *testing.T) {
	for name, annotation := range map[string]string{
		"a wider list": `["` + mSmall + `","` + mFree + `"]`,
		"not JSON":     `[`,
	} {
		a := ingAgent()
		a.Spec.Model, a.Spec.Models = "", []string{mSmall, mBig}
		secret := ingEnroll(t, a, corev1beta1.AgentRunning)
		secret.Annotations[modelsAnnotation] = annotation
		c, g := ingWorld(t, a, secret, ingJob(a)), &modelGateway{keyModels: []string{mSmall, mBig}}
		r := &AgentReconciler{Client: c, Scheme: c.Scheme(), APIReader: c, Gateway: g, GatewayURL: testGatewayURL,
			Grace: time.Minute, Now: func() time.Time { return modelRetire },
			Models: modelPolicy(t, retiring(mSmall, modelRetire))}
		for range 2 {
			ingReconcile(t, r)
		}
		if len(g.set) != 1 || !slices.Equal(g.set[0], []string{mBig}) || g.reads != 1 ||
			ingLive(t, c).Status.Phase != corev1beta1.AgentRunning {
			t.Errorf("%s: the key got %v after %d gateway reads, want [%s] after 1", name, g.set, g.reads, mBig)
		}
	}
}

// versionModelWorld gives back a fake API with one AppVersion of the models small and big.
func versionModelWorld(t *testing.T) (client.WithWatch, *corev1beta1.AppVersion) {
	t.Helper()
	app, av, p := versionCostGroupObjects(testTeam, nil)
	av.UID, app.UID = "model-version-uid", "model-app-uid"
	av.Spec.Template.Model, av.Spec.Template.Models = "", []string{mSmall, mBig}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testTeam,
		Labels: map[string]string{corev1beta1.ProfileLabel: p.Name}}}
	c := fake.NewClientBuilder().WithScheme(ingWorld(t).Scheme()).WithObjects(ns, app, av, p).
		WithStatusSubresource(&corev1beta1.AppVersion{}).Build()
	return c, av
}

func TestAppVersionModelRefusal(t *testing.T) {
	c, av := versionModelWorld(t)
	g := &modelGateway{}
	r := &AppVersionReconciler{Client: c, Scheme: c.Scheme(), APIReader: c, Gateway: g, GatewayURL: testGatewayURL,
		Models: modelPolicy(t, onlyIn(mBig, "other")), Now: func() time.Time { return modelRetire }}
	key := client.ObjectKeyFromObject(av)
	if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), key, av); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(av.Status.Conditions, condGatewayKey)
	if cond == nil || cond.Reason != reasonModelNotPermitted || av.Status.KeyHash != "" || len(g.created) != 0 {
		t.Fatalf("the version has the condition %v, and the gateway got %v", cond, g.created)
	}
}

// versionSecretData copies the StringData of the version Secret to Data, as the API server does.
// The fake API does not do this.
func versionSecretData(t *testing.T, c client.Client, av *corev1beta1.AppVersion) {
	t.Helper()
	sec := &corev1.Secret{}
	if err := c.Get(t.Context(), types.NamespacedName{Namespace: testTeam, Name: appVersionName(av)}, sec); err != nil {
		t.Fatal(err)
	}
	sec.Data, sec.StringData = map[string][]byte{appKeyField: []byte(sec.StringData[appKeyField])}, nil
	if err := c.Update(t.Context(), sec); err != nil {
		t.Fatal(err)
	}
}

// A key that stays Issuing across a retirement also gets only the permitted models. CreateKey does
// not change a key that exists, so the controller renews it.
func TestAppVersionIssuingKeyAtRetirement(t *testing.T) {
	ctx := t.Context()
	c, av := versionModelWorld(t)
	g := &modelGateway{}
	now := modelRetire.Add(-time.Minute)
	r := &AppVersionReconciler{Client: c, Scheme: c.Scheme(), APIReader: c, Gateway: g, GatewayURL: testGatewayURL,
		Now: func() time.Time { return now }, Models: modelPolicy(t, retiring(mSmall, modelRetire))}
	key := client.ObjectKeyFromObject(av)
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	versionSecretData(t, c, av)
	if err := c.Get(ctx, key, av); err != nil {
		t.Fatal(err)
	}
	meta.FindStatusCondition(av.Status.Conditions, condGatewayKey).Reason = reasonIssuing
	if err := c.Status().Update(ctx, av); err != nil {
		t.Fatal(err)
	}
	now = modelRetire
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if len(g.renewed) != 1 || !slices.Equal(g.renewed[0], []string{mBig}) {
		t.Fatalf("the Issuing key got the renews %v and the creates %v", g.renewed, g.created)
	}
}

// At the retirement time, the renew of the version key sends only the permitted models. A version
// with no permitted model gets its revoke.
func TestAppVersionKeyAtRetirement(t *testing.T) {
	ctx := t.Context()
	c, av := versionModelWorld(t)
	g := &modelGateway{}
	now := modelRetire.Add(-time.Minute)
	r := &AppVersionReconciler{Client: c, Scheme: c.Scheme(), APIReader: c, Gateway: g, GatewayURL: testGatewayURL,
		Now:    func() time.Time { return now },
		Models: modelPolicy(t, retiring(mSmall, modelRetire), retiring(mBig, modelRetire.Add(time.Hour)))}
	key := client.ObjectKeyFromObject(av)
	res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	if err != nil || res.RequeueAfter != time.Minute || len(g.created) != 1 || !slices.Equal(g.created[0], []string{mSmall, mBig}) {
		t.Fatalf("before the retirement: %v, %v, %v", res, err, g.created)
	}
	versionSecretData(t, c, av)
	// A template with no model keeps the models of the key, and the retirement timer uses them.
	if err := c.Get(ctx, key, av); err != nil {
		t.Fatal(err)
	}
	av.Spec.Template.Models = nil
	if err := c.Update(ctx, av); err != nil {
		t.Fatal(err)
	}
	if res, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil || res.RequeueAfter != time.Minute {
		t.Fatalf("with no model in the template: %v, %v", res, err)
	}
	now = modelRetire
	for range 2 {
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}
	if len(g.renewed) != 1 || !slices.Equal(g.renewed[0], []string{mBig}) {
		t.Fatalf("at the retirement, the renews are %v", g.renewed)
	}
	now = modelRetire.Add(time.Hour)
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, key, av); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(av.Status.Conditions, corev1beta1.AppVersionRevoking)
	if g.blocked == 0 || (err == nil && (cond == nil || cond.Reason != reasonModelRetired)) {
		t.Fatalf("with no permitted model, the version has %v and %d blocks", cond, g.blocked)
	}
}

var _ = Describe("Model registry", func() {
	var (
		ctx context.Context
		now time.Time
	)
	BeforeEach(func() {
		ctx = context.Background()
		now = modelRetire.Add(-time.Minute)
	})

	Context("of a Workspace", func() {
		var (
			gw   *wsGateway
			rec  *WorkspaceReconciler
			name types.NamespacedName
		)
		workspace := func() *corev1beta1.Workspace {
			ws := &corev1beta1.Workspace{}
			Expect(k8sClient.Get(ctx, name, ws)).To(Succeed())
			return ws
		}
		mustReconcile := func() reconcile.Result {
			res, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			return res
		}
		renews := func() int {
			gw.mu.Lock()
			defer gw.mu.Unlock()
			return len(slices.DeleteFunc(slices.Clone(gw.order), func(op string) bool { return op != opRenew }))
		}
		BeforeEach(func() {
			gw = &wsGateway{keys: map[string]bool{}}
			rec = &WorkspaceReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), APIReader: k8sClient,
				Image: testAgentImage, Gateway: gw, GatewayURL: testGatewayURL, KeyTTL: 2 * time.Hour,
				Now: func() time.Time { return now }}
			ws := &corev1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "ws-models-", Namespace: metav1.NamespaceDefault},
				Spec: corev1beta1.WorkspaceSpec{Storage: resource.MustParse("1Gi"),
					Gateway: &corev1beta1.WorkspaceGateway{Models: []string{mSmall, mBig},
						BudgetPerDay: resource.MustParse("5")}},
			}
			Expect(k8sClient.Create(ctx, ws)).To(Succeed())
			name = client.ObjectKeyFromObject(ws)
			DeferCleanup(func() {
				w := &corev1beta1.Workspace{}
				if k8sClient.Get(ctx, name, w) == nil && controllerutil.RemoveFinalizer(w, workspaceFinalizer) {
					Expect(k8sClient.Update(ctx, w)).To(Succeed())
				}
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, w))).To(Succeed())
			})
		})

		DescribeTable("refuses a new key", func(entry ModelEntry, reason string) {
			rec.Models = modelPolicy(GinkgoT(), entry)
			now = modelRetire
			mustReconcile()
			ws := workspace()
			Expect(ws.Status.Phase).To(Equal(corev1beta1.WorkspaceFailed))
			for _, t := range []string{condGatewayKey, condReady} {
				c := meta.FindStatusCondition(ws.Status.Conditions, t)
				Expect(c).NotTo(BeNil())
				Expect(c.Reason).To(Equal(reason))
			}
			Expect(ws.Status.KeyHash).To(BeEmpty())
			Expect(gw.order).NotTo(ContainElement(opCreate))
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: name.Namespace, Name: gatewaySecretName(ws)}, &corev1.Secret{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		},
			Entry("not permitted", onlyIn(mBig, "other"), reasonModelNotPermitted),
			Entry("retired", retiring(mBig, modelRetire), reasonModelRetired),
		)

		It("renews the key with the permitted models at the retirement, and revokes it with none", func() {
			rec.Models = modelPolicy(GinkgoT(), retiring(mSmall, modelRetire), retiring(mBig, modelRetire.Add(time.Hour)))
			Expect(mustReconcile().RequeueAfter).To(Equal(time.Minute))
			Expect(gw.specs).To(HaveLen(1))
			Expect(specModels(gw.specs[0])).To(Equal([]string{mSmall, mBig}))
			// The last renew is 1 minute old, so only the retirement makes this renew.
			now = modelRetire
			mustReconcile()
			mustReconcile()
			Expect(renews()).To(Equal(1))
			Expect(specModels(gw.specs[len(gw.specs)-1])).To(Equal([]string{mBig}))
			now = modelRetire.Add(time.Hour)
			mustReconcile()
			ws := workspace()
			Expect(gw.order).To(ContainElement(opBlock))
			Expect(ws.Status.KeyHash).To(BeEmpty())
			Expect(ws.Status.Phase).To(Equal(corev1beta1.WorkspaceFailed))
			Expect(meta.FindStatusCondition(ws.Status.Conditions, condGatewayKey).Reason).To(Equal(reasonModelRetired))
		})

		It("times the retirement with the models of the kept key for a pod template that is not valid", func() {
			rec.Models = modelPolicy(GinkgoT(), retiring(mSmall, modelRetire))
			Expect(mustReconcile().RequeueAfter).To(Equal(time.Minute))
			ws := workspace()
			ws.Spec.Gateway.Models = []string{mBig}
			ws.Spec.PodTemplate = invalidWorkspaceTemplate()
			Expect(k8sClient.Update(ctx, ws)).To(Succeed())
			// The kept key has the retiring model, also if the rejected spec does not have it.
			Expect(mustReconcile().RequeueAfter).To(Equal(time.Minute))
			Expect(workspace().Status.KeyHash).NotTo(BeEmpty())
		})

		It("reads the models of the kept key from the gateway, not from the Secret annotation", func() {
			rec.Models = modelPolicy(GinkgoT(), retiring(mSmall, modelRetire))
			mustReconcile()
			ws := workspace()
			ws.Spec.PodTemplate = invalidWorkspaceTemplate()
			Expect(k8sClient.Update(ctx, ws)).To(Succeed())
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: name.Namespace, Name: gatewaySecretName(ws)},
				secret)).To(Succeed())
			secret.Annotations[modelsAnnotation] = `["` + mBig + `"]`
			Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			// A new registry has no models in memory, as after a restart of the manager.
			rec.Models = modelPolicy(GinkgoT(), retiring(mSmall, modelRetire))
			now = modelRetire
			mustReconcile()
			ws = workspace()
			Expect(gw.order).To(ContainElement(opBlock))
			Expect(ws.Status.KeyHash).To(BeEmpty())
			Expect(meta.FindStatusCondition(ws.Status.Conditions, condGatewayKey).Reason).To(Equal(reasonModelRetired))
		})

		It("revokes the live key of a Workspace with a pod template that is not valid at the retirement", func() {
			rec.Models = modelPolicy(GinkgoT(), retiring(mSmall, modelRetire))
			mustReconcile()
			ws := workspace()
			Expect(ws.Status.KeyHash).NotTo(BeEmpty())
			ws.Spec.PodTemplate = invalidWorkspaceTemplate()
			Expect(k8sClient.Update(ctx, ws)).To(Succeed())
			mustReconcile()
			Expect(gw.order).NotTo(ContainElement(opBlock))
			Expect(workspace().Status.KeyHash).NotTo(BeEmpty())
			now = modelRetire
			mustReconcile()
			ws = workspace()
			Expect(gw.order).To(ContainElement(opBlock))
			Expect(ws.Status.KeyHash).To(BeEmpty())
			Expect(meta.FindStatusCondition(ws.Status.Conditions, condGatewayKey).Reason).To(Equal(reasonModelRetired))
			Expect(meta.FindStatusCondition(ws.Status.Conditions, condReady).Reason).To(Equal(reasonInvalidPodTemplate))
		})
	})

	Context("of a TestKey", func() {
		var (
			gw        *tkGateway
			rec       *TestKeyReconciler
			workspace *corev1beta1.Workspace
			key       *corev1beta1.TestKey
		)
		reconcileKey := func() reconcile.Result {
			res, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(key)})
			Expect(err).NotTo(HaveOccurred())
			return res
		}
		active := func() *metav1.Condition {
			got := &corev1beta1.TestKey{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(key), got)).To(Succeed())
			return meta.FindStatusCondition(got.Status.Conditions, condActive)
		}
		count := func(op string) int {
			return len(slices.DeleteFunc(gw.ops(), func(o string) bool { return o != op }))
		}
		BeforeEach(func() {
			gw = &tkGateway{}
			rec = &TestKeyReconciler{Client: k8sClient, APIReader: k8sClient, Gateway: gw,
				GatewayURL: testGatewayURL, SingleInstanceGateway: true, RevokeWait: time.Minute,
				Now: func() time.Time { return now }}
			workspace = &corev1beta1.Workspace{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "tk-models-ws-", Namespace: metav1.NamespaceDefault},
				Spec: corev1beta1.WorkspaceSpec{
					Gateway: &corev1beta1.WorkspaceGateway{Models: []string{mSmall, mBig},
						BudgetPerDay: resource.MustParse("5")},
					TestKeys: &corev1beta1.WorkspaceTestKeys{
						MaxBudget: resource.MustParse("1"), MaxTTL: metav1.Duration{Duration: time.Hour}},
				},
			}
			createWorkspaceWithFinalizer(ctx, workspace)
			markBound(ctx, workspace, metav1.ConditionTrue)
			key = &corev1beta1.TestKey{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "tk-models-", Namespace: workspace.Namespace},
				Spec: corev1beta1.TestKeySpec{
					WorkspaceRef: corev1beta1.TestKeyWorkspaceRef{Name: workspace.Name, UID: workspace.UID},
					TestRunID:    "models", Budget: resource.MustParse("0.5"),
					TTL: metav1.Duration{Duration: 30 * time.Minute}, Models: []string{mSmall, mBig},
				},
			}
			Expect(k8sClient.Create(ctx, key)).To(Succeed())
			DeferCleanup(func() {
				got := &corev1beta1.TestKey{}
				if k8sClient.Get(ctx, client.ObjectKeyFromObject(key), got) == nil {
					controllerutil.RemoveFinalizer(got, testKeyFinalizer)
					_ = k8sClient.Update(ctx, got)
					_ = k8sClient.Delete(ctx, got)
				}
				_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
					Namespace: workspace.Namespace, Name: testKeySecretName(workspace.Name)}})
			})
		})

		DescribeTable("refuses a new key", func(entry ModelEntry, reason string) {
			rec.Models = modelPolicy(GinkgoT(), entry)
			now = modelRetire
			reconcileKey()
			c := active()
			Expect(c).NotTo(BeNil())
			Expect(c.Reason).To(Equal(reason))
			Expect(gw.ops()).NotTo(ContainElement(opCreate))
		},
			Entry("not permitted", onlyIn(mSmall, "other"), reasonModelNotPermitted),
			Entry("retired", retiring(mSmall, modelRetire), reasonModelRetired),
		)

		It("revokes a new key if no model is permitted at the check after the create", func() {
			rec.Models = modelPolicy(GinkgoT(), retiring(mSmall, modelRetire), retiring(mBig, modelRetire))
			// The models retire between the refusal check and the check after the create.
			gw.atCreate = func() { now = modelRetire }
			reconcileKey()
			Expect(count(opModels)).To(Equal(0))
			Expect(count(opBlock)).To(Equal(1))
			Expect(active().Reason).To(Equal(reasonTKBlocked))
		})

		It("removes the retired model from the live key, and revokes it with none", func() {
			rec.Models = modelPolicy(GinkgoT(), retiring(mSmall, modelRetire), retiring(mBig, modelRetire.Add(time.Hour)))
			Expect(reconcileKey().RequeueAfter).To(Equal(time.Minute))
			Expect(active().Reason).To(Equal(reasonIssued))
			Expect(specModels(gw.specs[0])).To(Equal([]string{mSmall, mBig}))
			now = modelRetire
			reconcileKey()
			reconcileKey()
			Expect(count(opModels)).To(Equal(1))
			Expect(active().Reason).To(Equal(reasonIssued))
			now = modelRetire.Add(time.Hour)
			reconcileKey()
			Expect(count(opBlock)).To(Equal(1))
			Expect(active().Reason).To(Equal(reasonTKBlocked))
		})
	})
})
