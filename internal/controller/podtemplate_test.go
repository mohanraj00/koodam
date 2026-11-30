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
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/podtemplate"
)

func TestWorkloadTemplateRefusals(t *testing.T) {
	const namespace = "sample"
	const volumePath = ".podTemplate.spec.volumes[0]"
	const reserved = "Forbidden: The Secret name koodam-login and the names that end with -gateway or -ssh-host are reserved for a Workspace."
	const token = "Forbidden: The pod template cannot project a ServiceAccount token."
	const tokenPath = volumePath + ".projected.sources"
	secret := func(name string) corev1.VolumeSource {
		return corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: name, Optional: new(true)}}
	}
	projection := corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
		{DownwardAPI: &corev1.DownwardAPIProjection{}},
		{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "sample-a"}},
		{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "sample-b"}},
	}}}
	for _, tc := range []struct {
		name     string
		source   corev1.VolumeSource
		exists   bool
		messages []string
	}{
		{"missing-login", secret("koodam-login"), false, []string{volumePath + ".secret.secretName: " + reserved}},
		{"missing-gateway", secret("sample-gateway"), false, []string{volumePath + ".secret.secretName: " + reserved}},
		{"missing-ssh-host", secret("sample-ssh-host"), false, []string{volumePath + ".secret.secretName: " + reserved}},
		{"existing-login", secret("koodam-login"), true, []string{volumePath + ".secret.secretName: " + reserved}},
		{"existing-gateway", secret("sample-gateway"), true, []string{volumePath + ".secret.secretName: " + reserved}},
		{"existing-ssh-host", secret("sample-ssh-host"), true, []string{volumePath + ".secret.secretName: " + reserved}},
		{"service-account-token", projection, false, []string{tokenPath + "[1].serviceAccountToken: " + token, tokenPath + "[2].serviceAccountToken: " + token}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			tmpl := corev1beta1.PodTemplate{Spec: corev1.PodSpec{
				Volumes: []corev1.Volume{{Name: "sample-data", VolumeSource: tc.source}},
			}}
			agent := &corev1beta1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "sample-run", Namespace: namespace},
				Spec: corev1beta1.AgentSpec{Model: "sample-model", Budget: resource.MustParse("1"), PodTemplate: tmpl.DeepCopy()}}
			ws := &corev1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "session", Namespace: namespace},
				Spec: corev1beta1.WorkspaceSpec{PodTemplate: tmpl.DeepCopy()}}
			app := &corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: "sample-app", Namespace: namespace, UID: "app-uid"}}
			tmpl.Spec.Containers = []corev1.Container{{Name: corev1beta1.AppContainerName,
				Ports: []corev1.ContainerPort{{Name: "sample-http", ContainerPort: 8080}}}}
			av := &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: "version", Namespace: namespace},
				Spec: corev1beta1.AppVersionSpec{AppRef: corev1beta1.AppReference{Name: app.Name},
					BudgetPerDay: new(resource.MustParse("1")), Template: corev1beta1.AppVersionTemplate{
						Model: "sample-model", PodTemplate: tmpl,
					}}}
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace,
				Labels: map[string]string{corev1beta1.ProfileLabel: "sample-profile"}}}
			profile := &corev1beta1.Profile{ObjectMeta: metav1.ObjectMeta{Name: "sample-profile"},
				Spec: corev1beta1.ProfileSpec{Namespaces: []string{namespace}}}
			scheme := runtime.NewScheme()
			g.Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
			g.Expect(corev1beta1.AddToScheme(scheme)).To(Succeed())
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, profile, app, agent, ws, av).
				WithStatusSubresource(agent, ws, av).Build()
			if tc.exists {
				g.Expect(c.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
					Name: tc.source.Secret.SecretName, Namespace: namespace,
				}})).To(Succeed())
			}

			for _, workload := range []struct {
				kind       string
				object     client.Object
				reconciler reconcile.Reconciler
				conditions *[]metav1.Condition
				condition  string
				pathPrefix string
			}{
				{"Agent", agent, &AgentReconciler{Client: c, APIReader: c}, &agent.Status.Conditions, condProvisioned, "spec"},
				{"Workspace-pod", ws, &WorkspaceReconciler{Client: c, APIReader: c}, &ws.Status.Conditions, condReady, "spec"},
				{"AppVersion", av, &AppVersionReconciler{Client: c, APIReader: c}, &av.Status.Conditions, condProvisioned, "spec.template"},
			} {
				t.Run(workload.kind, func(t *testing.T) {
					g := NewWithT(t)
					key := client.ObjectKeyFromObject(workload.object)
					_, err := workload.reconciler.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(c.Get(t.Context(), key, workload.object)).To(Succeed())
					cond := meta.FindStatusCondition(*workload.conditions, workload.condition)
					g.Expect(cond).NotTo(BeNil())
					g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(cond.Reason).To(Equal(reasonInvalidPodTemplate))
					for _, msg := range tc.messages {
						g.Expect(cond.Message).To(ContainSubstring(workload.pathPrefix + msg))
					}
				})
			}
		})
	}
}

// defaultServiceAccount is the ServiceAccount that Kubernetes makes in each namespace.
const defaultServiceAccount = "default"

func TestWorkspaceServiceAccount(t *testing.T) {
	g := NewWithT(t)
	ws := &corev1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "sample-ws", Namespace: "sample", UID: "workspace-uid"}}
	defaultAccount := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: defaultServiceAccount, Namespace: ws.Namespace}}
	scheme := runtime.NewScheme()
	g.Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
	g.Expect(corev1beta1.AddToScheme(scheme)).To(Succeed())
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(defaultAccount).Build()
	r := &WorkspaceReconciler{Client: c, APIReader: c, Image: "registry.example.com/workspace:v1"}
	ctx := t.Context()
	key := client.ObjectKeyFromObject(ws)

	// A StatefulSet made before the change has no ServiceAccount name in its template.
	sts := r.statefulSet(ws, "sample-profile")
	sts.Spec.Template.Spec.ServiceAccountName = ""
	g.Expect(c.Create(ctx, sts)).To(Succeed())
	for range 2 {
		_, reason, _, err := r.apply(ctx, ws, "sample-profile")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(reason).To(Equal("PodNotReady"))
	}

	account := &corev1.ServiceAccount{}
	g.Expect(c.Get(ctx, client.ObjectKey{Namespace: ws.Namespace, Name: workspaceServiceAccountName(ws)}, account)).To(Succeed())
	g.Expect(metav1.IsControlledBy(account, ws)).To(BeTrue())
	g.Expect(account.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
	// The default ServiceAccount stays.
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(defaultAccount), &corev1.ServiceAccount{})).To(Succeed())
	g.Expect(c.Get(ctx, key, sts)).To(Succeed())
	g.Expect(sts.Spec.Template.Spec.ServiceAccountName).To(Equal(account.Name))
	g.Expect(sts.Spec.Template.Spec.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
	bindings := &rbacv1.RoleBindingList{}
	g.Expect(c.List(ctx, bindings, client.InNamespace(ws.Namespace))).To(Succeed())
	g.Expect(bindings.Items).To(BeEmpty())
}

func TestOwnedSecrets(t *testing.T) {
	const space = "team"
	owned := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ws-b-ssh-host", Namespace: space,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: corev1beta1.GroupVersion.String(),
			Kind: "Workspace", Name: "ws-b", UID: "ws-b-uid"}}}}
	mine := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "github-token", Namespace: space,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "d", UID: "d"}}}}
	rd := fake.NewClientBuilder().WithObjects(owned, mine).Build()
	p := field.NewPath("spec")
	refs := []podtemplate.SecretRef{
		{Name: "", Path: p.Index(0)},
		{Name: mine.Name, Path: p.Index(1)},
		{Name: "missing", Path: p.Index(2)},
		{Name: owned.Name, Path: p.Index(3)},
		{Name: owned.Name, Path: p.Index(4)},
	}
	errs, err := ownedSecrets(t.Context(), rd, space, refs)
	if err != nil {
		t.Fatal(err)
	}
	if len(errs) != 2 || errs[0].Field != "spec[3]" || errs[1].Field != "spec[4]" {
		t.Fatalf("errors = %v", errs)
	}
}

func TestOwnedClaims(t *testing.T) {
	const space = "claims"
	ws := &corev1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-d", Namespace: space}}
	// The StatefulSet makes the home claim. It has the Workspace label and no Koodam owner.
	homeClaim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: homeClaimName(ws), Namespace: space,
		Labels: map[string]string{WorkspaceLabel: ws.Name}}}
	owned := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "run-cache", Namespace: space,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: corev1beta1.GroupVersion.String(),
			Kind: "Agent", Name: "a", UID: "a-uid"}}}}
	managed := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "slot", Namespace: space,
		Labels: map[string]string{managedByLabel: managedByKoodam}}}
	mine := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "team-data", Namespace: space,
		Labels: map[string]string{"owner": "a", "notkoodam.dev/x": "y"}}}
	rd := fake.NewClientBuilder().WithObjects(homeClaim, owned, managed, mine).Build()
	p := field.NewPath("spec")
	refs := []podtemplate.ClaimRef{
		{Name: "", Path: p.Index(0)},
		{Name: mine.Name, Path: p.Index(1)},
		{Name: "later-claim", Path: p.Index(2)},
		{Name: homeClaim.Name, Path: p.Index(3)},
		{Name: owned.Name, Path: p.Index(4)},
		{Name: managed.Name, Path: p.Index(5)},
	}
	errs, err := ownedClaims(t.Context(), rd, space, refs)
	if err != nil {
		t.Fatal(err)
	}
	if len(errs) != 3 || errs[0].Field != "spec[3]" || errs[1].Field != "spec[4]" || errs[2].Field != "spec[5]" {
		t.Fatalf("errors = %v", errs)
	}
}

func TestWithPodTemplateRefusesHomeClaim(t *testing.T) {
	ws := &corev1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "ws-d", Namespace: "claims"}}
	rd := fake.NewClientBuilder().Build()
	base := corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: workspaceContainer}}}}
	for _, claim := range []string{homeClaimName(ws), "team-data"} {
		tmpl := &corev1beta1.PodTemplate{Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "user-claim",
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: claim}}}}}}
		_, err := withPodTemplate(t.Context(), rd, ws.Namespace, base, tmpl, workspaceContainer, podTemplatePath)
		if refused := isInvalidTemplate(err); refused != (claim == homeClaimName(ws)) {
			t.Errorf("claim %s: err = %v", claim, err)
		}
	}
}

func TestSuspendedWorkspaceServiceAccount(t *testing.T) {
	g := NewWithT(t)
	ws := &corev1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: "paused-ws", Namespace: "sample", UID: "paused-uid"},
		Spec: corev1beta1.WorkspaceSpec{Suspend: true}}
	// A ServiceAccount of a different owner has the name of the Workspace ServiceAccount.
	other := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: workspaceServiceAccountName(ws), Namespace: ws.Namespace}}
	scheme := runtime.NewScheme()
	g.Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
	g.Expect(corev1beta1.AddToScheme(scheme)).To(Succeed())
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(other).Build()
	r := &WorkspaceReconciler{Client: c, APIReader: c, Image: "registry.example.com/workspace:v1"}

	_, _, _, err := r.apply(t.Context(), ws, "sample-profile")
	g.Expect(err).NotTo(HaveOccurred(), "A suspend stops the pod also if a different object has the name.")
	sts := &appsv1.StatefulSet{}
	g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(ws), sts)).To(Succeed())
	g.Expect(sts.Spec.Replicas).To(HaveValue(BeZero()))

	// A resume refuses the ServiceAccount of a different owner.
	ws.Spec.Suspend = false
	phase, reason, _, err := r.apply(t.Context(), ws, "sample-profile")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect([]any{phase, reason}).To(Equal([]any{corev1beta1.WorkspaceFailed, reasonNameConflict}))
}
