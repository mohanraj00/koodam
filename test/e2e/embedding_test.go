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
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/egress"
	"github.com/mohanraj00/koodam/test/utils"
)

// embedApp is a search App for a book catalog. For the path /embed, it embeds the same text again
// and again until the gateway refuses a call, with a maximum of 10 calls. The answer has one line
// for each call: the status and the vector, or the status, the error type and the owner of the
// budget. The App makes all the calls in one request, because the claim check refuses a later
// request of a tenant at its quota. Each call has the tenant token of the request.
const embedApp = `
import http.server, json, os, time, urllib.error, urllib.request
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        lines = []
        while self.path == "/embed" and len(lines) < 10:
            lines.append(self.embed())
            if not lines[-1].startswith("200 "):
                break
            time.sleep(` + pause + `)
        body = "\n".join(lines).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def embed(self):
        with open(os.environ["KOODAM_GATEWAY_KEY_FILE"]) as f:
            key = f.read().strip()
        req = urllib.request.Request(os.environ["KOODAM_GATEWAY_URL"] + "/v1/embeddings",
            data=json.dumps({"model": os.environ["KOODAM_GATEWAY_MODEL"], "input": "` + embedText + `"}).encode(),
            headers={"Content-Type": "application/json", "Authorization": "Bearer " + key,
                "Koodam-Tenant-Token": self.headers.get("Koodam-Tenant-Token", "")})
        # The gateway address is the egress proxy. The call uses no proxy variable.
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        try:
            with opener.open(req, timeout=30) as r:
                return "200 " + str([float(n) for n in json.load(r)["data"][0]["embedding"]])
        except urllib.error.HTTPError as e:
            try:
                err = json.load(e)["error"]
                text = err["message"].replace(" ", "")
                owner = "tenant" if "EndUser=" in text else "key" if "Key=" in text else "unknown"
                return "%d %s %s" % (e.code, err["type"], owner)
            except Exception:
                return "%d %s" % (e.code, e.headers.get("Koodam-Reason"))
        except Exception as e:
            return "error " + type(e).__name__
    def log_message(self, *args):
        pass
http.server.ThreadingHTTPServer(("", 8080), H).serve_forever()
`

// embedText has 6 words and 26 characters. Thus testdata/fake_embeddings.py gives it 6 input
// tokens and the vector embedVector.
const (
	embedText   = "a tale of two quiet rivers"
	embedVector = "[6.0, 26.0, 1.0]"
)

// The embedding spec calls /llm/v1/embeddings through the egress proxy, with a fake embedding
// server behind the gateway. Each refusal has a call on the same route that works.
var _ = Describe("Embedding model", Ordered, Label("embedding"), func() {
	const (
		ns, fake, model = "koodam-e2e-embedding", "fake-embeddings", "fake-embeddings"
		appName, v1     = "catalog", "catalog-v1"
		// limited has a spend limit. open has no limit, so only the budget of the App stops it.
		limited, open = "branch-east", "branch-west"
		localPort     = "18180"
		route         = egress.LLMPrefix + "v1/embeddings"
		tokens        = 6
		// callCost is 6 input tokens at the input price of testdata/values-e2e.yaml.
		callCost = tokens * 0.00001
		// tolerance is for the sum of float values.
		tolerance = 1e-9
		// refused is the answer of the pinned gateway after a budget is used.
		refused = "422 budget_exceeded"
	)
	var koodam string

	// agentPod makes an Agent that waits for the file /tmp/end, and gives back its pod.
	agentPod := func(name, budget string, models ...string) (*corev1beta1.Agent, string) {
		GinkgoHelper()
		a := sampleAgent(name, "until [ -e /tmp/end ]; do sleep 1; done")
		a.Namespace, a.Spec.Model, a.Spec.Models = ns, "", models
		a.Spec.Budget = resource.MustParse(budget)
		Expect(k8s.Create(ctx, a)).To(Succeed())
		pod := ""
		Eventually(func(g Gomega) {
			pods := &corev1.PodList{}
			g.Expect(k8s.List(ctx, pods, client.InNamespace(ns), client.MatchingLabels{agentLabel: name})).To(Succeed())
			g.Expect(pods.Items).To(HaveLen(1))
			g.Expect(pods.Items[0].Status.Phase).To(Equal(corev1.PodRunning))
			pod = pods.Items[0].Name
		}, 3*time.Minute, time.Second).Should(Succeed(), "The pod of the Agent "+name+" does not run.")
		return a, pod
	}
	// embed makes one embedding call from the pod of an Agent with the run key. It gives back the
	// status with the vector, or the status with the error type. It does not give back the body of
	// a refusal.
	embed := func(pod string) string {
		out, err := exec.Command("kubectl", "exec", "-n", ns, pod, "--", "sh", "-c",
			`curl -sS -w '\n%{http_code}' --max-time 30 -H "Authorization: Bearer $OPENAI_API_KEY" `+
				`-H 'Content-Type: application/json' -d '{"model":"`+model+`","input":"`+embedText+`"}' `+
				`"$OPENAI_BASE_URL/embeddings"`).Output()
		if err != nil {
			return "kubectl exec: " + err.Error()
		}
		i := strings.LastIndex(string(out), "\n")
		var body struct {
			Data []struct {
				Embedding []json.Number `json:"embedding"`
			} `json:"data"`
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		if i < 0 || json.Unmarshal(out[:i], &body) != nil {
			return "The answer is not JSON."
		}
		status := string(out[i+1:])
		if len(body.Data) != 1 {
			return status + " " + body.Error.Type
		}
		vector := make([]string, 0, len(body.Data[0].Embedding))
		for _, n := range body.Data[0].Embedding {
			f, _ := n.Float64()
			vector = append(vector, strconv.FormatFloat(f, 'f', 1, 64))
		}
		return status + " [" + strings.Join(vector, ", ") + "]"
	}
	// search sends one request of the tenant to the path /embed of the App. It gives back the
	// count of calls that gave the vector, and the line of the refusal.
	search := func(tenant string) (int, string) {
		GinkgoHelper()
		token := claimTokenFor("embedding-e2e", tenant, "")
		slow := &http.Client{Timeout: time.Minute}
		var lines []string
		// Only an answer with no completed call gets a new try. Such an answer has no spend.
		Eventually(func() string {
			req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+localPort+"/embed", nil)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := slow.Do(req)
			if err != nil {
				return err.Error()
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				return err.Error()
			}
			lines = strings.Split(string(body), "\n")
			return fmt.Sprintf("%d %s", resp.StatusCode, lines[0])
		}, 2*time.Minute, 2*time.Second).Should(Equal("200 200 "+embedVector), "The first call of "+tenant+" has no vector.")
		last := len(lines) - 1
		for _, line := range lines[:last] {
			Expect(line).To(Equal("200 " + embedVector))
		}
		return last, lines[last]
	}
	// expectSpans checks that each model span of target has the embedding route. want is a matcher
	// for the count of spans of each status.
	expectSpans := func(target string, want OmegaMatcher) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			out, err := exec.Command(koodam, "-n", ns, "trace", target, "--json", "--proxy-namespace", systemNS).Output()
			g.Expect(err).NotTo(HaveOccurred())
			got := map[int]int{}
			for line := range strings.Lines(strings.TrimSpace(string(out))) {
				var sp egress.Span
				g.Expect(json.Unmarshal([]byte(line), &sp)).To(Succeed(), line)
				if sp.Kind != egress.KindLLM {
					continue
				}
				g.Expect(sp.Method+" "+sp.Path).To(Equal("POST "+route), line)
				got[sp.Status]++
			}
			g.Expect(got).To(want, "The spans of "+target+" are: "+string(out))
		}, time.Minute, 2*time.Second).Should(Succeed())
	}
	spendOf := func(g Gomega, text string) float64 {
		spend, err := strconv.ParseFloat(text, 64)
		g.Expect(err).NotTo(HaveOccurred(), "The spend is %q.", text)
		return spend
	}

	BeforeAll(func() {
		koodam = filepath.Join(GinkgoT().TempDir(), "koodam")
		_, err := utils.Run(exec.Command("go", "build", "-o", koodam, "./cmd/koodam"))
		Expect(err).NotTo(HaveOccurred())

		By("making the fake embedding server")
		dir, err := utils.GetProjectDir()
		Expect(err).NotTo(HaveOccurred())
		src, err := os.ReadFile(filepath.Join(dir, "test", "e2e", "testdata", "fake_embeddings.py"))
		Expect(err).NotTo(HaveOccurred())
		om := metav1.ObjectMeta{Name: fake, Namespace: systemNS, Labels: map[string]string{"app": fake}}
		server := &corev1.Pod{ObjectMeta: om, Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "fake", Image: pythonImage, Command: []string{"python", "-u", "-c", string(src)},
			ReadinessProbe: &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: "/", Port: intstr.FromInt32(8080)}}},
		}}}}
		svc := &corev1.Service{ObjectMeta: om, Spec: corev1.ServiceSpec{Selector: om.Labels,
			Ports: []corev1.ServicePort{{Port: 8080, TargetPort: intstr.FromInt32(8080)}}}}
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		// The cleanups run in the reverse order, so the chart of the suite comes back last.
		DeferCleanup(func() {
			By("installing the chart of the suite again")
			installChart()
		})
		DeferCleanup(func() {
			for _, o := range []client.Object{&corev1beta1.Agent{}, &corev1beta1.AppVersion{}, &corev1beta1.TenantQuota{}} {
				_ = k8s.DeleteAllOf(ctx, o, client.InNamespace(ns))
			}
			// The controller must remove the finalizers before the namespace goes.
			Eventually(func(g Gomega) {
				for _, l := range []client.ObjectList{&corev1beta1.AgentList{}, &corev1beta1.AppVersionList{},
					&corev1beta1.TenantQuotaList{}} {
					g.Expect(k8s.List(ctx, l, client.InNamespace(ns))).To(Succeed())
					g.Expect(meta.LenList(l)).To(BeZero(), "A finalizer kept an object: %T", l)
				}
			}, 2*time.Minute, time.Second).Should(Succeed())
			for _, o := range []client.Object{namespace, svc, server} {
				_ = k8s.Delete(ctx, o)
			}
		})
		for _, o := range []client.Object{namespace, server, svc} {
			Expect(k8s.Create(ctx, o)).To(Succeed())
		}

		By("upgrading the chart with the egress proxy and the claim check")
		values := filepath.Join(GinkgoT().TempDir(), "values-embedding.yaml")
		Expect(os.WriteFile(values, []byte(egressProxyValues()+
			"workspace:\n  networkPolicy:\n    namespaces: ["+ns+"]\ntenants:\n  usageInterval: 5s\n"), 0o600)).To(Succeed())
		installChart("-f", values, "-f", claimValues())
		_, err = utils.Run(exec.Command("kubectl", "wait", "-n", systemNS, "pod/"+fake, "--for=condition=Ready",
			"--timeout=3m"))
		Expect(err).NotTo(HaveOccurred(), "The fake embedding server did not start.")
	})

	AfterEach(func() {
		if !CurrentSpecReport().Failed() {
			return
		}
		for _, args := range [][]string{
			{"get", "agents,apps,appversions,tenantquotas,pods", "-n", ns, "-o", "wide"},
			{"get", "agents,tenantquotas", "-n", ns, "-o", "yaml"},
			{"logs", "-n", systemNS, fake, "--tail", "50"},
			{"logs", "-n", systemNS, "-l", controllerSelector, "--tail", "100"},
		} {
			out, _ := utils.Run(exec.Command("kubectl", args...))
			_, _ = fmt.Fprintln(GinkgoWriter, out)
		}
	})

	It("gives a run a vector, records its spend and stops it at its budget", func() {
		const budget = "0.0001"
		a, pod := agentPod("indexer", budget, mockModel, model)
		_, noAccess := agentPod("no-access", "1", mockModel)

		By("making an embedding call with a key that permits the model")
		Eventually(func() string { return embed(pod) }, time.Minute, 2*time.Second).Should(Equal("200 " + embedVector))

		By("refusing the same call with a key that does not permit the model")
		Eventually(func() string { return embed(noAccess) }, time.Minute, 2*time.Second).Should(
			Equal("403 key_model_access_denied"))

		By("making calls until the budget is used")
		calls, answer := 1, ""
		for calls < 10 {
			time.Sleep(1500 * time.Millisecond)
			if answer = embed(pod); answer != "200 "+embedVector {
				break
			}
			calls++
		}
		Expect(answer).To(Equal(refused), "The gateway did not refuse a call after %d calls.", calls)
		expectSpans("agent/"+a.Name, And(HaveKeyWithValue(http.StatusOK, calls),
			HaveKeyWithValue(http.StatusUnprocessableEntity, 1)))
		expectSpans("agent/no-access", And(HaveKey(http.StatusForbidden), Not(HaveKey(http.StatusOK))))

		By("ending the run and reading its usage")
		_, err := utils.Run(exec.Command("kubectl", "exec", "-n", ns, pod, "--", "touch", "/tmp/end"))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool {
			_ = k8s.Get(ctx, client.ObjectKeyFromObject(a), a)
			return meta.IsStatusConditionTrue(a.Status.Conditions, "Revoked")
		}, 2*time.Minute, time.Second).Should(BeTrue(), "The Agent has no true Revoked condition.")
		u := a.Status.Usage
		Expect(u).NotTo(BeNil())
		spend := spendOf(Default, u.Spend)
		_, _ = fmt.Fprintf(GinkgoWriter, "embedding run: spend %g, calls %d, tokens %d/%d\n",
			spend, u.Calls, u.InputTokens, u.OutputTokens)
		Expect(spend).To(BeNumerically("~", float64(calls)*callCost, tolerance), "The spend is not the input price.")
		limit := a.Spec.Budget.AsApproximateFloat64()
		Expect(spend).To(BeNumerically(">=", limit), "The gateway refused a call before the budget.")
		Expect(spend-limit).To(BeNumerically("<=", callCost+tolerance), "The overspend is more than one call.")
		Expect([]int64{u.Calls, u.InputTokens, u.OutputTokens}).To(Equal([]int64{int64(calls), int64(calls) * tokens, 0}))
		Expect(u.Models).To(HaveLen(1), "Only the embedding model has a call.")
		Expect(u.Models[0].Model).To(Equal(model))
		Expect(spendOf(Default, u.Models[0].Spend)).To(BeNumerically("~", spend, tolerance))
	})

	It("stops a tenant at its spend limit and the App at its daily budget", func() {
		const tenantLimit, appBudget = "0.0001", "0.00025"
		quota := func(tenant string) *corev1beta1.TenantQuota {
			return &corev1beta1.TenantQuota{ObjectMeta: metav1.ObjectMeta{Name: tenant, Namespace: ns},
				Spec: corev1beta1.TenantQuotaSpec{Tenant: tenant}}
		}
		east := quota(limited)
		east.Spec.Spend = new(resource.MustParse(tenantLimit))
		for _, o := range []client.Object{east, quota(open),
			&corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns}},
			&corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: v1, Namespace: ns}, Spec: corev1beta1.AppVersionSpec{
				AppRef: corev1beta1.AppReference{Name: appName}, BudgetPerDay: new(resource.MustParse(appBudget)),
				Template: corev1beta1.AppVersionTemplate{Model: model,
					PodTemplate: corev1beta1.PodTemplate{Spec: corev1.PodSpec{Containers: []corev1.Container{{
						Name: corev1beta1.AppContainerName, Image: pythonImage, Command: []string{"python", "-u", "-c", embedApp},
						Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
						ReadinessProbe: &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{
							HTTPGet: &corev1.HTTPGetAction{Path: "/", Port: intstr.FromString("http")}}},
					}}}}}}},
		} {
			Expect(k8s.Create(ctx, o)).To(Succeed())
		}
		status := func(g Gomega, tenant string) corev1beta1.TenantQuotaStatus {
			q := &corev1beta1.TenantQuota{}
			g.Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: tenant}, q)).To(Succeed())
			return q.Status
		}
		Eventually(func(g Gomega) {
			for _, tenant := range []string{limited, open} {
				g.Expect(meta.IsStatusConditionTrue(status(g, tenant).Conditions, corev1beta1.TenantQuotaReady)).To(BeTrue(),
					"The TenantQuota "+tenant+" is not Ready.")
			}
			_, err := utils.Run(exec.Command("kubectl", "-n", ns, "rollout", "status", "deployment/kd-"+v1, "--timeout", "10s"))
			g.Expect(err).NotTo(HaveOccurred())
		}, 5*time.Minute, 2*time.Second).Should(Succeed(), "The App did not start.")
		// 15080 is the first port of the check container.
		checks, check := expectClaimCheck(systemNS, ns, v1)
		fwd := exec.Command("kubectl", "-n", checks, "port-forward", "deployment/"+check, localPort+":15080")
		fwd.Stdout, fwd.Stderr = GinkgoWriter, GinkgoWriter
		Expect(fwd.Start()).To(Succeed())
		DeferCleanup(func() { _ = fwd.Process.Kill() })

		By("making calls for the tenant with a spend limit until the gateway refuses a call")
		eastCalls, answer := search(limited)
		Expect(answer).To(Equal(refused+" tenant"), "The refusal is not from the limit of the tenant.")

		By("making calls for the other tenant with the same key until the budget of the App is used")
		westCalls, answer := search(open)
		Expect(answer).To(Equal(refused+" key"), "The refusal is not from the budget of the App.")

		By("reading the spend of each tenant and the spans of the App")
		Eventually(func(g Gomega) {
			for tenant, calls := range map[string]int{limited: eastCalls, open: westCalls} {
				s := status(g, tenant)
				g.Expect(s.Requests).To(Equal(int64(calls)), "The gateway did not count the calls of "+tenant+".")
				g.Expect(spendOf(g, s.Spend)).To(BeNumerically("~", float64(calls)*callCost, tolerance))
				g.Expect(meta.IsStatusConditionTrue(s.Conditions, corev1beta1.TenantQuotaExceeded)).To(Equal(tenant == limited))
			}
		}, 2*time.Minute, 2*time.Second).Should(Succeed())
		limit := resource.MustParse(tenantLimit)
		Expect(float64(eastCalls) * callCost).To(BeNumerically(">=", limit.AsApproximateFloat64()))
		Expect(float64(eastCalls-1)*callCost).To(BeNumerically("<", limit.AsApproximateFloat64()),
			"The tenant got more than one call above its limit.")
		limit = resource.MustParse(appBudget)
		Expect(float64(eastCalls+westCalls) * callCost).To(BeNumerically(">=", limit.AsApproximateFloat64()))
		Expect(float64(eastCalls+westCalls-1)*callCost).To(BeNumerically("<", limit.AsApproximateFloat64()),
			"The App got more than one call above its budget.")
		expectSpans("app/"+appName, And(HaveKeyWithValue(http.StatusOK, eastCalls+westCalls),
			HaveKeyWithValue(http.StatusUnprocessableEntity, 2)))
	})
})
