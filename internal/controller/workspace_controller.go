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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/gateway"
	"github.com/mohanraj00/koodam/internal/podtemplate"
)

const (
	// WorkspaceLabel is on each object that the controller makes for a Workspace.
	WorkspaceLabel = "koodam.dev/workspace"

	// The keys and the paths of the pod contract in issue #15.
	hostKeyField        = "ssh_host_ed25519_key"
	hostPubField        = "ssh_host_ed25519_key.pub"
	authorizedKeysField = "authorized_keys"
	workspaceHome       = "/home/dev"
	workspaceSSHDir     = "/etc/koodam/ssh"
	workspaceGlobalsDir = "/etc/koodam/globals"
	workspaceLoginDir   = "/etc/koodam/login"
	// workspaceTestGatewayDir has the files of the active TestKey: key, alias, base-url, model.
	workspaceTestGatewayDir = "/etc/koodam/test-gateway"
	globalsConfigMap        = "koodam-globals"
	loginSecret             = podtemplate.LoginSecret
	workspaceUser           = int64(1000)
	workspacePort           = int32(2222)

	// maxWorkspaceName keeps the pod label controller-revision-hash (name, "-", 10 characters)
	// at 63 characters or fewer.
	maxWorkspaceName = 52

	condReady = "Ready"
	// condKeysValid is False if the controller skipped a key of spec.sshPublicKeys.
	condKeysValid = "SSHKeysValid"
	// condProfileBound is False if no Profile binds the namespace of the Workspace.
	condProfileBound  = "ProfileBound"
	reasonNotBound    = "NamespaceNotBound"
	reasonNamespaceOK = "NamespaceBound"

	// maxKeyLength is the maximum length of a key line. It is the same as in the CRD.
	maxKeyLength = 8192
)

// keyLine is the rule of the CRD for a key line. The controller checks the keys again, because
// an old CRD or a bypass of the API validation can give a line with an option such as command=.
var keyLine = regexp.MustCompile(`^(ssh-ed25519|ecdsa-sha2-nistp256|ecdsa-sha2-nistp384|ecdsa-sha2-nistp521|` +
	`sk-ssh-ed25519@openssh\.com|sk-ecdsa-sha2-nistp256@openssh\.com|ssh-rsa) [A-Za-z0-9+/]+={0,2}( [^\r\n]*)?$`)

// validKeys returns the keys that obey keyLine and the indexes of the keys that do not.
func validKeys(keys []string) (valid []string, skipped []int) {
	for i, k := range keys {
		if len(k) > maxKeyLength || !keyLine.MatchString(k) {
			skipped = append(skipped, i)
			continue
		}
		valid = append(valid, k)
	}
	return valid, skipped
}

// WorkspaceReconciler makes the host key Secret, the authorized_keys ConfigMap, the gateway key
// Secret, the ServiceAccount and the StatefulSet of a Workspace. The owner references delete
// these objects when the Workspace is deleted. The finalizer keeps the Workspace until the
// gateway key is blocked.
type WorkspaceReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// APIReader reads Secrets and ServiceAccounts. The controller has no list or watch on them.
	APIReader client.Reader
	// Image is the workspace image if spec.image is empty.
	Image string
	// StorageClass is the storage class of the home claim of a new Workspace. If it is empty, the
	// claim has no storage class, and the cluster gives its default.
	StorageClass string
	// InstallerImage has /harness-install. The pod uses it as an init container for each
	// harness of spec.harnesses.
	InstallerImage string
	// PresetImages gives the data images by flag name.
	PresetImages map[string]string
	// Gateway makes, renews and blocks the gateway keys.
	Gateway gateway.Gateway
	// Models is the model registry. If it is nil, each model is permitted.
	Models *ModelPolicy
	// GatewayURL is the gateway address for the workspace pods.
	GatewayURL string
	// Egress sends the egress of the workspace pods through the egress proxy.
	Egress EgressProxy
	// KeyTTL is the TTL of a gateway key. If it is 0, the controller uses DefaultWorkspaceKeyTTL.
	// The controller renews a key when the last renew is older than KeyTTL/4.
	KeyTTL time.Duration
	// Now gives the time for the renew. If it is nil, the controller uses time.Now.
	Now func() time.Time
	// Recorder writes the event of a stop by a Hold. If it is nil, the controller writes no event.
	Recorder events.EventRecorder
	// Namespaces are the namespaces that the manager watches. An empty list is each namespace. A
	// Hold maps only to the workloads of these namespaces (#185).
	Namespaces []string

	renewMu sync.Mutex
	// renewed has the time of the last renew for each key hash.
	renewed map[string]time.Time
}

// The serviceaccounts marker below permits get and create. The controller creates one ServiceAccount
// for each Workspace, and it reads the ServiceAccount to check the owner. The ServiceAccount has no
// grants, and its automatic token mount is off. The persistentvolumeclaims marker permits get
// and patch. The pod template check reads the metadata of each claim, and a quarantine patches
// the home claim.

// +kubebuilder:rbac:groups=core.koodam.dev,resources=workspaces,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=core.koodam.dev,resources=workspaces/status,verbs=update
// +kubebuilder:rbac:groups=core.koodam.dev,resources=workspaces/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;create;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;create
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;patch

// Reconcile makes the objects of the Workspace and writes its status.
func (r *WorkspaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ws := &corev1beta1.Workspace{}
	if err := r.Get(ctx, req.NamespacedName, ws); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !ws.DeletionTimestamp.IsZero() {
		// A quarantine keeps the Workspace and its pod until the release, also if the delete came
		// before the reconcile of the Hold.
		if kept, err := r.quarantineDeleted(ctx, ws); kept || err != nil {
			return ctrl.Result{}, err
		}
		// Block the key first. Then the garbage collector deletes the owned objects. The home PVC stays.
		if err := r.applyKey(ctx, ws); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.releaseDeleted(ctx, ws)
	}
	old := ws.Status.DeepCopy()
	if err := r.applyHold(ctx, ws); err != nil {
		return ctrl.Result{}, err
	}
	user, err := boundProfile(ctx, r.Client, ws.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	bound := user != ""
	phase, reason, msg, err := r.apply(ctx, ws, user)
	if err != nil {
		return ctrl.Result{}, err
	}
	ws.Status.Phase = phase
	ws.Status.Pod = ""
	if phase != corev1beta1.WorkspaceFailed && bound {
		ws.Status.Pod = ws.Name + "-0"
	}
	// The message names the namespace and the label only.
	boundCond := metav1.Condition{Type: condProfileBound, Status: metav1.ConditionTrue, Reason: reasonNamespaceOK,
		Message: "A Profile binds the namespace.", ObservedGeneration: ws.Generation}
	if !bound {
		boundCond.Status, boundCond.Reason, boundCond.Message = metav1.ConditionFalse, reasonNotBound, msg
	}
	meta.SetStatusCondition(&ws.Status.Conditions, boundCond)
	ready := metav1.ConditionFalse
	if phase == corev1beta1.WorkspaceRunning {
		ready = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&ws.Status.Conditions, metav1.Condition{
		Type: condReady, Status: ready, Reason: reason, Message: msg, ObservedGeneration: ws.Generation,
	})
	// The message names the indexes only. It never has the key text.
	keysCond := metav1.Condition{Type: condKeysValid, Status: metav1.ConditionTrue, Reason: "Valid",
		Message: "All the keys are valid.", ObservedGeneration: ws.Generation}
	if _, skipped := validKeys(ws.Spec.SSHPublicKeys); len(skipped) > 0 {
		keysCond.Status, keysCond.Reason = metav1.ConditionFalse, "InvalidKey"
		keysCond.Message = fmt.Sprintf("The controller skipped the keys at the indexes %v of spec.sshPublicKeys.", skipped)
	}
	meta.SetStatusCondition(&ws.Status.Conditions, keysCond)
	meta.SetStatusCondition(&ws.Status.Conditions, harnessCondition(ws, r.InstallerImage, r.PresetImages))
	meta.SetStatusCondition(&ws.Status.Conditions, r.Egress.condition(ws.Generation))
	res := ctrl.Result{}
	if res.RequeueAfter, err = r.startGuardState(ctx, ws, reason); err != nil {
		return ctrl.Result{}, err
	}
	var keyErr error
	if c := meta.FindStatusCondition(ws.Status.Conditions, condGatewayKey); bound && wantKey(ws) && c != nil &&
		c.Reason == reasonRenewFailed {
		keyErr = errRenewFailed
	} else if bound && wantKey(ws) && ws.Status.KeyHash != "" {
		// The timer uses the models of the key, also for a pod template that is not valid (#631).
		now := r.now()
		res.RequeueAfter = sooner(res.RequeueAfter, sooner(max(time.Second, r.untilRenew(ws.Status.KeyHash)),
			r.Models.untilRetire(r.retireModels(ws, now), now)))
	}
	// The controller does not watch the pods. Thus it reads the pod again until it is gone.
	if releasingQuarantine(ws) && (res.RequeueAfter == 0 || res.RequeueAfter > podGoneRecheck) {
		res.RequeueAfter = podGoneRecheck
	}
	if old.Phase == ws.Status.Phase && old.Pod == ws.Status.Pod && old.HostKey == ws.Status.HostKey &&
		conditionsEqual(old.Conditions, ws.Status.Conditions) {
		return res, keyErr
	}
	if err := r.Status().Update(ctx, ws); err != nil {
		return res, err
	}
	return res, keyErr
}

// apply makes or updates the objects of the Workspace. It returns the phase, and the reason
// and the message of the Ready condition. It returns an error only if a retry can fix it. If
// user (the bound Profile) is empty, apply makes no object and stops the pod.
func (r *WorkspaceReconciler) apply(ctx context.Context, ws *corev1beta1.Workspace, user string) (
	corev1beta1.WorkspacePhase, string, string, error) {
	const failed = corev1beta1.WorkspaceFailed
	if len(ws.Name) > maxWorkspaceName {
		return failed, reasonInvalid, "The Workspace name is too long for the StatefulSet. Use 52 characters or fewer.", nil
	}
	if heldWorkspace(ws) {
		if quarantined(ws.Status.Conditions) {
			return r.quarantineHeld(ctx, ws)
		}
		return r.stopHeld(ctx, ws)
	}
	if user == "" {
		// While a TestKey is not blocked, the pod stays, and the status says that no Profile
		// binds the namespace. That condition starts the TestKey revoke.
		if err := r.unbind(ctx, ws); err != nil && !errors.Is(err, errTestKeysUnblocked) &&
			!errors.Is(err, errUnbindPending) {
			return "", "", "", err
		}
		return corev1beta1.WorkspacePending, reasonNotBound, fmt.Sprintf("No Profile binds the namespace %q. "+
			"Add the label %s=<profile> to the namespace, and add the namespace to spec.namespaces of that Profile.",
			ws.Namespace, corev1beta1.ProfileLabel), nil
	}
	// The template check comes before the key. A template that is not valid makes no key and no
	// pod. The controller does not change a StatefulSet that exists.
	want, err := r.mergedStatefulSet(ctx, ws, user)
	if err != nil && !isInvalidTemplate(err) {
		return "", "", "", err
	}
	if err != nil {
		// The registry also applies to the live key of a Workspace with a template that is not valid.
		if err := r.refuseLiveKey(ctx, ws); err != nil {
			return "", "", "", err
		}
		return failed, reasonInvalidPodTemplate, err.Error(), nil
	}
	pub, err := r.hostKey(ctx, ws)
	if err == nil {
		ws.Status.HostKey = pub
		err = r.applyConfigMap(ctx, ws)
	}
	// A suspend must stop the pod also if a different object has the ServiceAccount name, so a
	// suspended Workspace does not make or check its ServiceAccount. The StatefulSet then has 0
	// replicas, and a resume makes the ServiceAccount before the StatefulSet changes.
	if err == nil && !ws.Spec.Suspend {
		err = r.applyServiceAccount(ctx, ws)
	}
	var sts *appsv1.StatefulSet
	var refusal modelRefusal
	if err == nil {
		// The key comes before the StatefulSet: the pod mounts the Secret, and a suspend
		// blocks the key before the pod stops.
		err = r.applyKey(ctx, ws)
	}
	if err == nil && (ws.Spec.Suspend || ws.Spec.TestKeys == nil) {
		// A suspend stops the pod, and a removed opt-in removes the mount (#192).
		err = r.waitTestKeyBlocks(ctx, ws)
	}
	if err == nil {
		sts, err = r.applyStatefulSet(ctx, ws, want)
	}
	switch {
	case errors.Is(err, errTestKeysUnblocked):
		return corev1beta1.WorkspacePending, reasonTestKeysBlocking,
			"The pod changes after the gateway blocks each test key.", nil
	case errors.Is(err, errTestKeysPending):
		// A TestKey status change starts the next reconcile.
		return corev1beta1.WorkspacePending, "TestKeysRevoking",
			"The gateway removal completes after the revoke of each test key.", nil
	case errors.As(err, &refusal):
		return failed, refusal.reason, refusal.message, nil
	case errors.Is(err, errNotOwned):
		return failed, reasonNameConflict, "An object with a Workspace object name is not from this Workspace.", nil
	case permanent(err):
		logf.FromContext(ctx).Info("The API server refused a Workspace object", "reason", err.Error())
		return failed, reasonRefused, "The API server refused a Workspace object.", nil
	case err != nil:
		return "", "", "", err
	case ws.Spec.Suspend:
		return corev1beta1.WorkspaceSuspended, "Suspended", "The pod is stopped. The home PVC stays.", nil
	case sts.Status.ObservedGeneration >= sts.Generation && sts.Status.ReadyReplicas > 0:
		// The ready replica must come from the current StatefulSet spec.
		return corev1beta1.WorkspaceRunning, "PodReady", "The pod is ready for SSH.", nil
	default:
		return corev1beta1.WorkspacePending, reasonPodNotReady, "The pod is not ready.", nil
	}
}

func workspaceMeta(ws *corev1beta1.Workspace, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: name, Namespace: ws.Namespace,
		Labels: map[string]string{WorkspaceLabel: ws.Name},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ws,
			corev1beta1.GroupVersion.WithKind("Workspace"))},
	}
}

func hostKeySecretName(ws *corev1beta1.Workspace) string { return ws.Name + hostKeySecretSuffix }
func sshConfigMapName(ws *corev1beta1.Workspace) string  { return ws.Name + "-ssh" }
func workspaceServiceAccountName(ws *corev1beta1.Workspace) string {
	return "workspace-" + ws.Name
}

func (r *WorkspaceReconciler) applyServiceAccount(ctx context.Context, ws *corev1beta1.Workspace) error {
	name := workspaceServiceAccountName(ws)
	sa := &corev1.ServiceAccount{}
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: ws.Namespace, Name: name}, sa)
	if apierrors.IsNotFound(err) {
		return r.createOwned(ctx, ws, &corev1.ServiceAccount{
			ObjectMeta: workspaceMeta(ws, name), AutomountServiceAccountToken: new(false),
		})
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(sa, ws) {
		return errNotOwned
	}
	return nil
}

// hostKey makes the host key Secret one time only. It returns the public host key. The private
// key goes only to the Secret: never to a log, an event, the status or an error.
func (r *WorkspaceReconciler) hostKey(ctx context.Context, ws *corev1beta1.Workspace) (string, error) {
	s := &corev1.Secret{}
	name := hostKeySecretName(ws)
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: ws.Namespace, Name: name}, s)
	if apierrors.IsNotFound(err) {
		private, public, err := newHostKey()
		if err != nil {
			return "", err
		}
		s = &corev1.Secret{ObjectMeta: workspaceMeta(ws, name), Immutable: new(true),
			Data: map[string][]byte{hostKeyField: private, hostPubField: []byte(public)}}
		if err := r.Create(ctx, s); err != nil {
			return "", err
		}
		logf.FromContext(ctx).Info("Made the SSH host key", "secret", name)
		return public, nil
	}
	if err != nil {
		return "", err
	}
	if !metav1.IsControlledBy(s, ws) || len(s.Data[hostPubField]) == 0 {
		return "", errNotOwned
	}
	return string(s.Data[hostPubField]), nil
}

// applyConfigMap writes the valid keys of spec.sshPublicKeys to the ConfigMap. The kubelet
// updates the mounted file, so a key change does not restart the pod.
func (r *WorkspaceReconciler) applyConfigMap(ctx context.Context, ws *corev1beta1.Workspace) error {
	keys := ""
	if valid, _ := validKeys(ws.Spec.SSHPublicKeys); len(valid) > 0 {
		keys = strings.Join(valid, "\n") + "\n"
	}
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{Namespace: ws.Namespace, Name: sshConfigMapName(ws)}, cm)
	if apierrors.IsNotFound(err) {
		cm = &corev1.ConfigMap{ObjectMeta: workspaceMeta(ws, sshConfigMapName(ws)),
			Data: map[string]string{authorizedKeysField: keys}}
		return r.createOwned(ctx, ws, cm)
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(cm, ws) {
		return errNotOwned
	}
	if v, ok := cm.Data[authorizedKeysField]; ok && v == keys {
		return nil
	}
	cm.Data = map[string]string{authorizedKeysField: keys}
	return r.Update(ctx, cm)
}

// unbind stops the Workspace in a namespace that no Profile binds. It uses the order of a
// suspend: it blocks the gateway key first, then it scales the StatefulSet to 0. It makes no
// object. The home PVC stays.
func (r *WorkspaceReconciler) unbind(ctx context.Context, ws *corev1beta1.Workspace) error {
	secret, err := r.readKey(ctx, ws)
	if err != nil && !errors.Is(err, errNotOwned) {
		return err
	}
	if err := r.revokeKey(ctx, ws, secret); err != nil {
		return err
	}
	// The TestKey controller starts a revoke when it reads ProfileBound=False. Write that
	// condition before the stop, so a TestKey issue that the stop does not see also sees it (#192).
	// Without the opt-in, no TestKey issue can start.
	// The cache can show an old False after a fast unbind, bind and unbind. Thus read the
	// condition from the API server.
	if ws.Spec.TestKeys != nil {
		fresh := &corev1beta1.Workspace{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(ws), fresh); err != nil {
			return err
		}
		if meta.IsStatusConditionTrue(fresh.Status.Conditions, condProfileBound) {
			return errUnbindPending
		}
	}
	return r.stopPod(ctx, ws)
}

// applyHold sets the condition Held from the Holds with the action Stop. While it is True, the
// Workspace has no key and no pod, as with spec.suspend. The owner cannot clear it, because
// only the controller writes the status. A release removes it, and the Workspace starts again
// with a new key.
func (r *WorkspaceReconciler) applyHold(ctx context.Context, ws *corev1beta1.Workspace) error {
	if done, err := r.applyQuarantine(ctx, ws); done || err != nil {
		return err
	}
	h, err := stopHold(ctx, r.Client, corev1beta1.HoldTargetWorkspace, ws.Namespace, ws.Name, "")
	if err != nil {
		return err
	}
	if h == nil {
		meta.RemoveStatusCondition(&ws.Status.Conditions, corev1beta1.HoldHeld)
		return nil
	}
	if !heldWorkspace(ws) {
		holdEvent(r.Recorder, ws, h)
	}
	meta.SetStatusCondition(&ws.Status.Conditions, metav1.Condition{Type: corev1beta1.HoldHeld,
		Status: metav1.ConditionTrue, Reason: reasonStopped, ObservedGeneration: ws.Generation,
		Message: fmt.Sprintf("The Hold %s stops the Workspace.", h.Name)})
	return nil
}

// stopHeld stops a Workspace that a Hold stops. It blocks the key first, then it scales the
// StatefulSet to 0. It does not read the pod template, so a template that is not valid does not
// keep the pod. The home PVC stays.
func (r *WorkspaceReconciler) stopHeld(ctx context.Context, ws *corev1beta1.Workspace) (
	corev1beta1.WorkspacePhase, string, string, error) {
	secret, err := r.readKey(ctx, ws)
	if err != nil && !errors.Is(err, errNotOwned) {
		return "", "", "", err
	}
	if err := r.revokeKey(ctx, ws, secret); err != nil {
		return "", "", "", err
	}
	// The TestKey controller refuses an issue when it reads Held=True. As in unbind, write that
	// condition before the stop, so a TestKey issue that the stop does not see also sees it.
	if ws.Spec.TestKeys != nil {
		fresh := &corev1beta1.Workspace{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(ws), fresh); err != nil {
			return "", "", "", err
		}
		if !heldWorkspace(fresh) {
			return corev1beta1.WorkspacePending, reasonHeld, "The pod stops after the status records the Hold.", nil
		}
	}
	switch err := r.stopPod(ctx, ws); {
	case errors.Is(err, errTestKeysUnblocked):
		return corev1beta1.WorkspacePending, reasonTestKeysBlocking,
			"The pod stops after the gateway blocks each test key.", nil
	case errors.Is(err, errTestKeysPending):
		return corev1beta1.WorkspacePending, "TestKeysRevoking",
			"The gateway removal completes after the revoke of each test key.", nil
	case err != nil:
		return "", "", "", err
	}
	return corev1beta1.WorkspaceSuspended, reasonHeld, "A Hold stops the pod. The home PVC stays.", nil
}

// stopPod waits for the block of each TestKey, then scales the StatefulSet to 0. It makes no
// object.
func (r *WorkspaceReconciler) stopPod(ctx context.Context, ws *corev1beta1.Workspace) error {
	if err := r.waitTestKeyBlocks(ctx, ws); err != nil {
		return err
	}
	sts := &appsv1.StatefulSet{}
	err := r.Get(ctx, types.NamespacedName{Namespace: ws.Namespace, Name: ws.Name}, sts)
	if apierrors.IsNotFound(err) || (err == nil && !metav1.IsControlledBy(sts, ws)) {
		return nil
	}
	if err != nil {
		return err
	}
	want, err := r.mergedStatefulSet(ctx, ws, "")
	if err != nil {
		// The StatefulSet has 0 replicas, so the template makes no pod.
		want = r.statefulSet(ws, "")
	}
	_, err = r.applyStatefulSet(ctx, ws, want)
	return err
}

// applyStatefulSet makes the StatefulSet. It updates the pod template only if it is not the
// template of the controller, and the replicas if spec.suspend or the binding changed. The
// volumeClaimTemplates cannot change.
func (r *WorkspaceReconciler) applyStatefulSet(ctx context.Context, ws *corev1beta1.Workspace,
	want *appsv1.StatefulSet) (*appsv1.StatefulSet, error) {
	hash, err := templateHash(want.Spec.Template)
	if err != nil {
		return nil, err
	}
	metav1.SetMetaDataAnnotation(&want.ObjectMeta, templateHashAnnotation, hash)
	have := &appsv1.StatefulSet{}
	err = r.Get(ctx, types.NamespacedName{Namespace: ws.Namespace, Name: ws.Name}, have)
	if apierrors.IsNotFound(err) {
		return want, r.createOwned(ctx, ws, want)
	}
	if err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(have, ws) {
		return nil, errNotOwned
	}
	// The hash annotation records the last template of the controller. A changed hash finds
	// each change of the controller, also a removed field, volume, env value or annotation
	// (#192). DeepDerivative finds a manual edit of a field in want, and ignores the fields that
	// the API server sets as defaults. It also ignores an empty field in want, and accepts a list
	// in want that is the start of the list in have. The egress proxy owns hostAliases and
	// dnsConfig, thus the controller compares them exactly (#142). The volume names and the mount
	// names are also exact, thus a manual edit cannot add a volume or a mount.
	w, h := want.Spec.Template.Spec, have.Spec.Template.Spec
	sameTemplate := have.Annotations[templateHashAnnotation] == hash &&
		equality.Semantic.DeepDerivative(want.Spec.Template, have.Spec.Template) &&
		equality.Semantic.DeepEqual(w.HostAliases, h.HostAliases) &&
		equality.Semantic.DeepEqual(w.DNSConfig, h.DNSConfig) &&
		equality.Semantic.DeepEqual(volumeNames(w), volumeNames(h))
	if sameTemplate && have.Spec.Replicas != nil && *have.Spec.Replicas == *want.Spec.Replicas {
		return have, nil
	}
	if !sameTemplate {
		have.Spec.Template = want.Spec.Template
		metav1.SetMetaDataAnnotation(&have.ObjectMeta, templateHashAnnotation, hash)
	}
	have.Spec.Replicas = want.Spec.Replicas
	return have, r.Update(ctx, have)
}

// templateHashAnnotation is on the StatefulSet, not on the pod template. Thus a new hash does
// not restart the pod.
const templateHashAnnotation = "koodam.dev/template-hash"

// templateHash returns the sha256 of the JSON form of the pod template of the controller.
func templateHash(t corev1.PodTemplateSpec) (string, error) {
	b, err := json.Marshal(t)
	if err != nil {
		return "", fmt.Errorf("hash the pod template: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// volumeNames returns the volume names of pod, then the volume mount names of each container
// and each init container. A change of a list length changes the result.
func volumeNames(pod corev1.PodSpec) [][]string {
	containers := append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...)
	volumes := make([]string, 0, len(pod.Volumes))
	for _, v := range pod.Volumes {
		volumes = append(volumes, v.Name)
	}
	names := make([][]string, 0, 1+len(containers))
	names = append(names, volumes)
	for _, c := range containers {
		mounts := make([]string, 0, 1+len(c.VolumeMounts))
		mounts = append(mounts, c.Name)
		for _, m := range c.VolumeMounts {
			mounts = append(mounts, m.Name)
		}
		names = append(names, mounts)
	}
	return names
}

// createOwned creates o. If an object with the same name exists, the cache did not have it. Then
// createOwned reads it from the API server and returns errNotOwned if it is not from ws.
func (r *WorkspaceReconciler) createOwned(ctx context.Context, ws *corev1beta1.Workspace, o client.Object) error {
	err := r.Create(ctx, o)
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(o), o); err != nil {
		return err
	}
	if !metav1.IsControlledBy(o, ws) {
		return errNotOwned
	}
	return errors.New("the cache does not have the object yet")
}

// statefulSet makes the StatefulSet of the pod contract in issue #15. If user (the bound Profile)
// is empty, the StatefulSet has 0 replicas.
func (r *WorkspaceReconciler) statefulSet(ws *corev1beta1.Workspace, user string) *appsv1.StatefulSet {
	const home, ssh, globals, login = "home", "ssh", "globals", "login"
	image := ws.Spec.Image
	if image == "" {
		image = r.Image
	}
	replicas := int32(1)
	if ws.Spec.Suspend || user == "" {
		replicas = 0
	}
	storage := ws.Spec.Storage
	if storage.IsZero() {
		storage = resource.MustParse("20Gi")
	}
	labels := map[string]string{WorkspaceLabel: ws.Name}
	var storageClass *string
	if r.StorageClass != "" {
		storageClass = &r.StorageClass
	}
	volumes := []corev1.Volume{
		// One projected volume gives the 2 files of the contract. The kubelet updates the files.
		// The secret files are owner root, group fsGroup 1000, mode 0440. Thus sshd (uid 1000)
		// reads the host key, and sshd accepts the mode because the owner is not uid 1000.
		{Name: ssh, VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{
				{ConfigMap: &corev1.ConfigMapProjection{
					LocalObjectReference: corev1.LocalObjectReference{Name: sshConfigMapName(ws)},
					Items:                []corev1.KeyToPath{{Key: authorizedKeysField, Path: authorizedKeysField}}}},
				{Secret: &corev1.SecretProjection{
					LocalObjectReference: corev1.LocalObjectReference{Name: hostKeySecretName(ws)},
					Items: []corev1.KeyToPath{{Key: hostKeyField, Path: "host/" + hostKeyField,
						Mode: new(int32(0o440))}}}},
			}}}},
		{Name: globals, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: globalsConfigMap}, Optional: new(true)}}},
		{Name: login, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: loginSecret, Optional: new(true), DefaultMode: new(int32(0o440))}}},
	}
	container := corev1.Container{
		Name: workspaceContainer, Image: image,
		Ports: []corev1.ContainerPort{{Name: "ssh", ContainerPort: workspacePort, Protocol: corev1.ProtocolTCP}},
		// The probe has the API server defaults. If not, DeepDerivative sees a change in each
		// reconcile, and the controller updates the template each time.
		ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
			TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(workspacePort)}},
			TimeoutSeconds: 1, PeriodSeconds: 10, SuccessThreshold: 1, FailureThreshold: 3},
		VolumeMounts: []corev1.VolumeMount{
			{Name: home, MountPath: workspaceHome},
			{Name: ssh, MountPath: workspaceSSHDir, ReadOnly: true},
			{Name: globals, MountPath: workspaceGlobalsDir, ReadOnly: true},
			{Name: login, MountPath: workspaceLoginDir, ReadOnly: true},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot: new(true), RunAsUser: new(workspaceUser), RunAsGroup: new(workspaceUser),
			AllowPrivilegeEscalation: new(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{capabilityAll}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
	if hasGateway(ws) {
		// The gateway key is a file, not an env: sshd does not give its env to the SSH sessions.
		// The image exports the files in a login shell. The kubelet updates the files after a
		// key change, so a new login gets the new key.
		const gw = "gateway"
		volumes = append(volumes, corev1.Volume{Name: gw, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: gatewaySecretName(ws), DefaultMode: new(int32(0o440))}}})
		container.VolumeMounts = append(container.VolumeMounts,
			corev1.VolumeMount{Name: gw, MountPath: workspaceGatewayDir, ReadOnly: true})
	}
	if ws.Spec.TestKeys != nil {
		// The slot Secret of the active TestKey (#192). It is optional, so the pod starts with
		// no TestKey. The kubelet adds and removes the files when the slot changes.
		const tk = "test-gateway"
		volumes = append(volumes, corev1.Volume{Name: tk, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: testKeySecretName(ws.Name), Optional: new(true),
				DefaultMode: new(int32(0o440)), Items: testKeyItems()}}})
		container.VolumeMounts = append(container.VolumeMounts,
			corev1.VolumeMount{Name: tk, MountPath: workspaceTestGatewayDir, ReadOnly: true})
	}
	tmpl := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
		ServiceAccountName:           workspaceServiceAccountName(ws),
		AutomountServiceAccountToken: new(false),
		EnableServiceLinks:           new(false),
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot: new(true), RunAsUser: new(workspaceUser), RunAsGroup: new(workspaceUser),
			FSGroup:        new(workspaceUser),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Containers: []corev1.Container{container},
		Volumes:    volumes,
	}}
	addWorkspaceHarnesses(&tmpl.Spec, ws.Spec.Harnesses, r.InstallerImage)
	for _, name := range workspacePresetNames(ws.Spec.Harnesses) {
		if p, ok := harnessPresets[name]; ok {
			p.addWorkspace(&tmpl.Spec, r.PresetImages[p.imageFlag])
		}
	}
	addIdentity(&tmpl.ObjectMeta, "", user)
	r.Egress.annotate(&tmpl.ObjectMeta, hasGateway(ws), r.GatewayURL)
	sts := &appsv1.StatefulSet{ObjectMeta: workspaceMeta(ws, ws.Name), Spec: appsv1.StatefulSetSpec{
		Replicas: &replicas,
		Selector: &metav1.LabelSelector{MatchLabels: labels},
		Template: tmpl,
		VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
			ObjectMeta: metav1.ObjectMeta{Name: home, Labels: labels},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				StorageClassName: storageClass,
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: storage}},
			},
		}},
		// The home PVC stays after a scale to 0 and after a Workspace delete.
		PersistentVolumeClaimRetentionPolicy: &appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy{
			WhenDeleted: appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
			WhenScaled:  appsv1.RetainPersistentVolumeClaimRetentionPolicyType,
		},
	}}
	return sts
}

// workspacesIn returns a request for each Workspace in the namespace.
func (r *WorkspaceReconciler) workspacesIn(ctx context.Context, namespace string) []reconcile.Request {
	list := &corev1beta1.WorkspaceList{}
	if err := r.List(ctx, list, client.InNamespace(namespace)); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list the Workspaces", "namespace", namespace)
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for _, ws := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&ws)})
	}
	return reqs
}

// workspacesForNamespace maps a Namespace to its Workspaces. Thus a label change reconciles them.
func (r *WorkspaceReconciler) workspacesForNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.workspacesIn(ctx, obj.GetName())
}

// workspacesForProfile maps a Profile to the Workspaces in the namespaces that it lists. On an
// update, the handler calls it for the old and the new Profile. Thus a removed namespace is also
// reconciled.
func (r *WorkspaceReconciler) workspacesForProfile(ctx context.Context, obj client.Object) []reconcile.Request {
	p, ok := obj.(*corev1beta1.Profile)
	if !ok {
		return nil
	}
	var reqs []reconcile.Request
	for _, ns := range p.Spec.Namespaces {
		reqs = append(reqs, r.workspacesIn(ctx, ns)...)
	}
	return reqs
}

// deleteStarted is true if the update gives the object a deletionTimestamp.
func deleteStarted(e event.UpdateEvent) bool {
	if e.ObjectOld == nil || e.ObjectNew == nil {
		return false
	}
	return e.ObjectOld.GetDeletionTimestamp().IsZero() && !e.ObjectNew.GetDeletionTimestamp().IsZero()
}

// SetupWithManager sets up the controller with the Manager. It does not watch the Secrets,
// because the controller has no list or watch on Secrets. It watches the Namespaces and the
// Profiles, because they give the binding.
func (r *WorkspaceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1beta1.Workspace{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.ConfigMap{}).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.workspacesForNamespace)).
		// A status write of a Profile does not change the binding. Thus only a spec change or the
		// start of a delete reconciles the Workspaces. A create and a delete always pass.
		Watches(&corev1beta1.Profile{}, handler.EnqueueRequestsFromMapFunc(r.workspacesForProfile),
			builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{},
				predicate.Funcs{UpdateFunc: deleteStarted}))).
		// A TestKey revoke lets the Workspace delete continue (#192).
		Watches(&corev1beta1.TestKey{}, handler.EnqueueRequestsFromMapFunc(workspaceForTestKey)).
		Watches(&corev1beta1.Hold{},
			handler.EnqueueRequestsFromMapFunc(holdMapper(r.Client, corev1beta1.HoldTargetWorkspace, r.Namespaces))).
		Named("workspace").
		Complete(r)
}

// testKeyItems are the only fields of the slot Secret in the pod. A Secret with a different
// shape gives no other field to the pod.
func testKeyItems() []corev1.KeyToPath {
	fields := []string{testKeyValueField, testKeyAliasField, testKeyURLField, testKeyModelField, testKeyModelsField}
	items := make([]corev1.KeyToPath, 0, len(fields))
	for _, f := range fields {
		items = append(items, corev1.KeyToPath{Key: f, Path: f})
	}
	return items
}

func workspaceForTestKey(_ context.Context, obj client.Object) []reconcile.Request {
	k, ok := obj.(*corev1beta1.TestKey)
	if !ok {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: k.Namespace, Name: k.Spec.WorkspaceRef.Name}}}
}
