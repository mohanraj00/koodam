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
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/agentingress"
	"github.com/mohanraj00/koodam/internal/gateway"
	"github.com/mohanraj00/koodam/internal/harness"
	"github.com/mohanraj00/koodam/internal/outputdigest"
)

const (
	// spendNotSettledNote goes after a revoke message when the spend did not settle.
	spendNotSettledNote = " The spend did not settle, so the usage can be low."
	// finalizer keeps the Agent until the controller revokes the key.
	finalizer = "koodam.dev/revoke"
	// agentLabel is on each object that the controller makes for an Agent.
	agentLabel = "koodam.dev/agent"
	// keyField is the Secret field with the key value.
	keyField = "ANTHROPIC_AUTH_TOKEN"
	// openAIKeyField is the Secret field with the key value for Codex.
	openAIKeyField = "OPENAI_API_KEY"
	// modelField is the Secret field with the model name.
	modelField = "ANTHROPIC_MODEL"

	// DefaultJobTTLSeconds is the default time that the controller keeps a run Job after it ends (24 h).
	DefaultJobTTLSeconds = 86400
	// MinJobTTLSeconds is the minimum Job TTL. It gives a user the time to read the pod log.
	MinJobTTLSeconds = 60

	condProvisioned = "Provisioned"
	condRevoked     = "Revoked"
)

// ceiling is the most that a run Role can grant. It must match config/rbac/agent_ceiling_role.yaml.
// The API server compares a Role with all the permissions of the controller, which are wider than
// the ceiling. Thus the controller compares the rules with the ceiling before it makes a key.
var ceiling = rbacv1.PolicyRule{
	APIGroups: []string{""},
	Resources: []string{"pods", "pods/log", "configmaps", "events"},
	Verbs:     []string{"get", "list", "watch"},
}

// errNotOwned is the error when an object with the run name is not from this Agent.
var errNotOwned = errors.New("an object with the run name is not from this Agent")

// errNoAPIReader is the error when the reconciler has no API reader. The controller does not use
// the cache for the Agent, so it does nothing without the reader.
var errNoAPIReader = errors.New("the Agent controller has no API reader")

// AgentReconciler reconciles an Agent object. It keeps no state in memory. The status has the key
// hash, so a restart of the controller can revoke a run that it did not provision.
type AgentReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// APIReader reads the Agent and the run objects directly. Thus the controller does not use an
	// old cached Agent, and it does not cache all the run objects.
	APIReader client.Reader
	Gateway   gateway.Gateway
	// Models is the model registry. If it is nil, each model is permitted.
	Models *ModelPolicy
	// GatewayURL is the gateway address for the agent pods.
	GatewayURL string
	// Egress sends the egress of the run pods through the egress proxy.
	Egress EgressProxy
	// EgressTotals reads the egress bytes of a run from the egress proxy at the revoke. If it is
	// nil, the ledger of a SpendBudget with egressBytes counts no egress bytes.
	EgressTotals EgressTotals
	// Grace is added to deadlineSeconds to give the key TTL.
	Grace time.Duration
	// InstallerImage has /harness-install. The run pod uses it as an init container if the Agent
	// has a harness. If it is empty, an Agent with a harness fails.
	InstallerImage string
	// PresetImages gives the data images by flag name.
	PresetImages map[string]string
	// JobTTL is the time in seconds that the controller keeps a run Job and its pods after the Job
	// ends. If it is 0 or less, the controller uses DefaultJobTTLSeconds.
	JobTTL int32
	// IngressEnabled lets the controller provision a new Agent that sets spec.ingressPort. If it is
	// false, such an Agent with no key hash in its status waits. An Agent with a stored key hash can
	// recover with each value, and the revoke at the run end or at the delete does not use this field.
	IngressEnabled bool
	// Now gives the time for the period of a SpendBudget. If it is nil, the controller uses time.Now.
	Now func() time.Time
	// BudgetRetry is the most time that a run waits for a SpendBudget before a new check. If it is 0
	// or less, the controller uses DefaultBudgetRetry.
	BudgetRetry time.Duration
	// Recorder writes the event of a stop by a Hold. If it is nil, the controller writes no event.
	Recorder events.EventRecorder
	// Namespaces are the namespaces that the manager watches. An empty list is each namespace. A
	// Hold maps only to the workloads of these namespaces (#185).
	Namespaces []string
}

// +kubebuilder:rbac:groups=core.koodam.dev,resources=agents,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=core.koodam.dev,resources=agents/status,verbs=update
// +kubebuilder:rbac:groups=core.koodam.dev,resources=agents/finalizers,verbs=update
// +kubebuilder:rbac:groups=core.koodam.dev,resources=approvalrecords,verbs=list;watch
// +kubebuilder:rbac:groups=core.koodam.dev,resources=spendbudgets,verbs=get;list;watch
// +kubebuilder:rbac:groups=core.koodam.dev,resources=spendbudgets/status,verbs=update
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;create;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=list;patch
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;create;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;create;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;create;delete

// Reconcile provisions a run for a new Agent. It revokes the run when the Job ends, when the
// provision fails, or when the Agent is deleted.
func (r *AgentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// Read the Agent from the API server, not from the cache. A cached Agent can have an old UID,
	// phase or key hash.
	if r.APIReader == nil {
		return ctrl.Result{}, errNoAPIReader
	}
	a := &corev1beta1.Agent{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, a); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if handled, err := r.applyQuarantine(ctx, a); handled {
		return ctrl.Result{}, err
	}
	ended := a.Status.Phase == corev1beta1.AgentSucceeded || a.Status.Phase == corev1beta1.AgentFailed
	if (ended || !a.DeletionTimestamp.IsZero()) && !controllerutil.ContainsFinalizer(a, finalizer) {
		if ended && a.DeletionTimestamp.IsZero() {
			return r.deleteEndedJob(ctx, a)
		}
		return ctrl.Result{}, nil
	}
	var hold *corev1beta1.Hold
	if !ended && a.DeletionTimestamp.IsZero() {
		h, err := stopHold(ctx, r.Client, corev1beta1.HoldTargetAgent, a.Namespace, a.Name, "")
		if err != nil {
			return ctrl.Result{}, err
		}
		hold = h
	}
	switch {
	case !a.DeletionTimestamp.IsZero():
		return ctrl.Result{}, r.fail(ctx, a, corev1beta1.AgentFailed, "AgentDeleted")
	case ended:
		// A revoke started before and did not complete.
		return ctrl.Result{}, r.revoke(ctx, a)
	case hold != nil:
		// A Hold stops the run, also a run that waits. The revoke blocks the key before it deletes
		// the Job. The run does not start again after the release.
		holdEvent(r.Recorder, a, hold)
		return ctrl.Result{}, r.fail(ctx, a, corev1beta1.AgentFailed, reasonStopped)
	case r.ingressPaused(a):
		// The pause comes before the Running case, because a Running phase with no key hash is not an
		// enrolled run attempt. The controller makes no finalizer, Secret, key or Job, and it keeps the
		// objects that are there. The manager reads all the Agents again when it starts with the
		// ingress enabled.
		logf.FromContext(ctx).Info("The Agent ingress is disabled, so the run waits")
		return ctrl.Result{}, nil
	case a.Status.Phase == corev1beta1.AgentRunning:
		// Read the Job from the API server, as the Agent. A Job that is not in the cache yet must not
		// fail the run.
		job := &batchv1.Job{}
		err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: runName(a)}, job)
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, r.fail(ctx, a, corev1beta1.AgentFailed, "JobMissing")
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		if !metav1.IsControlledBy(job, a) {
			// A different Job has the run name. Its result is not the result of this run.
			return ctrl.Result{}, r.fail(ctx, a, corev1beta1.AgentFailed, reasonNameConflict)
		}
		phase, reason, done := jobEnd(job)
		changed := setJobTimes(a, job)
		guardWait, guarded, err := r.startGuardState(ctx, a, job, phase, done)
		if err != nil {
			return ctrl.Result{}, err
		}
		changed = changed || guarded
		if done {
			// fail writes the times in the same status update as the end phase, before the revoke.
			return ctrl.Result{}, r.fail(ctx, a, phase, reason)
		}
		res, stop, err := r.narrowKey(ctx, a)
		if stop || err != nil {
			return res, err
		}
		res.RequeueAfter = sooner(res.RequeueAfter, guardWait)
		if changed {
			return res, r.Status().Update(ctx, a)
		}
		return res, nil
	default:
		err := r.provision(ctx, a)
		if wait, ok := errors.AsType[budgetWait](err); ok {
			return ctrl.Result{RequeueAfter: wait.after}, nil
		}
		if wait, ok := errors.AsType[approvalWait](err); ok {
			return ctrl.Result{RequeueAfter: wait.after}, nil
		}
		return ctrl.Result{}, err
	}
}

// ingressPaused is true if the ingress is disabled, a sets spec.ingressPort and the status of a has
// no key hash. The controller writes the hash before each CreateKey, so the hash enrolls a run
// attempt. It does not show that the key or the Job exists. A finalizer, a Secret with the run name
// or a Running phase alone does not enroll a run.
func (r *AgentReconciler) ingressPaused(a *corev1beta1.Agent) bool {
	return !r.IngressEnabled && a.Spec.IngressPort != nil && a.Status.KeyHash == ""
}

func runName(a *corev1beta1.Agent) string { return "kd-" + a.Name }

func jobEnd(job *batchv1.Job) (corev1beta1.AgentPhase, string, bool) {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			return corev1beta1.AgentSucceeded, "JobComplete", true
		case batchv1.JobFailed:
			return corev1beta1.AgentFailed, "JobFailed", true
		}
	}
	return "", "", false
}

// setJobTimes copies the start time and the end time of the Job to the Agent status. It sets
// each time one time only. It returns true if it changed the status.
func setJobTimes(a *corev1beta1.Agent, job *batchv1.Job) bool {
	changed := false
	if a.Status.StartedAt == nil && job.Status.StartTime != nil {
		a.Status.StartedAt = job.Status.StartTime.DeepCopy()
		changed = true
	}
	if a.Status.CompletedAt == nil {
		if end := jobEndTime(job); end != nil {
			a.Status.CompletedAt = end
			changed = true
		}
	}
	return changed
}

// jobEndTime returns the completion time of the Job. For a failed Job, it returns the time of
// the Failed condition. It returns nil if the Job did not end.
func jobEndTime(job *batchv1.Job) *metav1.Time {
	if job.Status.CompletionTime != nil {
		return job.Status.CompletionTime.DeepCopy()
	}
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return c.LastTransitionTime.DeepCopy()
		}
	}
	return nil
}

// invalid returns a message if the controller cannot make the run. It does no API call.
func invalid(a *corev1beta1.Agent) string {
	if h := a.Spec.Harness; h != nil && unknownPreset(*h) {
		return msgUnknownPreset
	}
	if len(runName(a)) > validation.DNS1123LabelMaxLength {
		return "The Agent name is too long for the run Job. Use 60 characters or fewer."
	}
	// The admission webhook does this check first. The error has fixed text with no Agent value.
	if err := agentingress.CheckSpec(a.Spec); err != nil {
		return err.Error()
	}
	if !inCeiling(a.Spec.Rules) {
		return "A rule is not in the agent-ceiling ClusterRole."
	}
	// A budget of zero or less would give a reservation that adds room to the period budget.
	if a.Spec.Budget.Sign() <= 0 {
		return "spec.budget must be more than zero."
	}
	// The CRD has this rule. The controller reads the first model, so it does the check again.
	if (a.Spec.Model == "") == (len(a.Spec.Models) == 0) || slices.Contains(a.Spec.Models, "") {
		return "Set spec.model or spec.models, and not the two."
	}
	if h := a.Spec.Harness; h != nil {
		for _, name := range h.Plugins {
			if msg := harnessPresets[name].agentError(a); msg != "" {
				return msg
			}
		}
	}
	return ""
}

// permanent is true for an API error that a retry cannot fix: a 4xx status other than a
// conflict, a timeout or a rate limit.
func permanent(err error) bool {
	var s apierrors.APIStatus
	if !errors.As(err, &s) {
		return false
	}
	code := s.Status().Code
	return code >= 400 && code < 500 && code != http.StatusConflict &&
		code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}

func runMeta(a *corev1beta1.Agent) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: runName(a), Namespace: a.Namespace,
		Labels: map[string]string{agentLabel: a.Name},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(a,
			corev1beta1.GroupVersion.WithKind("Agent"))},
	}
}

// getOwned reads the run object of this kind into o. It returns false if there is no object.
// It returns errNotOwned if the object is not controlled by this Agent.
func (r *AgentReconciler) getOwned(ctx context.Context, a *corev1beta1.Agent, o client.Object) (bool, error) {
	err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: runName(a)}, o)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !metav1.IsControlledBy(o, a) {
		return true, errNotOwned
	}
	return true, nil
}

// runKey reads the key value from the run Secret. It returns "" if there is no Secret.
func (r *AgentReconciler) runKey(ctx context.Context, a *corev1beta1.Agent) (string, error) {
	s := &corev1.Secret{}
	found, err := r.getOwned(ctx, a, s)
	if !found || err != nil {
		return "", err
	}
	if len(s.Data[keyField]) == 0 {
		return "", errNotOwned
	}
	return string(s.Data[keyField]), nil
}

// sameRun is true if have, an object that exists with the run name, is the object that the
// controller makes for this Agent.
func (r *AgentReconciler) sameRun(ctx context.Context, a *corev1beta1.Agent, want client.Object) (bool, error) {
	have := reflect.New(reflect.TypeOf(want).Elem()).Interface().(client.Object)
	if _, err := r.getOwned(ctx, a, have); errors.Is(err, errNotOwned) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	switch w := want.(type) {
	case *rbacv1.Role:
		return equality.Semantic.DeepEqual(w.Rules, have.(*rbacv1.Role).Rules), nil
	case *rbacv1.RoleBinding:
		h := have.(*rbacv1.RoleBinding)
		return w.RoleRef == h.RoleRef && equality.Semantic.DeepEqual(w.Subjects, h.Subjects), nil
	}
	return true, nil
}

// costGroupCheck checks the cost group one time, before the key exists. It gives the message and
// the reason of a value that is not allowed, or an empty message.
func (r *AgentReconciler) costGroupCheck(ctx context.Context, a *corev1beta1.Agent, value, reason string) (
	string, string, error) {
	if a.Status.KeyHash != "" {
		return "", reason, nil
	}
	msg, err := costGroupMessage(ctx, r.APIReader, a.Namespace, value)
	if err != nil || msg == "" {
		return "", reason, err
	}
	return msg, reasonCostGroupNotAllowed, nil
}

// refusal checks the cost group with costGroupCheck, then the models with the registry. It gives
// the message and the reason of a refusal, or an empty message.
func (r *AgentReconciler) refusal(ctx context.Context, a *corev1beta1.Agent, value, reason string) (
	string, string, error) {
	msg, reason, err := r.costGroupCheck(ctx, a, value, reason)
	if err != nil || msg != "" {
		return msg, reason, err
	}
	if _, why, m := r.Models.Check(a.Namespace, a.Spec.ModelList(), r.now()); why != "" {
		return m, why, nil
	}
	return "", reason, nil
}

// admit first holds a run that waits for an approval. Then it adds the finalizer and reserves the
// run budget in the period budget of the namespace. The reservation comes after the finalizer, so
// that a delete releases it, and before the key. If the run must wait, admit gives an approvalWait
// or a budgetWait error. It is true if it ended the run.
func (r *AgentReconciler) admit(ctx context.Context, a *corev1beta1.Agent) (bool, error) {
	if stop, err := r.awaitApproval(ctx, a); err != nil || stop {
		return stop, err
	}
	if controllerutil.AddFinalizer(a, finalizer) {
		if err := r.Update(ctx, a); err != nil {
			return false, err
		}
	}
	if admitted(a) {
		return false, nil
	}
	if a.Status.KeyHash != "" {
		return r.admitKeyBeforeLedger(ctx, a)
	}
	after, msg, err := r.reserve(ctx, a)
	if err != nil || after == 0 {
		return false, err
	}
	return false, r.waitForBudget(ctx, a, after, msg)
}

// admitRun admits the run with admit. Then it gives the pod the egress byte cap of the run.
func (r *AgentReconciler) admitRun(ctx context.Context, a *corev1beta1.Agent, pod *corev1.PodSpec) (bool, error) {
	if done, err := r.admit(ctx, a); err != nil || done {
		return done, err
	}
	return false, r.setEgressCap(ctx, a, pod)
}

func (r *AgentReconciler) provision(ctx context.Context, a *corev1beta1.Agent) error {
	log := logf.FromContext(ctx)
	msg, reason := invalid(a), reasonInvalid
	if msg == "" {
		msg = r.noInstaller(a)
	}
	// The merge comes before the key, so that a template that is not valid makes no key.
	var job *batchv1.Job
	if msg == "" {
		job = runJob(a, r.InstallerImage, r.PresetImages, r.GatewayURL)
		var err error
		if job.Spec.Template, err = withPodTemplate(ctx, r.APIReader, a.Namespace, job.Spec.Template,
			a.Spec.PodTemplate, agentContainer, podTemplatePath); err != nil {
			if !isInvalidTemplate(err) {
				return err
			}
			msg, reason = err.Error(), reasonInvalidPodTemplate
		}
		r.Egress.apply(&job.Spec.Template.Spec, a.Namespace)
		r.Egress.addStartGuard(&job.Spec.Template.Spec, r.Egress.guardsNamespace(a.Namespace), r.Egress.Port)
		if msg == "" && a.Spec.Output != nil && !addOutputDigest(&job.Spec.Template.Spec, a.Spec.Output.Path, r.InstallerImage) {
			msg = msgOutputMount
		}
	}
	costGroup := a.Labels[corev1beta1.CostGroupLabel]
	if msg == "" {
		var err error
		if msg, reason, err = r.refusal(ctx, a, costGroup, reason); err != nil {
			return err
		}
	}
	if msg != "" {
		log.Info("The Agent is not valid", "reason", msg)
		meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{
			Type: condProvisioned, Status: metav1.ConditionFalse, Reason: reason, Message: msg,
			ObservedGeneration: a.Generation,
		})
		return r.fail(ctx, a, corev1beta1.AgentFailed, reason)
	}
	if done, err := r.admitRun(ctx, a, &job.Spec.Template.Spec); err != nil || done {
		return err
	}
	// The Secret comes first. A retry after a crash finds the key value in it.
	key, err := r.runKey(ctx, a)
	switch {
	case errors.Is(err, errNotOwned):
		return r.fail(ctx, a, corev1beta1.AgentFailed, reasonNameConflict)
	case err != nil:
		return err
	case a.Status.KeyHash != "" && gateway.HashKey(key) != a.Status.KeyHash:
		// The Secret is gone or changed. The revoke uses the hash in the status.
		return r.fail(ctx, a, corev1beta1.AgentFailed, "SecretLost")
	case key == "":
		if key, err = gateway.NewKeyValue(); err != nil {
			return err
		}
		if err := r.Create(ctx, r.secret(a, key)); err != nil {
			return err
		}
	}
	alias := "kd-" + string(a.UID)
	if a.Status.KeyHash == "" {
		// Write the hash before the key exists, so that a revoke can always find the key.
		a.Status.Phase = corev1beta1.AgentPending
		a.Status.RunID = string(a.UID)
		a.Status.KeyAlias = alias
		a.Status.KeyHash = gateway.HashKey(key)
		a.Status.Budget = decimal(a.Spec.Budget)
		a.Status.CostGroup = costGroup
		if err := r.Status().Update(ctx, a); err != nil {
			return err
		}
	}
	models := a.Spec.ModelList()
	// A retry after a failed create uses the budget that the ledger reserved, not a changed spec.budget.
	budget := admittedBudget(a)
	err = r.Gateway.CreateKey(ctx, gateway.KeySpec{
		Value: key, Alias: alias, Model: models[0], Models: models[1:], Budget: budget.AsApproximateFloat64(),
		TTL: time.Duration(a.Spec.DeadlineSeconds)*time.Second + r.Grace, Metadata: keyMetadata(a),
	})
	if err != nil {
		return agentGatewayError("CreateKey", err)
	}
	user, err := boundProfile(ctx, r.Client, a.Namespace)
	if err != nil {
		return err
	}
	name := runName(a)
	addIdentity(&job.Spec.Template.ObjectMeta, name, user)
	objs := []client.Object{
		&corev1.ServiceAccount{ObjectMeta: runMeta(a)},
		&rbacv1.Role{ObjectMeta: runMeta(a), Rules: a.Spec.Rules},
		&rbacv1.RoleBinding{ObjectMeta: runMeta(a),
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: name, Namespace: a.Namespace}},
		},
		job,
	}
	for _, o := range objs {
		err := r.Create(ctx, o)
		switch {
		case apierrors.IsAlreadyExists(err):
			same, err := r.sameRun(ctx, a, o)
			if err != nil {
				return err
			}
			if !same {
				log.Info("An object with the run name is not from this Agent", "kind", fmt.Sprintf("%T", o))
				return r.fail(ctx, a, corev1beta1.AgentFailed, reasonNameConflict)
			}
		case permanent(err):
			log.Info("The API server refused the run", "kind", fmt.Sprintf("%T", o), "reason", err.Error())
			return r.fail(ctx, a, corev1beta1.AgentFailed, reasonRefused)
		case err != nil:
			return err
		}
	}
	a.Status.Phase = corev1beta1.AgentRunning
	a.Status.Job = name
	meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{
		Type: condProvisioned, Status: metav1.ConditionTrue, Reason: "Provisioned",
		Message: "The key, the credentials and the Job are ready.", ObservedGeneration: a.Generation,
	})
	meta.SetStatusCondition(&a.Status.Conditions, r.Egress.condition(a.Generation))
	log.Info("Provisioned the run", "keyAlias", alias)
	return r.Status().Update(ctx, a)
}

// narrowKey removes the models that the registry refuses now from the key of a running Agent. If
// it refuses each model of the key, the run stops with the reason of the refusal, and stop is true.
// The result requeues the Agent at the next retirement of a model of the key.
func (r *AgentReconciler) narrowKey(ctx context.Context, a *corev1beta1.Agent) (ctrl.Result, bool, error) {
	if r.Models == nil {
		return ctrl.Result{}, false, nil
	}
	// The spec and the annotations of the run Secret can change after the key exists, and a
	// namespace user can change them. Thus the check uses the models of the gateway key, and a
	// change cannot add a model to the key (#632).
	s := &corev1.Secret{}
	found, err := r.getOwned(ctx, a, s)
	key := string(s.Data[keyField])
	switch {
	case errors.Is(err, errNotOwned) || (err == nil && (!found || gateway.HashKey(key) != a.Status.KeyHash)):
		return ctrl.Result{}, true, r.fail(ctx, a, corev1beta1.AgentFailed, "SecretLost")
	case err != nil:
		return ctrl.Result{}, true, err
	}
	models, err := r.Models.keyModels(ctx, r.Gateway, a.Status.KeyHash, key)
	switch {
	case errors.Is(err, errNoKeyModels):
		return ctrl.Result{}, true, errors.New("the gateway key of the run has no model list")
	case err != nil:
		return ctrl.Result{}, true, agentGatewayError("KeyModels", err)
	}
	now := r.now()
	permitted, reason, _ := r.Models.Check(a.Namespace, models, now)
	if len(permitted) == 0 && reason != "" {
		// The gateway reads an empty models list as each model, so the revoke blocks the key.
		return ctrl.Result{}, true, r.fail(ctx, a, corev1beta1.AgentFailed, reason)
	}
	if r.Models.mustSend(a.Status.KeyHash, models, permitted) {
		if err := r.Gateway.SetKeyModels(ctx, key, permitted); err != nil {
			// The gateway can have the old list or the new list. The next reconcile reads it again.
			r.Models.forgetKey(a.Status.KeyHash)
			return ctrl.Result{}, true, agentGatewayError("SetKeyModels", err)
		}
		r.Models.setSent(a.Status.KeyHash, permitted)
		r.Models.setKeyModels(a.Status.KeyHash, permitted)
		logf.FromContext(ctx).Info("Removed the refused models from the run key", "keyAlias", a.Status.KeyAlias,
			"reason", reason, "models", permitted)
	}
	return ctrl.Result{RequeueAfter: r.Models.untilRetire(permitted, now)}, false, nil
}

// errAgentGateway is the error of a gateway call of the Agent controller that failed, with no
// text of the gateway.
var errAgentGateway = errors.New("a call to the gateway failed")

// agentGatewayError gives the error that Reconcile returns for the error err of the gateway call
// op. The text of a gateway error can have data of the gateway, and controller-runtime writes a
// returned error to the manager log. Thus the result has fixed text, the call and, for an HTTP
// answer, the status.
func agentGatewayError(op string, err error) error {
	if he, ok := errors.AsType[*gateway.HTTPError](err); ok {
		return fmt.Errorf("%w: %s: HTTP %d", errAgentGateway, op, he.Status)
	}
	return fmt.Errorf("%w: %s", errAgentGateway, op)
}

// keyMetadata is the metadata of the gateway key of a run. The gateway can then group the spend
// by harness and by cost group.
func keyMetadata(a *corev1beta1.Agent) map[string]string {
	md := map[string]string{metaUID: string(a.UID), metaNamespace: a.Namespace, "agent": a.Name, "user": a.Spec.User}
	if a.Status.CostGroup != "" {
		md["costGroup"] = a.Status.CostGroup
	}
	if a.Spec.Harness != nil {
		md["harness"] = a.Spec.Harness.Name
	}
	return md
}

// secret has the env for the harnesses. The annotation shows the models of the new key. A
// namespace user can change it, so the controller does not use it for a policy decision.
func (r *AgentReconciler) secret(a *corev1beta1.Agent, key string) *corev1.Secret {
	s := &corev1.Secret{ObjectMeta: runMeta(a), Immutable: new(true),
		StringData: gatewayEnv(r.GatewayURL, a.Spec.ModelList()[0], key)}
	list, _ := json.Marshal(a.Spec.ModelList()) // A []string always gives JSON.
	metav1.SetMetaDataAnnotation(&s.ObjectMeta, modelsAnnotation, string(list))
	return s
}

// gatewayEnv is the env of the harnesses for a gateway key. Stage 2 found that a missing model
// alias gives a 403.
// baseURLField is the gateway URL in a gateway Secret.
const baseURLField = "ANTHROPIC_BASE_URL"

func gatewayEnv(url, m, key string) map[string]string {
	return map[string]string{
		baseURLField: url, keyField: key, modelField: m,
		"ANTHROPIC_DEFAULT_HAIKU_MODEL": m, "ANTHROPIC_DEFAULT_SONNET_MODEL": m,
		"ANTHROPIC_DEFAULT_OPUS_MODEL": m, "ANTHROPIC_SMALL_FAST_MODEL": m, "CLAUDE_CODE_SUBAGENT_MODEL": m,
		"OPENAI_BASE_URL": url + "/v1", openAIKeyField: key,
	}
}

// runJob makes the run Job. The Job has no ttlSecondsAfterFinished. If Kubernetes deletes the Job
// while the controller is down, the result of the run is lost. Thus deleteEndedJob deletes it.
func runJob(a *corev1beta1.Agent, installerImage string, presetImages map[string]string, gatewayURL string) *batchv1.Job {
	name := runName(a)
	env := make([]corev1.EnvVar, 0, len(a.Spec.Env)+2)
	for k, v := range a.Spec.Env {
		env = append(env, corev1.EnvVar{Name: k, Value: v})
	}
	// The run can write its identity to its output. It is equal to status.runID.
	env = append(env, corev1.EnvVar{Name: runIDEnv, Value: string(a.UID)})
	pod := corev1.PodSpec{
		RestartPolicy:      corev1.RestartPolicyNever,
		ServiceAccountName: name,
		Containers: []corev1.Container{{
			Name: agentContainer, Image: a.Spec.Image, Command: a.Spec.Command, Env: env,
			EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: name}}}},
		}},
	}
	if p := a.Spec.IngressPort; p != nil {
		// The ingress proxy finds the port by its name. Only the agent container gets it. The port has
		// no hostPort and no hostIP. The pod template merge refuses user ports in the agent container.
		pod.Containers[0].Ports = []corev1.ContainerPort{{Name: agentingress.ReservedPortName,
			ContainerPort: *p, Protocol: corev1.ProtocolTCP}}
	}
	tmpl := metav1.ObjectMeta{Labels: map[string]string{agentLabel: a.Name}}
	if h := a.Spec.Harness; h != nil {
		addHarness(&pod, h, installerImage)
		for _, name := range h.Plugins {
			if p, ok := harnessPresets[name]; ok {
				p.addAgent(&pod, h.Name, presetImages[p.imageFlag])
			}
		}
		if h.Name == harness.Codex {
			tmpl.Annotations = map[string]string{codexConfigAnnotation: codexConfig(gatewayURL, a.Spec.ModelList()[0])}
			addCodexConfig(&pod)
		}
	}
	return &batchv1.Job{ObjectMeta: runMeta(a), Spec: batchv1.JobSpec{
		BackoffLimit:          new(int32(0)),
		ActiveDeadlineSeconds: new(a.Spec.DeadlineSeconds),
		Template:              corev1.PodTemplateSpec{ObjectMeta: tmpl, Spec: pod},
	}}
}

// codexConfigPath is the system config file of Codex. A config.toml in CODEX_HOME can change it.
const codexConfigPath = "/etc/codex/config.toml"

// codexConfigAnnotation is the pod annotation with the Codex config. It holds no credential.
const codexConfigAnnotation = "koodam.dev/codex-config"

// codexConfig is the Codex config for the gateway. Codex does not read OPENAI_BASE_URL, and it
// supports only the Responses API. The config has the name of the key env, not the key value.
func codexConfig(gatewayURL, model string) string {
	return "model = " + tomlString(model) + "\nmodel_provider = \"koodam\"\n\n" +
		"[model_providers.koodam]\nname = \"koodam\"\nbase_url = " + tomlString(strings.TrimSuffix(gatewayURL, "/")+"/v1") + "\n" +
		"env_key = " + tomlString(openAIKeyField) + "\nwire_api = \"responses\"\n"
}

// tomlString quotes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteRune(c)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, "\\u%04X", c)
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// addCodexConfig gives the pod annotation with the Codex config to the agent container as the
// file codexConfigPath. A downward API volume does this with no new object and no RBAC verb.
func addCodexConfig(pod *corev1.PodSpec) {
	const vol, file = "codex-config", "config.toml"
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: vol, VolumeSource: corev1.VolumeSource{
		DownwardAPI: &corev1.DownwardAPIVolumeSource{Items: []corev1.DownwardAPIVolumeFile{{Path: file,
			FieldRef: &corev1.ObjectFieldSelector{
				FieldPath: "metadata.annotations['" + codexConfigAnnotation + "']"}}}}}})
	// The subPath mounts only the file, so the other files of /etc/codex in the image stay.
	c := &pod.Containers[0]
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: vol, MountPath: codexConfigPath,
		SubPath: file, ReadOnly: true})
}

// harnessDir is the folder of the harness binary in the run pod.
const harnessDir = "/koodam/bin"

// harnessPath is the PATH of the agent container if the Agent has a harness and no PATH in its env.
const harnessPath = harnessDir + ":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// addHarness adds an init container that downloads the harness binary into an emptyDir. The
// agent container mounts the emptyDir read-only. The init container has no credential env.
func addHarness(pod *corev1.PodSpec, h *corev1beta1.HarnessSpec, image string) {
	const vol = "harness"
	limit := resource.MustParse("1Gi")
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: vol, VolumeSource: corev1.VolumeSource{
		EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &limit}}})
	pod.InitContainers = append(pod.InitContainers, installerContainer(vol, vol, h.Name, h.Version, h.Libc, image))
	c := &pod.Containers[0]
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: vol, MountPath: harnessDir, ReadOnly: true})
	if !slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == pathEnv }) {
		c.Env = append(c.Env, corev1.EnvVar{Name: pathEnv, Value: harnessPath})
	}
}

// noInstaller gives back the reason why the controller cannot make the helper containers of the
// run, or "".
func (r *AgentReconciler) noInstaller(a *corev1beta1.Agent) string {
	switch {
	case r.InstallerImage != "":
		if h := a.Spec.Harness; h != nil {
			for _, name := range h.Plugins {
				p := harnessPresets[name]
				if p.imageFlag != "" && r.PresetImages[p.imageFlag] == "" {
					return "The controller has no --" + p.imageFlag + ", so it cannot install the " + string(name) + " plugin."
				}
			}
		}
	case a.Spec.Harness != nil:
		return "The controller has no installer image, so it cannot install a harness."
	case a.Spec.Output != nil:
		return "The controller has no installer image, so it cannot compute the digest of spec.output."
	}
	return ""
}

// msgOutputMount is the message for an output path that the sidecar cannot mount.
const msgOutputMount = "spec.output.path must be a file in a volume of spec.podTemplate that the agent container " +
	"mounts. A subPathExpr of that mount can use only a variable with a literal value or a field of the pod."

// outputContainer is the name of the container that computes the digest of spec.output.
const outputContainer = "koodam-output"

// runIDEnv is the env variable of the agent container with the run identity.
const runIDEnv = "KOODAM_RUN_ID"

// addOutputDigest adds a sidecar container that computes the digest of the file at path when
// the agent container ends. The sidecar gets a read-only mount of the volume that has the file.
// It gives back false if no volume of the pod template has the path: the harness volume and the
// other volumes of Koodam are not for output.
func addOutputDigest(pod *corev1.PodSpec, path, image string) bool {
	var mount *corev1.VolumeMount
	for i := range pod.Containers[0].VolumeMounts {
		m := &pod.Containers[0].VolumeMounts[i]
		dir := strings.TrimSuffix(m.MountPath, "/") + "/"
		// A subPath can mount the file itself at the output path.
		if (strings.HasPrefix(path, dir) || m.MountPath == path) && !strings.HasPrefix(m.Name, "koodam-") && m.Name != "harness" &&
			(mount == nil || len(m.MountPath) > len(mount.MountPath)) {
			mount = m
		}
	}
	if mount == nil {
		return false
	}
	ro := *mount.DeepCopy()
	ro.ReadOnly = true
	env, ok := subPathEnv(mount.SubPathExpr, pod.Containers[0].Env)
	if !ok {
		return false
	}
	pod.InitContainers = append(pod.InitContainers, corev1.Container{
		Name: outputContainer, Image: image, Env: env,
		Command: []string{"/output-digest", "--path", path, "--root", mount.MountPath},
		// An init container with this policy is a sidecar. The kubelet stops it after the agent
		// container ends, and then the command writes the digest to its termination message.
		RestartPolicy:   new(corev1.ContainerRestartPolicyAlways),
		VolumeMounts:    []corev1.VolumeMount{ro},
		SecurityContext: helperSecurityContext(),
		Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi")}},
	})
	return true
}

// subPathVar finds each variable of a subPathExpr.
var subPathVar = regexp.MustCompile(`\$\(([A-Za-z_][A-Za-z0-9_.-]*)\)`)

// subPathEnv gives back the env variables of the agent container that expr uses, so the kubelet
// gets the same subpath for the sidecar. It copies only a variable with a literal value or a
// field of the pod. It gives back false for a variable from a Secret, a ConfigMap, a resource
// or another variable: the sidecar must not get a credential, and it cannot get the same value.
func subPathEnv(expr string, agent []corev1.EnvVar) ([]corev1.EnvVar, bool) {
	var env []corev1.EnvVar
	for _, m := range subPathVar.FindAllStringSubmatch(expr, -1) {
		i := slices.IndexFunc(agent, func(e corev1.EnvVar) bool { return e.Name == m[1] })
		if i < 0 {
			return nil, false
		}
		e := agent[i]
		literal := e.ValueFrom == nil && !strings.Contains(e.Value, "$(")
		field := e.ValueFrom != nil && e.ValueFrom.FieldRef != nil
		if !literal && !field {
			return nil, false
		}
		if !slices.ContainsFunc(env, func(c corev1.EnvVar) bool { return c.Name == e.Name }) {
			env = append(env, *e.DeepCopy())
		}
	}
	return env, true
}

// reasonNoResult is the reason of an output with no result from the sidecar of the run.
const reasonNoResult = "NoResult"

// outputSidecar gives back the sidecar that computes the digest, or nil.
func outputSidecar(cs []corev1.Container) *corev1.Container {
	for i := range cs {
		if cs[i].Name == outputContainer && len(cs[i].Command) >= 3 {
			return &cs[i]
		}
	}
	return nil
}

// readOutput reads the digest of the output file from the termination message of the sidecar of
// the newest pod of the run. It sets the status in memory one time. The message comes from a pod, so
// outputdigest.Parse accepts only a digest of the correct form.
func (r *AgentReconciler) readOutput(ctx context.Context, a *corev1beta1.Agent) error {
	if a.Status.Output != nil {
		return nil
	}
	pods := &corev1.PodList{}
	if err := r.APIReader.List(ctx, pods, client.InNamespace(a.Namespace),
		client.MatchingLabels{batchv1.JobNameLabel: runName(a), agentLabel: a.Name}); err != nil {
		return err
	}
	// A pod of an earlier Agent with the same name can have the same labels. Only a pod of the Job
	// of this Agent has the result of this run.
	job := &batchv1.Job{}
	owned, err := r.getOwned(ctx, a, job)
	if err != nil && !errors.Is(err, errNotOwned) {
		return err
	}
	owned = owned && err == nil
	var newest *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if owned && metav1.IsControlledBy(p, job) &&
			(newest == nil || newest.CreationTimestamp.Before(&p.CreationTimestamp)) {
			newest = p
		}
	}
	// The sidecar of the Job template says if the run has an output, and gives its path. A change
	// of spec.output after the start of the run has no effect.
	out := &corev1beta1.AgentOutputStatus{Reason: reasonNoResult}
	var side *corev1.Container
	if owned {
		side = outputSidecar(job.Spec.Template.Spec.InitContainers)
	}
	switch {
	case side != nil:
		out.Path = side.Command[2]
		// The sidecar of the pod must be the sidecar of the Job template: the same image and the
		// same command. A different container with this name does not give the result.
		if newest != nil {
			got := outputSidecar(newest.Spec.InitContainers)
			if got == nil || got.Image != side.Image || !slices.Equal(got.Command, side.Command) {
				newest = nil
			}
		}
	case !owned && a.Spec.Output != nil:
		out.Path, newest = a.Spec.Output.Path, nil
	}
	if out.Path == "" {
		return nil
	}
	a.Status.Output = out
	if newest == nil {
		return nil
	}
	for _, s := range newest.Status.InitContainerStatuses {
		if s.Name != outputContainer || s.State.Terminated == nil {
			continue
		}
		if res, ok := outputdigest.Parse(s.State.Terminated.Message); ok {
			out.SHA256, out.Reason = res.SHA256, res.Reason
			if res.Reason == "" {
				out.Size = &res.Size
			}
		}
	}
	return nil
}

// fail writes the end phase and the reason before the revoke. A retry then continues the revoke
// and does not provision again.
func (r *AgentReconciler) fail(ctx context.Context, a *corev1beta1.Agent, phase corev1beta1.AgentPhase,
	reason string) error {
	if a.Status.Phase != corev1beta1.AgentSucceeded && a.Status.Phase != corev1beta1.AgentFailed {
		a.Status.Phase = phase
		meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{
			Type: condRevoked, Status: metav1.ConditionFalse, Reason: reason,
			Message: "The revoke started.", ObservedGeneration: a.Generation,
		})
		if err := r.Status().Update(ctx, a); err != nil {
			return err
		}
	}
	return r.revoke(ctx, a)
}

// revoke blocks the key first, by the hash in the status. Then it deletes the access, reads the
// usage, writes the status, deletes the Secret and removes the finalizer. Each step can run again.
func (r *AgentReconciler) revoke(ctx context.Context, a *corev1beta1.Agent) error {
	if a.Status.KeyHash != "" {
		if err := r.Gateway.BlockKey(ctx, a.Status.KeyHash); err != nil {
			return agentGatewayError("BlockKey", err)
		}
		r.Models.forgetKey(a.Status.KeyHash)
	}
	reason := "Revoked"
	c := meta.FindStatusCondition(a.Status.Conditions, condRevoked)
	if c != nil {
		reason = c.Reason
	}
	var gone []client.Object
	if reason != "JobComplete" && reason != "JobFailed" {
		// Stop the pods of a run that did not end.
		gone = append(gone, &batchv1.Job{})
	}
	gone = append(gone, &rbacv1.RoleBinding{}, &rbacv1.Role{}, &corev1.ServiceAccount{})
	for _, o := range gone {
		if err := r.deleteOwned(ctx, a, o); err != nil {
			return err
		}
	}
	if c == nil || c.Status != metav1.ConditionTrue {
		// The key is blocked. The read of the digest deletes nothing, and writeUsage writes it.
		if err := r.readOutput(ctx, a); err != nil {
			return err
		}
		if err := r.writeUsage(ctx, a, reason); err != nil {
			return err
		}
	}
	if err := r.settle(ctx, a); err != nil {
		return err
	}
	if err := r.deleteOwned(ctx, a, &corev1.Secret{}); err != nil {
		return err
	}
	if controllerutil.RemoveFinalizer(a, finalizer) {
		logf.FromContext(ctx).Info("Revoked the run", "keyAlias", a.Status.KeyAlias, "reason", reason)
		return r.Update(ctx, a)
	}
	return nil
}

// orphanWorkload is true if o is a workload with no controller and with each label of want. A
// user can remove the owner reference of a workload, or delete its owner with the propagation
// Orphan. A stop then deletes the workload of the run, so that no pod of the run stays. A workload
// that a different object controls stays.
func orphanWorkload(o client.Object, want map[string]string) bool {
	switch o.(type) {
	case *batchv1.Job, *appsv1.Deployment:
	default:
		return false
	}
	if metav1.GetControllerOf(o) != nil {
		return false
	}
	for k, v := range want {
		if o.GetLabels()[k] != v {
			return false
		}
	}
	return true
}

// jobOfRun is true if o is a Job whose agent container has the run ID of a. The pod template of a
// Job is immutable, so only a Job that was made for this run has it. The last value of the
// variable applies, as in the kubelet.
func jobOfRun(o client.Object, a *corev1beta1.Agent) bool {
	job, ok := o.(*batchv1.Job)
	if !ok {
		return false
	}
	runID := ""
	for _, c := range job.Spec.Template.Spec.Containers {
		if c.Name != agentContainer {
			continue
		}
		for _, e := range c.Env {
			if e.Name == runIDEnv {
				runID = e.Value
			}
		}
	}
	return runID != "" && runID == string(a.UID)
}

// deleteOwned deletes the run object of this kind. It keeps an object that is not from this Agent,
// but it deletes a Job of the run that lost its owner reference. The Job must have the label and
// the run ID of this run. The UID precondition stops the
// delete if the object changed after the read.
func (r *AgentReconciler) deleteOwned(ctx context.Context, a *corev1beta1.Agent, o client.Object) error {
	found, err := r.getOwned(ctx, a, o)
	if errors.Is(err, errNotOwned) && orphanWorkload(o, map[string]string{agentLabel: a.Name}) && jobOfRun(o, a) {
		logf.FromContext(ctx).Info("Deletes a Job of the run that has no controller")
		err = nil
	}
	if errors.Is(err, errNotOwned) {
		logf.FromContext(ctx).Info("Kept an object with the run name that is not from this Agent",
			"kind", fmt.Sprintf("%T", o))
		return nil
	}
	if !found || err != nil {
		return err
	}
	uid := o.GetUID()
	err = r.Delete(ctx, o, client.Preconditions{UID: &uid},
		client.PropagationPolicy(metav1.DeletePropagationBackground))
	return client.IgnoreNotFound(err)
}

func (r *AgentReconciler) writeUsage(ctx context.Context, a *corev1beta1.Agent, reason string) error {
	msg := "The key is blocked and the credentials are deleted."
	if a.Status.KeyHash == "" {
		msg = "There was no key to revoke."
	} else {
		u, err := r.Gateway.Usage(ctx, a.Status.KeyHash)
		switch {
		case errors.Is(err, gateway.ErrKeyNotFound):
			msg = "The gateway had no key for this run."
		case errors.Is(err, gateway.ErrSpendNotSettled), err == nil:
			if err != nil {
				msg += spendNotSettledNote
			}
			a.Status.Usage = usageStatus(u)
		default:
			return agentGatewayError("Usage", err)
		}
	}
	a.Status.RevokedAt = &metav1.Time{Time: time.Now()}
	meta.SetStatusCondition(&a.Status.Conditions, metav1.Condition{
		Type: condRevoked, Status: metav1.ConditionTrue, Reason: reason, Message: msg,
		ObservedGeneration: a.Generation,
	})
	return r.Status().Update(ctx, a)
}

// deleteEndedJob deletes the Job of a revoked run JobTTL seconds after the Job ends. The controller
// deletes the Job only after it recorded the result. If the end time is in the future, it requeues.
func (r *AgentReconciler) deleteEndedJob(ctx context.Context, a *corev1beta1.Agent) (ctrl.Result, error) {
	// The cache has the run Jobs. Read the API server only if the cache has a Job of this Agent.
	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: runName(a)}, job)
	if apierrors.IsNotFound(err) {
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if !metav1.IsControlledBy(job, a) {
		return ctrl.Result{}, nil
	}
	// The revoke always sets revokedAt. completedAt is empty if the Job ended with no end time.
	end := a.Status.CompletedAt
	if end == nil {
		end = a.Status.RevokedAt
	}
	if end == nil {
		return ctrl.Result{}, nil
	}
	ttl := r.JobTTL
	if ttl <= 0 {
		ttl = DefaultJobTTLSeconds
	}
	if wait := time.Until(end.Add(time.Duration(ttl) * time.Second)); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	return ctrl.Result{}, r.deleteOwned(ctx, a, &batchv1.Job{})
}

// SetupWithManager sets up the controller with the Manager.
func (r *AgentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1beta1.Agent{}).
		Owns(&batchv1.Job{}).
		Watches(&corev1beta1.SpendBudget{}, handler.EnqueueRequestsFromMapFunc(r.waitingFor)).
		// Only the metadata of an ApprovalRecord goes into the cache. A record can have 1,000,000 bytes.
		Watches(&corev1beta1.ApprovalRecord{}, handler.EnqueueRequestsFromMapFunc(r.approvalWaiters), builder.OnlyMetadata).
		Watches(&corev1beta1.Hold{},
			handler.EnqueueRequestsFromMapFunc(holdMapper(r.Client, corev1beta1.HoldTargetAgent, r.Namespaces))).
		Watches(&corev1.Namespace{},
			handler.EnqueueRequestsFromMapFunc(profileHoldMapper(r.Client, corev1beta1.HoldTargetAgent, r.Namespaces))).
		Watches(&corev1beta1.Profile{},
			handler.EnqueueRequestsFromMapFunc(profileHoldMapper(r.Client, corev1beta1.HoldTargetAgent, r.Namespaces))).
		Named("agent").
		Complete(r)
}
