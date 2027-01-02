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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/gateway"
	"github.com/mohanraj00/koodam/test/utils"
)

// insertInto is the start of a row in the dump of the gateway database.
var insertInto = regexp.MustCompile(`^INSERT INTO public\."?(\w+)`)

// recordTables gives back the rows of each table of the gateway database that has a row.
func recordTables() map[string]string {
	GinkgoHelper()
	out, err := utils.Stdout(exec.Command("kubectl", "-n", systemNS, "exec", "deployment/"+release+"-postgres", "--",
		"pg_dump", "-U", "litellm", "--data-only", "--inserts", "litellm"))
	Expect(err).NotTo(HaveOccurred(), "The dump of the gateway database did not work.")
	tables, table := map[string]*strings.Builder{}, ""
	for line := range strings.Lines(out) {
		if m := insertInto.FindStringSubmatch(line); m != nil {
			table = m[1]
			if tables[table] == nil {
				tables[table] = &strings.Builder{}
			}
		}
		if table != "" {
			tables[table].WriteString(line)
		}
	}
	rows := map[string]string{}
	for name, text := range tables {
		rows[name] = text.String()
	}
	return rows
}

// expectNoBodyInRecords makes one model call of the App version with a different marker in the
// request body, the answer, the caller and the tenant. The namespace of the App is its own marker.
// Then it searches each record of docs/records.md (#669). No output of the test has a body marker.
// With protected, the App is in apps.protectedRecords (#707). The test then also sends refused calls
// and more markers, and only the restricted records of docs/protected-records.md can have a label.
func expectNoBodyInRecords(namespace, version, appURL string, protected bool) {
	GinkgoHelper()
	random := func() string {
		b := make([]byte, 6)
		_, err := rand.Read(b)
		Expect(err).NotTo(HaveOccurred())
		return hex.EncodeToString(b)
	}
	// fake_responses.py answers with the marker of the request in the reverse order.
	body := random()
	reply := []byte(body)
	slices.Reverse(reply)
	caller, tenant := "marker-caller-"+random(), "marker-tenant-"+random()
	markers := map[string]string{
		utils.MarkerRequest: "marker-body-" + body, utils.MarkerResponse: "marker-reply-" + string(reply),
		utils.MarkerCaller: caller, utils.MarkerTenant: tenant, utils.MarkerNamespace: namespace,
	}
	dir, err := utils.GetProjectDir()
	Expect(err).NotTo(HaveOccurred())
	page, err := os.ReadFile(filepath.Join(dir, "docs", "records.md"))
	Expect(err).NotTo(HaveOccurred())
	list, err := utils.ReadRecordList(string(page))
	Expect(err).NotTo(HaveOccurred())

	quotaName, path, headers := "records", "/model?token", map[string]string{}
	if protected {
		for _, name := range []string{"App ingress span", "Gateway log", "Gateway database log", "Manager log"} {
			Expect(list).To(HaveKey(name))
			list[name] = slices.DeleteFunc(list[name], func(kind string) bool {
				return kind == utils.MarkerCaller || kind == utils.MarkerTenant
			})
		}
		for _, kind := range []string{"path", "query", "sender", "baggage", "host", "model"} {
			markers[kind] = "marker-" + kind + "-" + random()
		}
		markers["trace ID"] = random() + random() + "00000001"
		// The name of a TenantQuota can be the label.
		quotaName = tenant
		path = "/model/" + markers["path"] + "?token&q=" + markers["query"]
		headers = map[string]string{"X-Forwarded-For": markers["sender"], "Baggage": "id=" + markers["baggage"],
			"Traceparent": "00-" + markers["trace ID"] + "-00000000000000a1-01"}
	}

	By("making a TenantQuota of one request")
	quota := &corev1beta1.TenantQuota{ObjectMeta: metav1.ObjectMeta{Name: quotaName, Namespace: namespace},
		Spec: corev1beta1.TenantQuotaSpec{Tenant: tenant, Period: corev1beta1.TenantQuotaPeriodDay, Requests: new(int64(1))}}
	Expect(k8s.Create(ctx, quota)).To(Succeed())
	DeferCleanup(func() {
		_ = k8s.Delete(ctx, quota)
		Eventually(func() error { return k8s.Get(ctx, client.ObjectKeyFromObject(quota), &corev1beta1.TenantQuota{}) },
			2*time.Minute, time.Second).ShouldNot(Succeed(), "The finalizer kept the TenantQuota.")
	})
	condition := func(kind string) func() bool {
		return func() bool {
			q := &corev1beta1.TenantQuota{}
			return k8s.Get(ctx, client.ObjectKeyFromObject(quota), q) == nil && meta.IsStatusConditionTrue(q.Status.Conditions, kind)
		}
	}
	Eventually(condition(corev1beta1.TenantQuotaReady), 2*time.Minute, time.Second).Should(BeTrue(), "The TenantQuota is not Ready.")

	By("making one App model call with a marker in each field")
	token := claimTokenFor(caller, tenant, "")
	// send makes one request to the App, and gives back the status and the answer.
	send := func(token string, more map[string]string) (int, string) {
		GinkgoHelper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(appURL, "/")+path, nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set(corev1beta1.AppVersionHeader, version)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Koodam-Test-Input", markers[utils.MarkerRequest])
		for _, h := range []map[string]string{headers, more} {
			for name, value := range h {
				req.Header.Set(name, value)
			}
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return 0, ""
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	answer := ""
	Eventually(func() (status int) {
		status, answer = send(token, nil)
		return status
	}, 2*time.Minute, 2*time.Second).Should(Equal(http.StatusOK), "The request to the App did not work.")
	Expect(answer == markers[utils.MarkerResponse]).To(BeTrue(), "The App did not get the marker of the model answer.")

	By("waiting for the manager to write the exceeded quota, and then raising the quota")
	Eventually(condition(corev1beta1.TenantQuotaExceeded), 3*time.Minute, 2*time.Second).Should(BeTrue(),
		"The manager did not count the model call.")
	checks, check := expectClaimCheck(systemNS, namespace, version)
	limits := ""
	Eventually(func() bool {
		limits, err = utils.Stdout(exec.Command("kubectl", "-n", checks, "get", "configmap", check, "-o", "yaml"))
		return err == nil && strings.Contains(limits, tenant)
	}, time.Minute, time.Second).Should(BeTrue(), "The limits file does not have the tenant.")
	if protected {
		By("sending a request of a tenant at its quota")
		Eventually(func() int { status, _ := send(token, nil); return status }, 3*time.Minute, 2*time.Second).
			Should(Equal(http.StatusTooManyRequests), "The claim check did not refuse the tenant.")
	}
	Eventually(func() error {
		q := &corev1beta1.TenantQuota{}
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(quota), q); err != nil {
			return err
		}
		q.Spec.Requests = new(int64(50))
		return k8s.Update(ctx, q)
	}, time.Minute, time.Second).Should(Succeed())
	Eventually(condition(corev1beta1.TenantQuotaExceeded), 2*time.Minute, 2*time.Second).Should(BeFalse())

	if protected {
		expectRefusals(namespace, version, token, markers, send)
	}

	By("making a customer lookup of the gateway")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gatewayURL+"/customer/info?end_user_id="+
		url.QueryEscape(gateway.TenantCustomerID(namespace, tenant)), nil)
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+masterKey)
	resp, err := httpClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	_ = resp.Body.Close()
	Expect(resp.StatusCode).To(Equal(http.StatusOK))

	By("reading each record")
	read := func(args ...string) string {
		GinkgoHelper()
		out, err := utils.Stdout(exec.Command("kubectl", args...))
		// The output can have a marker, so the message has the arguments only.
		Expect(err == nil).To(BeTrue(), "kubectl "+strings.Join(args, " ")+" did not work.")
		return out
	}
	logs := func(ns, selector string) string {
		GinkgoHelper()
		return read("-n", ns, "logs", "-l", selector, "--all-containers", "--tail=-1")
	}
	pods := &corev1.PodList{}
	selector := "koodam.dev/claim-app-version=" + version
	Expect(k8s.List(ctx, pods, client.InNamespace(checks), client.MatchingLabels{"koodam.dev/claim-app-version": version})).To(Succeed())
	Expect(pods.Items).NotTo(BeEmpty())
	pf := exec.Command("kubectl", "-n", checks, "port-forward", "pod/"+pods.Items[0].Name, "15079:15079")
	Expect(pf.Start()).To(Succeed())
	DeferCleanup(func() { _ = pf.Process.Kill(); _ = pf.Wait() })
	claimMetrics := ""
	Eventually(func() bool {
		resp, err := httpClient.Get("http://127.0.0.1:15079/metrics")
		if err != nil {
			return false
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		claimMetrics = string(b)
		return err == nil && resp.StatusCode == http.StatusOK
	}, time.Minute, time.Second).Should(BeTrue(), "The metrics of the claim check are not available.")
	metricsToken, scrape := managerMetrics()
	managerText := ""
	Eventually(func() int {
		code, text := scrape(metricsToken)
		managerText = text
		return code
	}, 2*time.Minute, time.Second).Should(Equal(http.StatusOK), "The metrics of the manager are not available.")

	var gatewayLog, guardLines strings.Builder
	for line := range strings.Lines(read("-n", systemNS, "logs", "deployment/"+release+"-litellm", "--tail=-1")) {
		if strings.Contains(line, `"kind":"gateway-guard"`) {
			guardLines.WriteString(line)
		} else {
			gatewayLog.WriteString(line)
		}
	}
	records := []utils.Record{
		{Name: "App ingress span", Text: logs(checks, selector), Need: []string{utils.MarkerCaller, utils.MarkerTenant}},
		{Name: "Claim check metrics", Text: claimMetrics, Need: []string{utils.MarkerNamespace}},
		{Name: "Egress span", Text: logs(systemNS, "app.kubernetes.io/component=egress-proxy"), Need: []string{utils.MarkerNamespace}},
		{Name: "Gateway log", Text: gatewayLog.String(), Need: []string{utils.MarkerTenant, utils.MarkerNamespace}},
		{Name: "Gateway guard line", Text: guardLines.String(), Need: []string{utils.MarkerNamespace}},
		{Name: "Gateway database log", Text: read("-n", systemNS, "logs", "deployment/"+release+"-postgres", "--tail=-1")},
		{Name: "Manager log", Text: logs(systemNS, "control-plane=controller-manager"), Need: []string{utils.MarkerTenant, utils.MarkerNamespace}},
		{Name: "Manager metrics", Text: managerText},
		{Name: "Limits file", Text: limits, Need: []string{utils.MarkerTenant}},
		{Name: "TenantQuota", Text: read("-n", namespace, "get", "tenantquotas", "-o", "yaml"), Need: []string{utils.MarkerTenant}},
		{Name: "App and AppVersion", Text: read("-n", namespace, "get", "apps,appversions", "-o", "yaml"), Need: []string{utils.MarkerNamespace}},
		{Name: "Events", Text: read("-n", namespace, "get", "events", "-o", "yaml") + read("-n", checks, "get", "events", "-o", "yaml")},
	}
	gatewayConfig := strings.ToLower(read("-n", systemNS, "get", "deployment/"+release+"-litellm",
		"configmap/"+release+"-litellm", "-o", "yaml"))
	Expect(strings.Contains(gatewayConfig, "redis") || strings.Contains(gatewayConfig, "cache:")).To(BeFalse(),
		"The gateway has a cache store. Add it to docs/records.md and to this search.")
	records = append(records, utils.Record{Name: "Gateway cache", Empty: "no store, only the memory of the process"})
	tables := recordTables()
	for name, text := range tables {
		r := utils.Record{Name: name, Text: text}
		if name == "LiteLLM_SpendLogs" || name == "LiteLLM_EndUserTable" {
			r.Need = []string{utils.MarkerTenant}
		}
		records = append(records, r)
	}
	for name := range list {
		if _, ok := tables[name]; !ok && strings.HasPrefix(name, "LiteLLM_") {
			records = append(records, utils.Record{Name: name, Empty: "the table has no row"})
		}
	}
	for _, name := range []string{"LiteLLM_SpendLogs", "LiteLLM_EndUserTable"} {
		Expect(tables).To(HaveKey(name), "The gateway database has no record of the call.")
	}

	if protected {
		for i := range records {
			r := &records[i]
			switch r.Name {
			case "App ingress span", "Egress span", "Gateway guard line":
				Expect(strings.Contains(r.Text, `"profile":"protected"`)).To(BeTrue(), r.Name+" has no protected record.")
			}
			r.Need = slices.DeleteFunc(r.Need, func(kind string) bool { return !slices.Contains(list[r.Name], kind) })
			if r.Name == "Gateway log" {
				r.Need = nil
			}
		}
	}

	By("searching each record for each marker")
	slices.SortFunc(records, func(a, b utils.Record) int { return strings.Compare(a.Name, b.Name) })
	report, err := utils.SearchRecords(list, records, markers)
	for _, line := range report {
		_, _ = fmt.Fprintln(GinkgoWriter, line)
	}
	AddReportEntry("The search of the records", strings.Join(report, "\n"))
	Expect(err).NotTo(HaveOccurred())
}

// expectRefusals sends the calls that the claim check, the gateway and the egress proxy refuse,
// each with a marker.
func expectRefusals(namespace, version, token string, markers map[string]string,
	send func(string, map[string]string) (int, string)) {
	GinkgoHelper()
	By("waiting until the claim check accepts the tenant again")
	Eventually(func() int { status, _ := send(token, nil); return status }, 3*time.Minute, 2*time.Second).
		Should(Equal(http.StatusOK))

	By("sending a token with a wrong signature and a malformed token")
	for _, bad := range []string{token[:strings.LastIndex(token, ".")+1] + strings.Repeat("A", 86), markers[utils.MarkerCaller]} {
		status, _ := send(bad, nil)
		Expect(status).To(Equal(http.StatusUnauthorized))
	}

	By("making a model call that the gateway refuses")
	status, answer := send(token, map[string]string{"X-Test-Model": markers["model"]})
	Expect(status).To(Equal(http.StatusOK))
	Expect(strings.HasPrefix(answer, "4")).To(BeTrue(), "The gateway did not refuse the model.")

	By("calling a host that the egress proxy refuses or cannot reach")
	cmd := exec.Command("kubectl", "-n", namespace, "exec", "-i", "deployment/kd-"+version, "--", "python", "-c", `
import os, sys, urllib.error, urllib.request
proxy = urllib.request.ProxyHandler({"http": os.environ["KOODAM_GATEWAY_URL"]})
try:
    print(urllib.request.build_opener(proxy).open("http://" + sys.stdin.read() + ".invalid/", timeout=30).status)
except urllib.error.HTTPError as e:
    print(e.code)
`)
	cmd.Stdin = strings.NewReader(markers["host"])
	out, err := cmd.Output()
	Expect(err == nil).To(BeTrue(), "The call to the host did not run.")
	Expect(strings.TrimSpace(string(out))).To(MatchRegexp("^[45]..$"))
}

// protectApp adds the App to apps.protectedRecords with the Helm arguments of the spec. It waits
// until the new pods of each part run and the old pods are gone, because an old pod writes the
// default record. The flag is a flag of the new claim check.
func protectApp(namespace, app, version, flag string, args ...string) {
	GinkgoHelper()
	By("adding the App to the list of the protected records")
	installChart(append(args, "--set", "apps.protectedRecords[0]="+namespace+"/"+app)...)
	forwardGateway()
	Eventually(func(g Gomega) {
		checks, name := claimCheckOf(g, systemNS, namespace, version)
		out, err := utils.Stdout(exec.Command("kubectl", "-n", checks, "get", "deployment/"+name, "-o", "yaml"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.Contains(out, flag)).To(BeTrue(), "The claim check does not have "+flag+".")
	}, 2*time.Minute, time.Second).Should(Succeed())
	checks, _ := expectClaimCheck(systemNS, namespace, version)
	Eventually(func(g Gomega) {
		for _, ns := range []string{systemNS, checks} {
			pods := &corev1.PodList{}
			g.Expect(k8s.List(ctx, pods, client.InNamespace(ns))).To(Succeed())
			for _, pod := range pods.Items {
				g.Expect(pod.DeletionTimestamp).To(BeNil(), "The old pod %s is not gone.", pod.Name)
			}
		}
	}, 3*time.Minute, time.Second).Should(Succeed())
}
