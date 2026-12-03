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
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/gateway"
	"github.com/mohanraj00/koodam/internal/podtemplate"
)

const (
	// workspaceFinalizer keeps the Workspace until the controller blocks its gateway key.
	workspaceFinalizer = "koodam.dev/workspace-gateway"
	// workspaceGatewayDir has one file for each field of the gateway Secret.
	workspaceGatewayDir = "/etc/koodam/gateway"
	// DefaultWorkspaceKeyTTL is the TTL of a Workspace key. The controller renews the key when
	// the last renew is older than TTL/4.
	DefaultWorkspaceKeyTTL = 24 * time.Hour

	// condGatewayKey tells the state of the gateway key. The reason "Revoking" is in the status
	// before the block, so a retry finishes the revoke and does not renew a blocked key.
	condGatewayKey    = "GatewayKey"
	reasonRevoking    = "Revoking"
	reasonRenewFailed = "RenewFailed"
)

func gatewaySecretName(ws *corev1beta1.Workspace) string { return ws.Name + gatewaySecretSuffix }

// gatewaySecretSuffix and hostKeySecretSuffix are the name suffixes of the Workspace Secrets.
const (
	gatewaySecretSuffix = podtemplate.GatewaySecretSuffix
	hostKeySecretSuffix = podtemplate.HostKeySecretSuffix
)

// wantKey is true if the pod must have a gateway key now.
func wantKey(ws *corev1beta1.Workspace) bool {
	return hasGateway(ws) && !ws.Spec.Suspend && !heldWorkspace(ws) && ws.DeletionTimestamp.IsZero()
}

// hasGateway is true if the Workspace has a gateway with a model. The CRD refuses a gateway
// with no model. The controller reads the first model, so it does the check again.
func hasGateway(ws *corev1beta1.Workspace) bool {
	return ws.Spec.Gateway != nil && len(ws.Spec.Gateway.ModelList()) > 0 &&
		!slices.Contains(ws.Spec.Gateway.ModelList(), "")
}

// modelsAnnotation is the models list of the key on the gateway Secret, as JSON. A model name
// is not a credential. The Secret is immutable, so a changed list gets a new key and a new
// Secret, as a changed model does.
const modelsAnnotation = "koodam.dev/gateway-models"

// keyModels gives back the models of the key of the Secret. A Secret from before the list has
// no annotation, and its key permits the one model of the Secret.
func keyModels(secret *corev1.Secret) []string {
	var models []string
	if json.Unmarshal([]byte(secret.Annotations[modelsAnnotation]), &models) == nil && len(models) > 0 {
		return models
	}
	return []string{string(secret.Data[modelField])}
}

func (r *WorkspaceReconciler) keyTTL() time.Duration {
	if r.KeyTTL > 0 {
		return r.KeyTTL
	}
	return DefaultWorkspaceKeyTTL
}

// readKey reads the gateway Secret. It returns nil if there is no Secret, and errNotOwned if
// the Secret is not from ws.
func (r *WorkspaceReconciler) readKey(ctx context.Context, ws *corev1beta1.Workspace) (*corev1.Secret, error) {
	s := &corev1.Secret{}
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: ws.Namespace, Name: gatewaySecretName(ws)}, s)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(s, ws) || len(s.Data[keyField]) == 0 {
		return nil, errNotOwned
	}
	return s, nil
}

// applyKey makes or renews the gateway key if the pod must have one. Otherwise it revokes the
// key. It runs before the StatefulSet changes, so a suspend blocks the key before the pod stops.
// The key value goes only to the Secret: never to a log, an event, the status or an error.
func (r *WorkspaceReconciler) applyKey(ctx context.Context, ws *corev1beta1.Workspace) error {
	if ws.Spec.Gateway == nil && ws.Status.KeyHash == "" && !controllerutil.ContainsFinalizer(ws, workspaceFinalizer) {
		return nil
	}
	secret, err := r.readKey(ctx, ws)
	owned := !errors.Is(err, errNotOwned)
	if owned && err != nil {
		return err
	}
	key := ""
	var models []string
	if secret != nil {
		key, models = string(secret.Data[keyField]), keyModels(secret)
	}
	c := meta.FindStatusCondition(ws.Status.Conditions, condGatewayKey)
	revoking := c != nil && c.Reason == reasonRevoking
	g := ws.Spec.Gateway
	stale := revoking || (ws.Status.KeyHash != "" && gateway.HashKey(key) != ws.Status.KeyHash) ||
		(hasGateway(ws) && key != "" && !slices.Equal(models, g.ModelList()))
	// The refusal and the renew use one time, so the two get the same permitted models.
	now := r.now()
	refusal := r.modelRefusal(ws, stale, now)
	if !wantKey(ws) || stale || refusal != nil {
		if err := r.revokeKey(ctx, ws, secret); err != nil {
			return err
		}
		if !wantKey(ws) {
			return r.releaseKey(ctx, ws)
		}
		if refusal != nil {
			meta.SetStatusCondition(&ws.Status.Conditions, metav1.Condition{Type: condGatewayKey,
				Status: metav1.ConditionFalse, Reason: refusal.reason, Message: refusal.message,
				ObservedGeneration: ws.Generation})
			return *refusal
		}
		key = ""
	}
	if !owned {
		return errNotOwned
	}
	if controllerutil.AddFinalizer(ws, workspaceFinalizer) {
		if err := r.updateMeta(ctx, ws); err != nil {
			return err
		}
	}
	if key, err = r.writeKeySecret(ctx, ws, secret, key); err != nil {
		return err
	}
	if ws.Status.KeyHash == "" {
		// Write the hash before the key exists, so that a revoke can always find the key.
		hash := gateway.HashKey(key)
		ws.Status.KeyAlias = fmt.Sprintf("ws-%s-%s-%s", ws.Namespace, ws.Name, hash[:8])
		ws.Status.KeyHash = hash
		if err := r.Status().Update(ctx, ws); err != nil {
			return err
		}
	}
	r.renewKey(ctx, ws, key, now)
	return nil
}

// modelRefusal gives the refusal of the registry for the models of ws, or nil. A new key needs each
// model. A live key stays while the registry permits one of its models or more, and renewKey
// removes the other models from it.
func (r *WorkspaceReconciler) modelRefusal(ws *corev1beta1.Workspace, stale bool, now time.Time) *modelRefusal {
	if !wantKey(ws) {
		return nil
	}
	permitted, reason, message := r.Models.Check(ws.Namespace, ws.Spec.Gateway.ModelList(), now)
	if reason == "" || (len(permitted) > 0 && !stale && ws.Status.KeyHash != "") {
		return nil
	}
	return &modelRefusal{reason: reason, message: message}
}

// refuseLiveKey revokes the live key of ws if the registry refuses a model of the key. It is for a
// Workspace with a pod template that is not valid: applyKey does not run for it, and the pod keeps
// the key.
func (r *WorkspaceReconciler) refuseLiveKey(ctx context.Context, ws *corev1beta1.Workspace) error {
	if r.Models == nil || ws.Status.KeyHash == "" {
		return nil
	}
	secret, err := r.readKey(ctx, ws)
	if err != nil && !errors.Is(err, errNotOwned) {
		return err
	}
	models, err := r.liveKeyModels(ctx, ws, secret)
	if err != nil {
		return err
	}
	_, reason, message := r.Models.Check(ws.Namespace, models, r.now())
	if reason == "" {
		return nil
	}
	if err := r.revokeKey(ctx, ws, secret); err != nil {
		return err
	}
	meta.SetStatusCondition(&ws.Status.Conditions, metav1.Condition{Type: condGatewayKey,
		Status: metav1.ConditionFalse, Reason: reason, Message: message, ObservedGeneration: ws.Generation})
	return nil
}

// liveKeyModels gives the models of the live key of ws. A namespace user can change the
// annotation of the Secret, so the models come from memory or from the gateway (#632). If the
// gateway has no key, or the Secret does not have the key, they come from the spec.
func (r *WorkspaceReconciler) liveKeyModels(ctx context.Context, ws *corev1beta1.Workspace,
	secret *corev1.Secret) ([]string, error) {
	if models, ok := r.Models.knownKeyModels(ws.Status.KeyHash); ok {
		return models, nil
	}
	if secret != nil {
		if key := string(secret.Data[keyField]); gateway.HashKey(key) == ws.Status.KeyHash {
			models, err := r.Models.keyModels(ctx, r.Gateway, ws.Status.KeyHash, key)
			if !errors.Is(err, gateway.ErrKeyNotFound) {
				return models, err
			}
		}
	}
	if hasGateway(ws) {
		return ws.Spec.Gateway.ModelList(), nil
	}
	return nil, nil
}

// retireModels gives the models for the retirement timer of the key of ws at the time now: the
// models of the key, or the models of the spec that the registry permits at now.
func (r *WorkspaceReconciler) retireModels(ws *corev1beta1.Workspace, now time.Time) []string {
	if models, ok := r.Models.knownKeyModels(ws.Status.KeyHash); ok {
		return models
	}
	permitted, _, _ := r.Models.Check(ws.Namespace, ws.Spec.Gateway.ModelList(), now)
	return permitted
}

// writeKeySecret makes the gateway Secret if key is empty, with a new key. The gateway URL
// changes if the egress proxy goes on or off. Then the key stays, and the controller makes the
// immutable Secret again with the same key and the new URL (#142). It returns the key.
func (r *WorkspaceReconciler) writeKeySecret(ctx context.Context, ws *corev1beta1.Workspace,
	secret *corev1.Secret, key string) (string, error) {
	moved := key != "" && string(secret.Data[baseURLField]) != r.GatewayURL
	if key != "" && !moved {
		return key, nil
	}
	if moved {
		// The UID precondition stops the delete if the Secret changed after the read.
		uid := secret.UID
		if err := r.Delete(ctx, secret, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
			return "", err
		}
	} else {
		var err error
		if key, err = gateway.NewKeyValue(); err != nil {
			return "", err
		}
	}
	models := ws.Spec.Gateway.ModelList()
	list, err := json.Marshal(models)
	if err != nil {
		return "", err
	}
	s := &corev1.Secret{ObjectMeta: workspaceMeta(ws, gatewaySecretName(ws)), Immutable: new(true),
		StringData: gatewayEnv(r.GatewayURL, models[0], key)}
	metav1.SetMetaDataAnnotation(&s.ObjectMeta, modelsAnnotation, string(list))
	return key, r.Create(ctx, s)
}

// renewKey renews the key if the last renew is older than TTL/4. If the gateway has no key, it
// makes the key. It writes the result to the condition GatewayKey and returns no error, so the
// pod apply continues.
func (r *WorkspaceReconciler) renewKey(ctx context.Context, ws *corev1beta1.Workspace, key string, now time.Time) {
	g := ws.Spec.Gateway
	all := g.ModelList()
	// The registry can refuse a model of a live key after the key exists. The key keeps the
	// permitted models only.
	models, _, _ := r.Models.Check(ws.Namespace, all, now)
	narrow := r.Models.mustSend(ws.Status.KeyHash, all, models)
	spec := gateway.KeySpec{Value: key, Alias: ws.Status.KeyAlias, Model: models[0], Models: models[1:],
		Budget: g.BudgetPerDay.AsApproximateFloat64(), BudgetPeriod: 24 * time.Hour, TTL: r.keyTTL(),
		Metadata: map[string]string{metaUID: string(ws.UID), metaNamespace: ws.Namespace, "workspace": ws.Name}}
	if !narrow && r.untilRenew(ws.Status.KeyHash) > 0 {
		return
	}
	// A renew of a key that is not in the gateway, after a crash before CreateKey, makes the key.
	err := r.Gateway.RenewKey(ctx, spec)
	if errors.Is(err, gateway.ErrKeyNotFound) {
		err = r.Gateway.CreateKey(ctx, spec)
	}
	cond := metav1.Condition{Type: condGatewayKey, Status: metav1.ConditionTrue, Reason: "Active",
		Message: "The gateway key is ready.", ObservedGeneration: ws.Generation}
	if err != nil {
		// Do not stop the pod apply: the key stays valid until its TTL ends. Reconcile returns an
		// error after the status update, so the controller tries again with a backoff.
		logf.FromContext(ctx).Info("The renew of the gateway key failed", "keyAlias", ws.Status.KeyAlias,
			"reason", err.Error())
		cond.Status, cond.Reason = metav1.ConditionFalse, reasonRenewFailed
		cond.Message = "The renew of the gateway key failed. The controller tries again."
		// The gateway can have the old models or the new models.
		r.Models.forgetKey(ws.Status.KeyHash)
	} else {
		r.setRenewed(ws.Status.KeyHash)
		if len(models) < len(all) {
			r.Models.setSent(ws.Status.KeyHash, models)
		}
		r.Models.setKeyModels(ws.Status.KeyHash, models)
	}
	meta.SetStatusCondition(&ws.Status.Conditions, cond)
}

// errRenewFailed is the Reconcile error after a failed renew. It gives the backoff of the
// controller. It does not contain the key.
var errRenewFailed = errors.New("the renew of the gateway key failed")

// untilRenew returns the time until the next renew of the key with this hash. The time of the
// last renew is in memory only, by the key hash. Thus a new key has no entry, and after a
// restart the controller renews each key one time. The hash is not a credential.
func (r *WorkspaceReconciler) untilRenew(hash string) time.Duration {
	r.renewMu.Lock()
	defer r.renewMu.Unlock()
	last, ok := r.renewed[hash]
	if !ok {
		return 0
	}
	return max(0, last.Add(r.keyTTL()/4).Sub(r.now()))
}

func (r *WorkspaceReconciler) setRenewed(hash string) {
	r.renewMu.Lock()
	defer r.renewMu.Unlock()
	if r.renewed == nil {
		r.renewed = map[string]time.Time{}
	}
	r.renewed[hash] = r.now()
}

func (r *WorkspaceReconciler) forgetRenewed(hash string) {
	r.renewMu.Lock()
	defer r.renewMu.Unlock()
	delete(r.renewed, hash)
}

func (r *WorkspaceReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// updateMeta writes the finalizers. It keeps the status in memory, which Reconcile writes later,
// because Update gives back the status of the API server.
func (r *WorkspaceReconciler) updateMeta(ctx context.Context, ws *corev1beta1.Workspace) error {
	st := ws.Status.DeepCopy()
	err := r.Update(ctx, ws)
	ws.Status = *st
	return err
}

// revokeKey blocks the key first, then reads the usage, deletes the Secret and clears the key
// from the status. secret is the gateway Secret of ws, or nil. Each step can run again.
func (r *WorkspaceReconciler) revokeKey(ctx context.Context, ws *corev1beta1.Workspace, secret *corev1.Secret) error {
	hash := ws.Status.KeyHash
	if hash == "" && secret != nil {
		// The Secret exists, but the status write before CreateKey did not complete.
		hash = gateway.HashKey(string(secret.Data[keyField]))
	}
	if hash == "" {
		return nil
	}
	cond := metav1.Condition{Type: condGatewayKey, Status: metav1.ConditionFalse, Reason: reasonRevoking,
		Message: "The revoke of the gateway key started.", ObservedGeneration: ws.Generation}
	if c := meta.FindStatusCondition(ws.Status.Conditions, condGatewayKey); c == nil || c.Reason != reasonRevoking {
		meta.SetStatusCondition(&ws.Status.Conditions, cond)
		if err := r.Status().Update(ctx, ws); err != nil {
			return err
		}
	}
	if err := r.Gateway.BlockKey(ctx, hash); err != nil {
		return err
	}
	r.forgetRenewed(hash)
	r.Models.forgetKey(hash)
	cond.Reason, cond.Message = "Revoked", "The gateway key is blocked and its Secret is deleted."
	u, err := r.Gateway.Usage(ctx, hash)
	switch {
	case errors.Is(err, gateway.ErrKeyNotFound):
		cond.Message = "The gateway had no key for this Workspace."
	case errors.Is(err, gateway.ErrSpendNotSettled), err == nil:
		if err != nil {
			cond.Message += spendNotSettledNote
		}
		ws.Status.Usage = &corev1beta1.WorkspaceUsage{Spend: strconv.FormatFloat(u.Spend, 'f', -1, 64),
			Calls: u.Calls, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
			Source: corev1beta1.UsageFromGateway}
	default:
		return err
	}
	if secret != nil {
		// The UID precondition stops the delete if the Secret changed after the read.
		uid := secret.UID
		if err := r.Delete(ctx, secret, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	logf.FromContext(ctx).Info("Revoked the gateway key", "keyAlias", ws.Status.KeyAlias)
	ws.Status.KeyAlias, ws.Status.KeyHash = "", ""
	meta.SetStatusCondition(&ws.Status.Conditions, cond)
	return r.Status().Update(ctx, ws)
}

// releaseKey removes the finalizer after a Workspace delete or a gateway removal. The Workspace
// stays until each of its TestKeys is revoked (#192).
func (r *WorkspaceReconciler) releaseKey(ctx context.Context, ws *corev1beta1.Workspace) error {
	if hasGateway(ws) && ws.DeletionTimestamp.IsZero() {
		return nil
	}
	pending, err := r.testKeysPending(ctx, ws, testKeyRevoked)
	if err != nil {
		return err
	}
	if pending {
		return errTestKeysPending
	}
	if controllerutil.RemoveFinalizer(ws, workspaceFinalizer) {
		return r.updateMeta(ctx, ws)
	}
	return nil
}

// errTestKeysPending stops the finalizer removal while a TestKey of the Workspace has a key.
var errTestKeysPending = errors.New("a TestKey of the Workspace is not revoked yet")

// errTestKeysUnblocked stops a pod stop or a mount removal while a TestKey of the Workspace
// has a key that the gateway did not block yet. Revoke first: the block comes before the stop.
var errTestKeysUnblocked = errors.New("a TestKey of the Workspace is not blocked yet")

// waitTestKeyBlocks returns errTestKeysUnblocked while a TestKey of ws has a key that is not
// blocked. A suspend, an unbind and a removed opt-in also start the TestKey revoke.
func (r *WorkspaceReconciler) waitTestKeyBlocks(ctx context.Context, ws *corev1beta1.Workspace) error {
	pending, err := r.testKeysPending(ctx, ws, testKeyBlocked)
	if err == nil && pending {
		err = errTestKeysUnblocked
	}
	return err
}

// errUnbindPending stops the pod stop of an unbind until the status has ProfileBound=False.
// The status write starts a new reconcile.
var errUnbindPending = errors.New("the status does not show the unbind yet")

// testKeyRevoked is true if the TestKey has a revoke time.
func testKeyRevoked(k *corev1beta1.TestKey) bool { return k.Status.RevokedAt != nil }

// testKeyBlocked is true if the gateway blocked the key of the TestKey.
func testKeyBlocked(k *corev1beta1.TestKey) bool {
	c := meta.FindStatusCondition(k.Status.Conditions, condActive)
	return testKeyRevoked(k) || (c != nil && (c.Reason == reasonTKBlocked || c.Reason == reasonTKRevoked))
}

// testKeysPending is true if a TestKey of ws has a recorded key and done is false for it. The
// TestKey controller blocks and revokes these keys, because it watches the Workspace. The list
// is not from the cache: a cached TestKey can show no hash after the gateway has its key.
func (r *WorkspaceReconciler) testKeysPending(ctx context.Context, ws *corev1beta1.Workspace,
	done func(*corev1beta1.TestKey) bool) (bool, error) {
	list := &corev1beta1.TestKeyList{}
	if err := r.APIReader.List(ctx, list, client.InNamespace(ws.Namespace)); err != nil {
		return false, err
	}
	for i := range list.Items {
		k := &list.Items[i]
		if k.Spec.WorkspaceRef.Name == ws.Name && k.Status.KeyHash != "" && !done(k) {
			return true, nil
		}
	}
	return false, nil
}
