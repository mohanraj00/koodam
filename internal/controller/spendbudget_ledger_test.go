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
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/gateway"
)

// The run names of the ledger tests.
const (
	ledgerRun1   = "run-1"
	ledgerRun2   = "run-2"
	ledgerRun3   = "run-3"
	ledgerHuge   = "huge"
	ledgerGone   = "gone"
	ledgerSmall  = "small"
	ledgerOlder  = "older"
	ledgerNext   = "next"
	ledgerLater  = "later"
	ledgerActive = "active"
	ledgerBig    = "big"
	// ledgerJob1 is the Job of the run ledgerRun1.
	ledgerJob1 = "kd-run-1"
)

func TestBudgetPeriod(t *testing.T) {
	at := time.Date(2026, time.December, 31, 23, 59, 0, 0, time.FixedZone("x", 2*3600))
	for _, c := range []struct {
		period     corev1beta1.SpendPeriod
		start, end time.Time
	}{
		{corev1beta1.SpendPeriodDay, time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
		{corev1beta1.SpendPeriodMonth, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		start, end := budgetPeriod(c.period, at)
		if !start.Equal(c.start) || !end.Equal(c.end) {
			t.Errorf("%s: got %v to %v, want %v to %v", c.period, start, end, c.start, c.end)
		}
	}
	for in, want := range map[string]string{"6": "6", "6.250": "6.25", "0.000": "0", "2.50": "2.5"} {
		if got := decimal(resource.MustParse(in)); got != want {
			t.Errorf("decimal(%s) = %s, want %s", in, got, want)
		}
	}
}

// A rebuild past the cap of reservations keeps the budget of each active run in reserved.
func TestRebuildLedgerCap(t *testing.T) {
	start, end := budgetPeriod(corev1beta1.SpendPeriodDay, time.Date(2026, time.November, 25, 10, 0, 0, 0, time.UTC))
	budgets := []string{"1", "2", "3"}
	runs := make([]corev1beta1.Agent, 0, len(budgets))
	for i, b := range budgets {
		a := corev1beta1.Agent{}
		a.Name, a.UID = fmt.Sprintf("run-%d", i), types.UID(fmt.Sprintf("uid-%d", i))
		a.Status.KeyHash, a.Status.Budget = "hash", b
		runs = append(runs, a)
	}
	s := &corev1beta1.SpendBudgetStatus{}
	rebuildLedger(s, runs, start, end, resource.MustParse("10"), 2, func(types.UID) int64 { return 5 })
	if len(s.Reservations) != 2 || s.Reserved != "6" {
		t.Errorf("reservations %d, reserved %s; want 2 and 6", len(s.Reservations), s.Reserved)
	}
	// The egress reservation of each active run is in egressReserved, also with no reservation item.
	if s.EgressReserved != 15 || s.Reservations[0].EgressBytes != 5 {
		t.Errorf("egress reserved %d, item %d; want 15 and 5", s.EgressReserved, s.Reservations[0].EgressBytes)
	}
}

// staleAgents is a cache that has not seen the keys of the Agents.
type staleAgents struct{ client.Client }

func (c staleAgents) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if l, ok := list.(*corev1beta1.AgentList); ok {
		for i := range l.Items {
			l.Items[i].Status.KeyHash = ""
		}
	}
	return nil
}

// The ledger of a SpendBudget. The tests call Reconcile with a fake gateway and a fake clock.
var _ = Describe("SpendBudget ledger", func() {
	var (
		ctx   context.Context
		ns    string
		gw    *fakeGateway
		clock time.Time
		r     *AgentReconciler
	)
	day1 := time.Date(2026, time.November, 25, 10, 0, 0, 0, time.UTC)

	BeforeEach(func() {
		ctx = context.Background()
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "ledger-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, n))).To(Succeed()) })
		ns, clock = n.Name, day1
		gw = &fakeGateway{runBinding: types.NamespacedName{Namespace: ns, Name: "no-binding"}}
		r = &AgentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), APIReader: k8sClient, Gateway: gw,
			GatewayURL: testGatewayURL, Grace: time.Minute, JobTTL: 3600, Now: func() time.Time { return clock },
			BudgetRetry: 30 * time.Second}
		Expect(k8sClient.Create(ctx, &corev1beta1.SpendBudget{
			ObjectMeta: metav1.ObjectMeta{Name: corev1beta1.SpendBudgetName, Namespace: ns},
			Spec:       corev1beta1.SpendBudgetSpec{PeriodLimits: corev1beta1.PeriodLimits{Spend: resource.MustParse("10")}},
		})).To(Succeed())
	})

	// newRun makes a run. The creation time has a resolution of one second, and the name decides the
	// order of runs of the same second. Thus each test makes its runs in the order of their names.
	newRun := func(name, budget string) {
		Expect(k8sClient.Create(ctx, &corev1beta1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: corev1beta1.AgentSpec{Image: "registry.k8s.io/pause:3.9", Command: []string{"/ledger"},
				Model: "ledger-model", Budget: resource.MustParse(budget), DeadlineSeconds: 600},
		})).To(Succeed())
	}
	reconcileRun := func(name string) reconcile.Result {
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	run := func(name string) *corev1beta1.Agent {
		a := &corev1beta1.Agent{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, a)).To(Succeed())
		return a
	}
	budget := func() *corev1beta1.SpendBudget {
		b := &corev1beta1.SpendBudget{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: corev1beta1.SpendBudgetName}, b)).To(Succeed())
		return b
	}
	expectWaits := func(name string, res reconcile.Result) {
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(res.RequeueAfter).To(BeNumerically("<=", 30*time.Second))
		a := run(name)
		Expect(a.Status.Phase).To(Equal(corev1beta1.AgentPending))
		Expect(a.Status.KeyHash).To(BeEmpty())
		c := meta.FindStatusCondition(a.Status.Conditions, condProvisioned)
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal(corev1beta1.ReasonPeriodBudgetExceeded))
	}

	It("holds a run until the next period when the period limit has no room", func() {
		newRun(ledgerRun1, "6")
		newRun(ledgerRun2, "6")

		By("run 1 starts and reserves its budget")
		reconcileRun(ledgerRun1)
		Expect(run(ledgerRun1).Status.Phase).To(Equal(corev1beta1.AgentRunning))
		b := budget()
		Expect(b.Status.Reserved).To(Equal("6"))
		Expect(b.Status.Reservations).To(HaveLen(1))
		Expect(b.Status.PeriodStart.Time).To(BeTemporally("==", time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)))

		By("run 2 waits, because 6 + 6 is more than 10")
		expectWaits(ledgerRun2, reconcileRun(ledgerRun2))
		b = budget()
		Expect(b.Status.WaitingRuns).To(Equal(int32(1)))
		Expect(meta.IsStatusConditionTrue(b.Status.Conditions, corev1beta1.SpendBudgetExceeded)).To(BeTrue())
		Expect(gw.created).To(HaveLen(1))

		By("run 1 ends with a spend of 6, and run 2 still waits")
		gw.spend = 6
		endRunJob(ctx, types.NamespacedName{Namespace: ns, Name: ledgerJob1}, batchv1.JobComplete)
		reconcileRun(ledgerRun1)
		Expect(run(ledgerRun1).Status.Phase).To(Equal(corev1beta1.AgentSucceeded))
		b = budget()
		Expect(b.Status.Spend).To(Equal("6"))
		Expect(b.Status.Reserved).To(Equal("0"))
		Expect(b.Status.Reservations).To(BeEmpty())
		Expect(r.waitingFor(ctx, b)).To(ConsistOf(reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: ns, Name: ledgerRun2}}))
		expectWaits(ledgerRun2, reconcileRun(ledgerRun2))

		By("the clock goes to the next day, and run 2 starts")
		clock = day1.Add(24 * time.Hour)
		reconcileRun(ledgerRun2)
		Expect(run(ledgerRun2).Status.Phase).To(Equal(corev1beta1.AgentRunning))
		b = budget()
		Expect(b.Status.PeriodStart.Time).To(BeTemporally("==", time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)))
		Expect(b.Status.Spend).To(Equal("0"))
		Expect(b.Status.Reserved).To(Equal("6"))
		Expect(b.Status.WaitingRuns).To(BeZero())
	})

	It("starts the waiting runs in the order of their creation time", func() {
		newRun(ledgerBig, "8")
		newRun(ledgerOlder, "6")
		newRun(ledgerSmall, "1")
		reconcileRun(ledgerBig)
		expectWaits(ledgerOlder, reconcileRun(ledgerOlder))
		// The small run fits (8 + 1), but an older run waits.
		expectWaits(ledgerSmall, reconcileRun(ledgerSmall))
		Expect(budget().Status.WaitingRuns).To(Equal(int32(2)))
		Expect(r.waitingFor(ctx, budget())).To(HaveLen(2))
	})

	It("writes no SpendBudget status when two waiting runs check the budget again", func() {
		newRun(ledgerBig, "8")
		newRun(ledgerOlder, "6")
		newRun(ledgerSmall, "1")
		reconcileRun(ledgerBig)
		expectWaits(ledgerOlder, reconcileRun(ledgerOlder))
		expectWaits(ledgerSmall, reconcileRun(ledgerSmall))
		expectWaits(ledgerOlder, reconcileRun(ledgerOlder))
		version := budget().ResourceVersion
		expectWaits(ledgerSmall, reconcileRun(ledgerSmall))
		expectWaits(ledgerOlder, reconcileRun(ledgerOlder))
		Expect(budget().ResourceVersion).To(Equal(version))
		Expect(meta.FindStatusCondition(budget().Status.Conditions, corev1beta1.SpendBudgetExceeded).Message).
			To(Equal("At least one run waits for the budget. The period ends at 2026-11-26T00:00:00Z."))
	})

	It("counts the full run budget when the spend did not settle", func() {
		newRun(ledgerRun1, "6")
		reconcileRun(ledgerRun1)
		gw.usageErr = gateway.ErrSpendNotSettled
		endRunJob(ctx, types.NamespacedName{Namespace: ns, Name: ledgerJob1}, batchv1.JobComplete)
		reconcileRun(ledgerRun1)
		Expect(meta.FindStatusCondition(run(ledgerRun1).Status.Conditions, condRevoked).Message).
			To(HaveSuffix(spendNotSettledNote))
		b := budget()
		Expect(b.Status.Spend).To(Equal("6"))
		Expect(b.Status.Reserved).To(Equal("0"))
	})

	It("rebuilds the ledger when the period changes after the old period ended", func() {
		newRun(ledgerRun1, "6")
		reconcileRun(ledgerRun1)
		gw.spend = 6
		endRunJob(ctx, types.NamespacedName{Namespace: ns, Name: ledgerJob1}, batchv1.JobComplete)
		reconcileRun(ledgerRun1)
		Expect(budget().Status.Spend).To(Equal("6"))
		// The run Job starts at the wall clock time. The rebuild counts the run on the fake day.
		a := run(ledgerRun1)
		a.Status.StartedAt = &metav1.Time{Time: day1}
		Expect(k8sClient.Status().Update(ctx, a)).To(Succeed())

		By("the next day, the budget changes from Day to Month")
		clock = day1.Add(24 * time.Hour)
		b := budget()
		b.Spec.Period = corev1beta1.SpendPeriodMonth
		Expect(k8sClient.Update(ctx, b)).To(Succeed())
		newRun(ledgerRun2, "6")
		expectWaits(ledgerRun2, reconcileRun(ledgerRun2))
		b = budget()
		Expect(b.Status.PeriodStart.Time).To(BeTemporally("==", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)))
		Expect(b.Status.Spend).To(Equal("6"))
	})

	It("keeps the spend of a deleted run when the period changes", func() {
		newRun(ledgerRun1, "6")
		reconcileRun(ledgerRun1)
		gw.spend = 6
		endRunJob(ctx, types.NamespacedName{Namespace: ns, Name: ledgerJob1}, batchv1.JobComplete)
		reconcileRun(ledgerRun1)
		Expect(budget().Status.Spend).To(Equal("6"))
		Expect(k8sClient.Delete(ctx, run(ledgerRun1))).To(Succeed())
		reconcileRun(ledgerRun1)
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: ledgerRun1},
			&corev1beta1.Agent{}))).To(BeTrue())

		By("the same day, the budget changes from Day to Month")
		b := budget()
		b.Spec.Period = corev1beta1.SpendPeriodMonth
		Expect(k8sClient.Update(ctx, b)).To(Succeed())
		newRun(ledgerRun2, "6")
		expectWaits(ledgerRun2, reconcileRun(ledgerRun2))
		Expect(budget().Status.Spend).To(Equal("6"))
	})

	It("fails a run with a budget of zero or less, and reserves nothing", func() {
		newRun(ledgerRun1, "-5000")
		newRun(ledgerRun2, "0")
		reconcileRun(ledgerRun1)
		reconcileRun(ledgerRun2)
		for _, name := range []string{ledgerRun1, ledgerRun2} {
			a := run(name)
			Expect(a.Status.Phase).To(Equal(corev1beta1.AgentFailed))
			Expect(meta.FindStatusCondition(a.Status.Conditions, condProvisioned).Message).
				To(Equal("spec.budget must be more than zero."))
		}
		Expect(budget().Status.Reservations).To(BeEmpty())
		Expect(gw.created).To(BeEmpty())
	})

	It("checks the budget again if it changed after the reservation and before the key", func() {
		newRun(ledgerActive, "4")
		reconcileRun(ledgerActive)
		newRun(ledgerRun1, "1")
		// A crash after the reservation and before the key hash leaves a reservation with no key.
		after, _, err := r.reserve(ctx, run(ledgerRun1))
		Expect(err).NotTo(HaveOccurred())
		Expect(after).To(BeZero())
		Expect(budget().Status.Reserved).To(Equal("5"))
		a := run(ledgerRun1)
		a.Spec.Budget = resource.MustParse("8")
		Expect(k8sClient.Update(ctx, a)).To(Succeed())
		expectWaits(ledgerRun1, reconcileRun(ledgerRun1))
		b := budget()
		Expect(b.Status.Reserved).To(Equal("4"))
		Expect(b.Status.Reservations).To(HaveLen(1))
		Expect(gw.created).To(HaveLen(1))
	})

	It("keeps the reservation of an ended run that is not revoked when it rebuilds the ledger", func() {
		newRun(ledgerActive, "4")
		reconcileRun(ledgerActive)
		a := run(ledgerActive)
		a.Status.Phase = corev1beta1.AgentFailed
		Expect(k8sClient.Status().Update(ctx, a)).To(Succeed())
		b := budget()
		b.Status = corev1beta1.SpendBudgetStatus{}
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		newRun(ledgerLater, "7")
		expectWaits(ledgerLater, reconcileRun(ledgerLater))
		b = budget()
		Expect(b.Status.Reserved).To(Equal("4"))
		Expect(b.Status.Reservations).To(HaveLen(1))
	})

	It("gives a retried key the reserved budget after spec.budget changed", func() {
		newRun(ledgerRun1, "1")
		gw.createErr = errors.New("the gateway is not available")
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ledgerRun1}})
		Expect(err).To(HaveOccurred())
		a := run(ledgerRun1)
		Expect(a.Status.KeyHash).NotTo(BeEmpty())
		Expect(a.Status.Budget).To(Equal("1"))
		a.Spec.Budget = resource.MustParse("10")
		Expect(k8sClient.Update(ctx, a)).To(Succeed())
		gw.createErr = nil
		reconcileRun(ledgerRun1)
		Expect(gw.created).To(HaveLen(1))
		Expect(gw.created[0].Budget).To(Equal(1.0))
		Expect(budget().Status.Reserved).To(Equal("1"))
	})

	It("fails a run whose key hash is from a version before the ledger", func() {
		newRun(ledgerRun1, "8")
		gw.createErr = errors.New("the gateway is down")
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ledgerRun1}})
		Expect(err).To(HaveOccurred())
		gw.createErr = nil
		a := run(ledgerRun1)
		hash := a.Status.KeyHash
		Expect(hash).NotTo(BeEmpty())
		a.Status.Budget = ""
		Expect(k8sClient.Status().Update(ctx, a)).To(Succeed())
		a = run(ledgerRun1)
		a.Spec.Budget = resource.MustParse("1")
		Expect(k8sClient.Update(ctx, a)).To(Succeed())

		reconcileRun(ledgerRun1)
		a = run(ledgerRun1)
		Expect(a.Status.Phase).To(Equal(corev1beta1.AgentFailed))
		Expect(meta.FindStatusCondition(a.Status.Conditions, condProvisioned).Reason).To(Equal(reasonKeyBeforeLedger))
		Expect(gw.created).To(BeEmpty())
		Expect(gw.blocked).To(ContainElement(hash))
	})

	It("gives a key hash from a version before the ledger spec.budget with no SpendBudget", func() {
		Expect(k8sClient.Delete(ctx, budget())).To(Succeed())
		newRun(ledgerRun1, "8")
		gw.createErr = errors.New("the gateway is down")
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ledgerRun1}})
		Expect(err).To(HaveOccurred())
		gw.createErr = nil
		a := run(ledgerRun1)
		a.Status.Budget = ""
		Expect(k8sClient.Status().Update(ctx, a)).To(Succeed())
		reconcileRun(ledgerRun1)
		Expect(run(ledgerRun1).Status.Budget).To(Equal("8"))
		Expect(gw.created).To(HaveLen(1))
	})

	It("rebuilds a reservation with the budget that the key got", func() {
		newRun(ledgerActive, "8")
		reconcileRun(ledgerActive)
		a := run(ledgerActive)
		Expect(a.Status.Budget).To(Equal("8"))
		a.Spec.Budget = resource.MustParse("1")
		Expect(k8sClient.Update(ctx, a)).To(Succeed())
		b := budget()
		b.Status = corev1beta1.SpendBudgetStatus{}
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		newRun(ledgerLater, "7")
		expectWaits(ledgerLater, reconcileRun(ledgerLater))
		Expect(budget().Status.Reserved).To(Equal("8"))
	})

	It("rebuilds the full run budget of a run whose spend did not settle", func() {
		newRun(ledgerRun1, "6")
		reconcileRun(ledgerRun1)
		gw.usageErr = gateway.ErrSpendNotSettled
		endRunJob(ctx, types.NamespacedName{Namespace: ns, Name: ledgerJob1}, batchv1.JobComplete)
		reconcileRun(ledgerRun1)
		a := run(ledgerRun1)
		a.Status.StartedAt = &metav1.Time{Time: day1}
		Expect(k8sClient.Status().Update(ctx, a)).To(Succeed())
		b := budget()
		b.Status = corev1beta1.SpendBudgetStatus{}
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		newRun(ledgerRun2, "6")
		expectWaits(ledgerRun2, reconcileRun(ledgerRun2))
		Expect(budget().Status.Spend).To(Equal("6"))
	})

	It("does not hold the other runs behind a run with a budget above the limit", func() {
		newRun(ledgerHuge, "11")
		newRun(ledgerNext, "2")
		expectWaits(ledgerHuge, reconcileRun(ledgerHuge))
		Expect(meta.FindStatusCondition(run(ledgerHuge).Status.Conditions, condProvisioned).Message).
			To(ContainSubstring("more than the limit"))
		reconcileRun(ledgerNext)
		Expect(run(ledgerNext).Status.Phase).To(Equal(corev1beta1.AgentRunning))
	})

	It("releases the reservation of a deleted run", func() {
		newRun(ledgerGone, "6")
		reconcileRun(ledgerGone)
		Expect(budget().Status.Reserved).To(Equal("6"))
		Expect(k8sClient.Delete(ctx, run(ledgerGone))).To(Succeed())
		reconcileRun(ledgerGone)
		b := budget()
		Expect(b.Status.Reserved).To(Equal("0"))
		Expect(b.Status.Spend).To(Equal("0.25"))
	})

	It("rebuilds a run with a key and no status.budget with the limit", func() {
		newRun(ledgerActive, "6")
		reconcileRun(ledgerActive)
		a := run(ledgerActive)
		a.Status.Budget = ""
		Expect(k8sClient.Status().Update(ctx, a)).To(Succeed())
		a = run(ledgerActive)
		a.Spec.Budget = resource.MustParse("1")
		Expect(k8sClient.Update(ctx, a)).To(Succeed())
		b := budget()
		b.Status = corev1beta1.SpendBudgetStatus{}
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		newRun(ledgerLater, "1")
		expectWaits(ledgerLater, reconcileRun(ledgerLater))
		Expect(budget().Status.Reserved).To(Equal("10"))
	})

	It("rebuilds a lost ledger from the API server, not from the cache", func() {
		newRun(ledgerActive, "6")
		reconcileRun(ledgerActive)
		b := budget()
		b.Status = corev1beta1.SpendBudgetStatus{}
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		r.Client = staleAgents{k8sClient}
		newRun(ledgerLater, "6")
		expectWaits(ledgerLater, reconcileRun(ledgerLater))
		Expect(budget().Status.Reserved).To(Equal("6"))
	})

	It("rebuilds a lost ledger from the active runs", func() {
		newRun(ledgerActive, "4")
		reconcileRun(ledgerActive)
		b := budget()
		b.Status = corev1beta1.SpendBudgetStatus{}
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		newRun(ledgerLater, "7")
		expectWaits(ledgerLater, reconcileRun(ledgerLater))
		b = budget()
		Expect(b.Status.Reserved).To(Equal("4"))
		Expect(b.Status.Reservations).To(HaveLen(1))
		Expect(b.Status.Reservations[0].Agent).To(Equal(ledgerActive))
	})

	// jobEnv returns the values of the name in the agent container of the Job of a run.
	jobEnv := func(job, name string) []string {
		j := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: job}, j)).To(Succeed())
		var out []string
		for _, c := range j.Spec.Template.Spec.Containers {
			for _, e := range c.Env {
				if c.Name == agentContainer && e.Name == name {
					out = append(out, e.Value)
				}
			}
		}
		return out
	}
	// capEnv returns the values of the egress byte cap in the agent container of the Job of a run.
	capEnv := func(job string) []string { return jobEnv(job, egressCapEnv) }
	setEgressLimit := func(limit string) {
		b := budget()
		q := resource.MustParse(limit)
		b.Spec.EgressBytes = &q
		Expect(k8sClient.Update(ctx, b)).To(Succeed())
	}

	It("adds the egress bytes of a run to the period at the revoke, and caps the next run", func() {
		totals := &fakeEgressTotals{bytes: map[string]int64{}}
		r.Egress, r.EgressTotals = testEgress, totals
		setEgressLimit("1000")
		newRun(ledgerRun1, "1")
		reconcileRun(ledgerRun1)
		Expect(run(ledgerRun1).Status.Phase).To(Equal(corev1beta1.AgentRunning))
		Expect(capEnv(ledgerJob1)).To(Equal([]string{"1000"}))
		// With no egressBytesPerRun, each proxy replica applies the full cap, as before.
		Expect(jobEnv(ledgerJob1, egressCapSplitEnv)).To(BeEmpty())
		Expect(jobEnv(ledgerJob1, egressAtCapEnv)).To(BeEmpty())

		By("the proxy does not answer, so the revoke fails and keeps the reservation")
		totals.bytes[string(run(ledgerRun1).UID)] = 400
		totals.err = errors.New("no proxy")
		endRunJob(ctx, types.NamespacedName{Namespace: ns, Name: ledgerJob1}, batchv1.JobComplete)
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ledgerRun1}})
		Expect(err).To(MatchError(totals.err))
		Expect(budget().Status.EgressBytes).To(BeZero())
		Expect(budget().Status.Reservations).To(HaveLen(1))

		By("the revoke tries again and adds the run total")
		totals.err = nil
		reconcileRun(ledgerRun1)
		b := budget()
		Expect(b.Status.EgressBytes).To(Equal(int64(400)))
		Expect(b.Status.Reservations).To(BeEmpty())
		Expect(totals.runs).To(ConsistOf(string(run(ledgerRun1).UID), string(run(ledgerRun1).UID)))

		By("the next run gets the remaining bytes of the period as its cap")
		newRun(ledgerRun2, "1")
		reconcileRun(ledgerRun2)
		Expect(capEnv("kd-" + ledgerRun2)).To(Equal([]string{"600"}))

		By("a repeated revoke does not count the run again")
		reconcileRun(ledgerRun1)
		Expect(budget().Status.EgressBytes).To(Equal(int64(400)))
	})

	It("waits for a proxy pod that is not ready, and after the wait settles the ready totals with an event", func() {
		rec := events.NewFakeRecorder(4)
		totals := &fakeEgressTotals{bytes: map[string]int64{}}
		r.Egress, r.EgressTotals, r.Recorder = testEgress, totals, rec
		setEgressLimit("1000")
		newRun(ledgerRun1, "1")
		reconcileRun(ledgerRun1)
		uid := string(run(ledgerRun1).UID)
		totals.bytes[uid] = 300
		totals.err = &PartialTotalsError{Pods: []string{"proxy-1"}}
		endRunJob(ctx, types.NamespacedName{Namespace: ns, Name: ledgerJob1}, batchv1.JobComplete)
		request := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: ledgerRun1}}
		_, err := r.Reconcile(ctx, request)
		Expect(err).To(MatchError(totals.err))

		By("the run ended 1 minute ago, so the revoke tries again and keeps the reservation")
		a := run(ledgerRun1)
		a.Status.CompletedAt = &metav1.Time{Time: clock.Add(-time.Minute)}
		Expect(k8sClient.Status().Update(ctx, a)).To(Succeed())
		_, err = r.Reconcile(ctx, request)
		Expect(err).To(MatchError(totals.err))
		Expect(budget().Status.Reservations).To(HaveLen(1))
		Expect(budget().Status.EgressBytes).To(BeZero())
		Expect(rec.Events).To(BeEmpty())

		By("the wait ends, and settle counts the totals of the ready proxy pods")
		clock = clock.Add(egressTotalsWait)
		reconcileRun(ledgerRun1)
		b := budget()
		Expect(b.Status.Reservations).To(BeEmpty())
		Expect(b.Status.EgressBytes).To(Equal(int64(300)))
		var e string
		Expect(rec.Events).To(Receive(&e))
		Expect(e).To(ContainSubstring("Warning " + reasonEgressTotalsPartial))
		Expect(e).To(ContainSubstring("proxy-1"))
	})

	It("holds a run when the egress bytes of the period are at the limit", func() {
		r.Egress, r.EgressTotals = testEgress, &fakeEgressTotals{}
		setEgressLimit("1000")
		b := budget()
		b.Status.PeriodStart = &metav1.Time{Time: time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)}
		b.Status.PeriodEnd = &metav1.Time{Time: time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)}
		b.Status.Spend, b.Status.Reserved, b.Status.EgressBytes = "0", "0", 1000
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		newRun(ledgerRun1, "1")
		expectWaits(ledgerRun1, reconcileRun(ledgerRun1))
		Expect(meta.FindStatusCondition(run(ledgerRun1).Status.Conditions, condProvisioned).Message).
			To(ContainSubstring("egress bytes 1000 of the period are at the limit 1000"))

		By("the next period has no egress bytes, and the run starts")
		clock = day1.Add(24 * time.Hour)
		reconcileRun(ledgerRun1)
		Expect(run(ledgerRun1).Status.Phase).To(Equal(corev1beta1.AgentRunning))
		Expect(budget().Status.EgressBytes).To(BeZero())
		Expect(capEnv(ledgerJob1)).To(Equal([]string{"1000"}))
	})

	It("does not read or cap the egress bytes of a period with no egressBytes", func() {
		totals := &fakeEgressTotals{}
		r.Egress, r.EgressTotals = testEgress, totals
		newRun(ledgerRun1, "1")
		reconcileRun(ledgerRun1)
		Expect(capEnv(ledgerJob1)).To(BeEmpty())
		endRunJob(ctx, types.NamespacedName{Namespace: ns, Name: ledgerJob1}, batchv1.JobComplete)
		reconcileRun(ledgerRun1)
		b := budget()
		Expect(b.Status.Reservations).To(BeEmpty())
		Expect(b.Status.EgressBytes).To(BeZero())
		Expect(totals.runs).To(BeEmpty())
	})

	// setEgressPerRun sets the period limit, the reservation of each run and the action at the cap.
	setEgressPerRun := func(limit, perRun string, atCap corev1beta1.EgressAtCap) {
		b := budget()
		l, p := resource.MustParse(limit), resource.MustParse(perRun)
		b.Spec.EgressBytes, b.Spec.EgressBytesPerRun, b.Spec.EgressAtCap = &l, &p, atCap
		Expect(k8sClient.Update(ctx, b)).To(Succeed())
	}
	const (
		gi = int64(1) << 30
		// overshoot is the most that the proxy lets a run with one open connection go above its cap:
		// one copy step of 32 KiB for each direction.
		overshoot = int64(2 * 32 << 10)
	)

	It("reserves the egress bytes of each run, and holds a run that does not fit", func() {
		totals := &fakeEgressTotals{bytes: map[string]int64{}}
		r.Egress, r.EgressTotals = testEgress, totals
		setEgressPerRun("10Gi", "4Gi", corev1beta1.EgressAtCapClose)
		newRun(ledgerRun1, "1")
		newRun(ledgerRun2, "1")
		newRun(ledgerRun3, "1")

		By("each run gets its reservation as its cap, and the close at the cap")
		reconcileRun(ledgerRun1)
		reconcileRun(ledgerRun2)
		for _, job := range []string{ledgerJob1, "kd-" + ledgerRun2} {
			Expect(capEnv(job)).To(Equal([]string{strconv.FormatInt(4*gi, 10)}))
			Expect(jobEnv(job, egressAtCapEnv)).To(Equal([]string{egressAtCapClose}))
			// The cap is a reservation, so each proxy replica applies only its part of the cap.
			Expect(jobEnv(job, egressCapSplitEnv)).To(Equal([]string{egressCapSplitReplicas}))
		}
		b := budget()
		Expect(b.Status.EgressReserved).To(Equal(8 * gi))
		Expect(b.Status.Reservations).To(HaveLen(2))
		Expect(b.Status.Reservations[0].EgressBytes).To(Equal(4 * gi))

		By("run 3 waits, because 8Gi + 4Gi is more than 10Gi")
		expectWaits(ledgerRun3, reconcileRun(ledgerRun3))
		c := meta.FindStatusCondition(run(ledgerRun3).Status.Conditions, condProvisioned)
		Expect(c.Message).To(ContainSubstring("egress reservations"))

		By("the settle step replaces the reservation of run 1 with its measured total")
		totals.bytes[string(run(ledgerRun1).UID)] = 4*gi + overshoot
		endRunJob(ctx, types.NamespacedName{Namespace: ns, Name: ledgerJob1}, batchv1.JobComplete)
		reconcileRun(ledgerRun1)
		b = budget()
		Expect(b.Status.EgressBytes).To(Equal(4*gi + overshoot))
		Expect(b.Status.EgressReserved).To(Equal(4 * gi))
		Expect(b.Status.Reservations).To(HaveLen(1))

		By("run 3 still waits, because the measured total and the reservation of run 2 leave less than 4Gi")
		expectWaits(ledgerRun3, reconcileRun(ledgerRun3))

		By("run 2 ends with 1Gi, and run 3 starts with its reservation")
		totals.bytes[string(run(ledgerRun2).UID)] = gi
		endRunJob(ctx, types.NamespacedName{Namespace: ns, Name: "kd-" + ledgerRun2}, batchv1.JobComplete)
		reconcileRun(ledgerRun2)
		reconcileRun(ledgerRun3)
		Expect(run(ledgerRun3).Status.Phase).To(Equal(corev1beta1.AgentRunning))
		Expect(capEnv("kd-" + ledgerRun3)).To(Equal([]string{strconv.FormatInt(4*gi, 10)}))
		b = budget()
		Expect(b.Status.EgressBytes).To(Equal(5*gi + overshoot))
		Expect(b.Status.EgressReserved).To(Equal(4 * gi))
	})

	It("keeps concurrent runs in the period limit, plus the bound of the proxy", func() {
		totals := &fakeEgressTotals{bytes: map[string]int64{}}
		r.Egress, r.EgressTotals = testEgress, totals
		setEgressPerRun("8Gi", "4Gi", corev1beta1.EgressAtCapClose)
		const count = 6
		names := make([]string, 0, count)
		for i := range count {
			names = append(names, fmt.Sprintf("race-%d", i))
			newRun(names[i], "1")
		}

		By("6 reconciles at the same time: the status update with the resourceVersion is the lock")
		var wg sync.WaitGroup
		for _, name := range names {
			wg.Add(1)
			go func() {
				defer GinkgoRecover()
				defer wg.Done()
				req := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}
				// A reconcile that loses the status update gets a conflict, and tries again.
				for range 50 {
					if _, err := r.Reconcile(ctx, req); err == nil {
						return
					}
				}
				Fail("the reconcile of " + name + " did not pass")
			}()
		}
		wg.Wait()

		By("only 2 runs start, and the sum of their caps is the period limit")
		var started []string
		var caps int64
		for _, name := range names {
			if run(name).Status.Phase != corev1beta1.AgentRunning {
				continue
			}
			started = append(started, name)
			env := capEnv("kd-" + name)
			Expect(env).To(HaveLen(1))
			n, err := strconv.ParseInt(env[0], 10, 64)
			Expect(err).NotTo(HaveOccurred())
			caps += n
		}
		Expect(started).To(HaveLen(2))
		Expect(caps).To(Equal(8 * gi))
		b := budget()
		Expect(b.Status.EgressReserved).To(Equal(8 * gi))
		Expect(b.Status.Reservations).To(HaveLen(2))

		By("each run moves its cap and the bound of the proxy, and the period stays in the limit plus the bounds")
		for _, name := range started {
			totals.bytes[string(run(name).UID)] = 4*gi + overshoot
			endRunJob(ctx, types.NamespacedName{Namespace: ns, Name: "kd-" + name}, batchv1.JobComplete)
			reconcileRun(name)
		}
		b = budget()
		Expect(b.Status.EgressReserved).To(BeZero())
		Expect(b.Status.EgressBytes).To(Equal(8*gi + 2*overshoot))
		Expect(b.Status.EgressBytes).To(BeNumerically("<=", b.Spec.EgressBytes.Value()+int64(len(started))*overshoot))

		By("no other run starts in the period")
		for _, name := range names {
			if !slices.Contains(started, name) {
				reconcileRun(name)
				Expect(run(name).Status.Phase).To(Equal(corev1beta1.AgentPending))
			}
		}
	})

	It("keeps the egress reservations in a rebuild of the ledger", func() {
		r.Egress = testEgress
		setEgressPerRun("10Gi", "4Gi", "")
		newRun(ledgerActive, "1")
		reconcileRun(ledgerActive)
		Expect(budget().Status.EgressReserved).To(Equal(4 * gi))

		By("a change of spec.period rebuilds the ledger with the reservation of the old status")
		b := budget()
		q := resource.MustParse("3Gi")
		b.Spec.Period, b.Spec.EgressBytesPerRun = corev1beta1.SpendPeriodMonth, &q
		Expect(k8sClient.Update(ctx, b)).To(Succeed())
		newRun(ledgerLater, "1")
		reconcileRun(ledgerLater)
		b = budget()
		Expect(b.Status.Reservations).To(HaveLen(2))
		Expect(b.Status.Reservations[0].EgressBytes).To(Equal(4 * gi))
		Expect(b.Status.EgressReserved).To(Equal(7 * gi))

		By("a lost status gives each active run the current reservation size")
		b.Status = corev1beta1.SpendBudgetStatus{}
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		newRun(ledgerNext, "1")
		reconcileRun(ledgerNext)
		b = budget()
		Expect(b.Status.Reservations).To(HaveLen(3))
		Expect(b.Status.EgressReserved).To(Equal(9 * gi))
	})

	It("removes a cap value from the Agent spec, and gives no cap without the egress proxy", func() {
		setEgressLimit("1000")
		a := &corev1beta1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: ledgerRun1, Namespace: ns},
			Spec: corev1beta1.AgentSpec{Image: "registry.k8s.io/pause:3.9", Command: []string{"/ledger"},
				Model: "ledger-model", Budget: resource.MustParse("1"), DeadlineSeconds: 600},
		}
		keep := corev1.EnvVar{Name: "KEEP_ME", Value: "1"}
		pod := corev1.PodSpec{Containers: []corev1.Container{{Name: agentContainer,
			Env: []corev1.EnvVar{{Name: egressCapEnv, Value: "999999"}, {Name: egressAtCapEnv, Value: "Refuse"},
				{Name: egressCapSplitEnv, Value: egressCapSplitReplicas}, keep}}}}
		Expect(r.setEgressCap(ctx, a, &pod)).To(Succeed())
		Expect(pod.Containers[0].Env).To(Equal([]corev1.EnvVar{keep}))
		r.Egress = testEgress
		Expect(r.setEgressCap(ctx, a, &pod)).To(Succeed())
		Expect(pod.Containers[0].Env).To(Equal([]corev1.EnvVar{keep, {Name: egressCapEnv, Value: "1000"}}))

		By("the close at the cap comes only from the SpendBudget")
		b := budget()
		b.Spec.EgressAtCap = corev1beta1.EgressAtCapClose
		Expect(k8sClient.Update(ctx, b)).To(Succeed())
		pod.Containers[0].Env = []corev1.EnvVar{{Name: egressAtCapEnv, Value: "Refuse"}, keep}
		Expect(r.setEgressCap(ctx, a, &pod)).To(Succeed())
		Expect(pod.Containers[0].Env).To(Equal([]corev1.EnvVar{keep, {Name: egressCapEnv, Value: "1000"},
			{Name: egressAtCapEnv, Value: egressAtCapClose}}))

		By("a run with a key and no egress reservation gets the reservation size, but not more than the room")
		b = budget()
		q := resource.MustParse("700")
		b.Spec.EgressBytesPerRun = &q
		Expect(k8sClient.Update(ctx, b)).To(Succeed())
		Expect(r.setEgressCap(ctx, a, &pod)).To(Succeed())
		Expect(pod.Containers[0].Env[1]).To(Equal(corev1.EnvVar{Name: egressCapEnv, Value: "700"}))
		Expect(pod.Containers[0].Env[2]).To(Equal(corev1.EnvVar{Name: egressCapSplitEnv, Value: egressCapSplitReplicas}))
		b = budget()
		b.Status.EgressBytes, b.Status.EgressReserved = 300, 600
		Expect(k8sClient.Status().Update(ctx, b)).To(Succeed())
		Expect(r.setEgressCap(ctx, a, &pod)).To(Succeed())
		Expect(pod.Containers[0].Env[1]).To(Equal(corev1.EnvVar{Name: egressCapEnv, Value: "100"}))
	})
})

// fakeEgressTotals gives the egress bytes of each run, and records the run of each read.
type fakeEgressTotals struct {
	bytes map[string]int64
	err   error
	runs  []string
}

func (f *fakeEgressTotals) RunBytes(_ context.Context, runID string) (int64, error) {
	f.runs = append(f.runs, runID)
	return f.bytes[runID], f.err
}
