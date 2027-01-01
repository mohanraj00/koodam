//go:build e2e
// +build e2e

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

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/egress"
	"github.com/mohanraj00/koodam/test/utils"
)

// The batch run spec checks docs/batch-runs.md (#600). It upgrades the chart with the egress
// proxy, the zone zone-a and a host of zone-b, and gives the namespace a SpendBudget with
// egressBytes. A batch run that makes no model call gets a public file and writes an index file.
// At the end, the spec installs the chart of the suite again.
var _ = Describe("Batch run", Ordered, Label("egress"), func() {
	const (
		batchNS = "koodam-e2e-batch"
		// otherZone is a host of zone-b. The proxy refuses it before the name lookup, so the
		// name does not have to exist.
		otherZone = "mirror.zone-b.example.net"
		// The run budget is small, because the run makes no model call.
		runBudget = "0.01"
	)
	// The script of the batch run. It calls the host of the other zone, then gets the public file
	// and writes the index file. It prints the result of each step for the test. The first call
	// of a pod can lose a DNS packet (#500), so each call tries again.
	const script = `set -e
code=000
for i in 1 2 3 4 5; do
  code=$(curl -sS -o /tmp/zone.txt -w '%{http_code}' --max-time 10 http://` + otherZone + `/ || true)
  [ "$code" = 403 ] && break
  sleep 2
done
echo "zone-b: $code $(cat /tmp/zone.txt)"
test "$code" = 403
grep -q ` + egress.ReasonOutOfZone + ` /tmp/zone.txt
curl -fsS --retry 5 --retry-all-errors --retry-delay 2 --max-time 30 -o /tmp/catalog.html https://example.com/
tr -s ' <>' '\n' < /tmp/catalog.html | sort -u > /out/index.txt
echo "catalog-bytes: $(wc -c < /tmp/catalog.html)"
sha256sum /out/index.txt`

	var koodam string
	// first is the first batch run. The second spec uses its egress bytes.
	var first *corev1beta1.Agent

	// batchAgent is a batch run in batchNS with the smallest budget, no rules and one output file.
	batchAgent := func(name, script string) *corev1beta1.Agent {
		a := sampleAgent(name, script)
		a.Namespace = batchNS
		a.Spec.Budget = resource.MustParse(runBudget)
		a.Spec.Rules = nil
		a.Spec.DeadlineSeconds = 300
		a.Spec.Output = &corev1beta1.AgentOutput{Path: "/out/index.txt"}
		a.Spec.PodTemplate = &corev1beta1.PodTemplate{Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{{Name: "out", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
			Containers: []corev1.Container{{Name: "agent",
				VolumeMounts: []corev1.VolumeMount{{Name: "out", MountPath: "/out"}}}}}}
		return a
	}
	budget := func() *corev1beta1.SpendBudget {
		sb := &corev1beta1.SpendBudget{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: batchNS, Name: corev1beta1.SpendBudgetName}, sb)).To(Succeed())
		return sb
	}
	setEgressLimit := func(q resource.Quantity) {
		Eventually(func() error {
			sb := budget()
			sb.Spec.EgressBytes = &q
			return k8s.Update(ctx, sb)
		}, time.Minute, time.Second).Should(Succeed())
	}

	AfterEach(func() {
		if !CurrentSpecReport().Failed() {
			return
		}
		for _, args := range [][]string{
			{"-n", systemNS, "logs", "-l", controllerSelector, "--tail", "200"},
			{"-n", batchNS, "get", "agents,spendbudgets", "-o", "yaml"},
			{"-n", batchNS, "get", "events", "--sort-by=.lastTimestamp"},
			{"-n", batchNS, "logs", "-l", "batch.kubernetes.io/job-name", "--all-containers", "--prefix", "--tail", "50"},
		} {
			out, _ := utils.Run(exec.Command("kubectl", args...))
			_, _ = fmt.Fprintln(GinkgoWriter, out)
		}
	})

	BeforeAll(func() {
		koodam = filepath.Join(GinkgoT().TempDir(), "koodam")
		_, err := utils.Run(exec.Command("go", "build", "-o", koodam, "./cmd/koodam"))
		Expect(err).NotTo(HaveOccurred())

		values := egressProxyValues() + fmt.Sprintf(`workspace:
  networkPolicy:
    namespaces: [%s]
zone:
  name: zone-a
  egressHosts:
    %s: zone-b
`, batchNS, otherZone)
		file := filepath.Join(GinkgoT().TempDir(), "values-batch.yaml")
		Expect(os.WriteFile(file, []byte(values), 0o600)).To(Succeed())

		// The cleanups run in the reverse order: the namespace goes first, while the controller
		// can still revoke the runs. Then the chart of the suite comes back.
		DeferCleanup(func() {
			By("installing the chart of the suite again")
			installChart()
		})
		DeferCleanup(func() {
			_ = k8s.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: batchNS}})
			Eventually(func() error {
				return k8s.Get(ctx, client.ObjectKey{Name: batchNS}, &corev1.Namespace{})
			}, 5*time.Minute, 2*time.Second).ShouldNot(Succeed(), "The namespace "+batchNS+" was not deleted.")
		})
		Expect(client.IgnoreAlreadyExists(k8s.Create(ctx,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: batchNS}}))).To(Succeed())

		By("making the SpendBudget of the namespace with an egress byte limit")
		limit := resource.MustParse("1Gi")
		Expect(k8s.Create(ctx, &corev1beta1.SpendBudget{
			ObjectMeta: metav1.ObjectMeta{Name: corev1beta1.SpendBudgetName, Namespace: batchNS},
			Spec: corev1beta1.SpendBudgetSpec{PeriodLimits: corev1beta1.PeriodLimits{
				Period: corev1beta1.SpendPeriodDay, Spend: resource.MustParse("1"), EgressBytes: &limit}},
		})).To(Succeed())

		By("upgrading the chart with the egress proxy and the zone")
		installChart("-f", file)
	})

	It("runs a batch run under the egress proxy, the zone rule and the SpendBudget", func() {
		first = batchAgent("index-rebuild", script)
		By("making the batch run")
		Expect(k8s.Create(ctx, first)).To(Succeed())
		Eventually(func() corev1beta1.AgentPhase {
			_ = k8s.Get(ctx, client.ObjectKeyFromObject(first), first)
			return first.Status.Phase
		}, 5*time.Minute, time.Second).Should(BeElementOf(corev1beta1.AgentSucceeded, corev1beta1.AgentFailed))
		expectSucceeded(first)

		By("checking the condition TracedEgress")
		c := meta.FindStatusCondition(first.Status.Conditions, "TracedEgress")
		Expect(c).NotTo(BeNil(), "The Agent has no condition TracedEgress.")
		Expect(c.Status).To(Equal(metav1.ConditionTrue), "TracedEgress: %s %s", c.Reason, c.Message)

		By("comparing the output digest with the digest that the run computed")
		out, err := utils.Run(exec.Command("kubectl", "-n", batchNS, "logs", "job/"+first.Status.Job, "-c", "agent"))
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring("zone-b: 403 egress denied: " + egress.ReasonOutOfZone))
		m := regexp.MustCompile(`(?m)^([0-9a-f]{64})  /out/index\.txt$`).FindStringSubmatch(out)
		Expect(m).NotTo(BeNil(), "The run log has no digest of the index file: %s", out)
		Expect(first.Status.Output).NotTo(BeNil())
		Expect(first.Status.Output.Path).To(Equal("/out/index.txt"))
		Expect(first.Status.Output.SHA256).To(Equal(m[1]), "The status digest is not the digest of the file.")
		m = regexp.MustCompile(`(?m)^catalog-bytes: *([0-9]+)$`).FindStringSubmatch(out)
		Expect(m).NotTo(BeNil(), "The run log has no size of the public file: %s", out)
		catalogBytes, err := strconv.ParseInt(m[1], 10, 64)
		Expect(err).NotTo(HaveOccurred())
		Expect(catalogBytes).To(BeNumerically(">", 0))

		By("reading the spans of the run with koodam trace")
		Eventually(func(g Gomega) {
			out, err := utils.Run(exec.Command(koodam, "-n", batchNS, "trace", "agent/"+first.Name, "--json",
				"--proxy-namespace", systemNS))
			g.Expect(err).NotTo(HaveOccurred(), out)
			var denied, ok int
			for line := range strings.Lines(strings.TrimSpace(out)) {
				var sp egress.Span
				g.Expect(json.Unmarshal([]byte(line), &sp)).To(Succeed(), line)
				g.Expect(sp.Agent).To(Equal(first.Name))
				switch {
				case strings.TrimSuffix(sp.Host, ":80") == otherZone:
					g.Expect(sp.Result).To(Equal(egress.ResultDenied), line)
					g.Expect(sp.Reason).To(Equal(egress.ReasonOutOfZone), line)
					g.Expect(sp.Status).To(Equal(403), line)
					g.Expect(sp.Zone).To(Equal("zone-a"), "The span has no zone of the install: %s", line)
					denied++
				case (sp.Host == "example.com" || sp.SNI == "example.com") && sp.Result == egress.ResultOK:
					ok++
				}
			}
			g.Expect(denied).To(BeNumerically(">=", 1), "No span shows the refused call to the other zone.")
			g.Expect(ok).To(BeNumerically(">=", 1), "No span shows the call for the public file.")
		}, time.Minute, 2*time.Second).Should(Succeed())

		By("checking that the egress bytes of the run are in the SpendBudget ledger")
		Eventually(func(g Gomega) {
			sb := budget()
			g.Expect(sb.Status.EgressBytes).To(BeNumerically(">=", catalogBytes),
				"The ledger has fewer egress bytes than the public file.")
			g.Expect(sb.Status.Reservations).To(BeEmpty(), "The ledger still holds the run.")
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
	})

	It("makes a second run wait when the period has no room", func() {
		Expect(first).NotTo(BeNil(), "The first batch run did not run.")
		used := budget().Status.EgressBytes
		Expect(used).To(BeNumerically(">", 0))

		By("setting the egress byte limit to the bytes that the period used")
		setEgressLimit(*resource.NewQuantity(used, resource.BinarySI))

		By("making a second run")
		second := batchAgent("index-rebuild-2", "printf 'done\\n' > /out/index.txt")
		Expect(k8s.Create(ctx, second)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, client.ObjectKeyFromObject(second), second)).To(Succeed())
			g.Expect(second.Status.Phase).To(Equal(corev1beta1.AgentPending))
			c := meta.FindStatusCondition(second.Status.Conditions, "Provisioned")
			g.Expect(c).NotTo(BeNil())
			g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(c.Reason).To(Equal(corev1beta1.ReasonPeriodBudgetExceeded))
			g.Expect(meta.IsStatusConditionTrue(budget().Status.Conditions, corev1beta1.SpendBudgetExceeded)).
				To(BeTrue(), "The SpendBudget does not show a waiting run.")
		}, 2*time.Minute, time.Second).Should(Succeed())
		Expect(second.Status.KeyHash).To(BeEmpty(), "The waiting run has a key.")

		By("raising the limit and checking that the run starts")
		setEgressLimit(resource.MustParse("1Gi"))
		Eventually(func() corev1beta1.AgentPhase {
			_ = k8s.Get(ctx, client.ObjectKeyFromObject(second), second)
			return second.Status.Phase
		}, 3*time.Minute, time.Second).Should(Equal(corev1beta1.AgentSucceeded))
	})
})

var _ = Describe("Batch alert", Label("batch-alerts"), func() {
	It("finds a failed batch Agent by the slot of the alert", func() {
		const cronJob = "index-rebuild"
		slot := strconv.FormatInt(time.Now().Unix(), 10)
		agent := sampleAgent("index-rebuild-failed", "exit 17")
		agent.Spec.Budget = resource.MustParse("0.01")
		agent.Spec.DeadlineSeconds = 180
		agent.Spec.Rules = nil
		agent.Labels["batch.koodam.dev/schedule"] = cronJob
		agent.Labels["batch.koodam.dev/slot"] = slot
		Expect(k8s.Create(ctx, agent)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, client.ObjectKeyFromObject(agent), agent)).To(Succeed())
			g.Expect(agent.Status.Phase).To(Equal(corev1beta1.AgentFailed))
		}, 3*time.Minute, time.Second).Should(Succeed())

		By("reading the slot metric from the example observer")
		out, err := utils.Run(exec.Command("python3", "examples/batch-alerts/collect.py",
			"--namespace", runNS, "--cronjob", cronJob, "--first-slot", slot))
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring(fmt.Sprintf(
			`koodam_example_batch_slot_failed{namespace="%s",cronjob="%s",slot="%s"} 1`, runNS, cronJob, slot)))

		By("listing the failed Agent with the command in docs/batch-runs.md")
		out, err = utils.Run(exec.Command("kubectl", "-n", runNS, "get", "agents",
			"-l", "batch.koodam.dev/schedule="+cronJob+",batch.koodam.dev/slot="+slot,
			"-o", `jsonpath={range .items[?(@.status.phase=="Failed")]}{.metadata.name}{"\n"}{end}`))
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(strings.TrimSpace(out)).To(Equal(agent.Name))
	})
})
