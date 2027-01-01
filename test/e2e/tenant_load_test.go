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
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/appclaim"
)

const tenantLoadServer = `
import http.server, json, os, urllib.request
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        status, body = 200, b"ready"
        if self.path == "/model":
            try:
                with open(os.environ["KOODAM_GATEWAY_KEY_FILE"]) as f:
                    key = f.read().strip()
                req = urllib.request.Request(os.environ["KOODAM_GATEWAY_URL"] + "/v1/chat/completions",
                    data=json.dumps({"model": os.environ["KOODAM_GATEWAY_MODEL"],
                        "messages": [{"role": "user", "content": "hello"}]}).encode(),
                    headers={"Content-Type": "application/json", "Authorization": "Bearer " + key,
                        "Koodam-Tenant-Token": self.headers.get("Koodam-Tenant-Token", "")})
                opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
                with opener.open(req, timeout=30) as response:
                    body = json.load(response)["choices"][0]["message"]["content"].encode()
            except Exception:
                status, body = 502, b"model error"
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *args):
        pass
http.server.ThreadingHTTPServer(("", 8080), H).serve_forever()
`

const (
	loadWorkers       = 20
	loadPods          = 2
	loadWait          = 10 * time.Minute
	loadUsageInterval = 30 * time.Second
	loadLogLimit      = 50000
)

type tenantLoadAttempt struct {
	Tenant  int    `json:"tenant"`
	Pod     int    `json:"check_pod"`
	Stage   string `json:"stage"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Status  int    `json:"status"`
	Result  string `json:"result"`
}

func loadTenant(i int) string { return fmt.Sprintf("branch-%04d", i) }

// loadAttempt sends each measured request once. It only records fixed categories.
func loadAttempt(start time.Time, stage string, tenant, pod int, token, path, want string) (a tenantLoadAttempt) {
	a = tenantLoadAttempt{Tenant: tenant, Pod: pod, Stage: stage, StartMS: time.Since(start).Milliseconds()}
	defer func() { a.EndMS = time.Since(start).Milliseconds() }()
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", 18544+pod, path), nil)
	if err != nil {
		a.Result = "request-error"
		return a
	}
	req.Header.Set("Authorization", "Bearer "+token)
	r, err := (&http.Client{Timeout: 35 * time.Second}).Do(req)
	if err != nil {
		a.Result = "transport-error"
		if os.IsTimeout(err) {
			a.Result = "timeout"
		}
		return a
	}
	defer func() { _ = r.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	a.Status = r.StatusCode
	if err != nil {
		a.Result = "read-error"
		return a
	}
	a.Result = loadResponse(r.StatusCode, r.Header.Get(appclaim.ReasonHeader), string(b), want)
	return a
}

func loadResponse(status int, reason, body, want string) string {
	if status == http.StatusOK && body == want {
		return "answer"
	}
	quotaReason := corev1beta1.ReasonTenantQuotaExceeded
	if status == http.StatusTooManyRequests && reason == quotaReason && body == quotaReason+"\n" {
		return "quota-refusal"
	}
	return "wrong-answer"
}

func TestTenantLoadResponse(t *testing.T) {
	r := httptest.NewRecorder()
	r.Header().Set(appclaim.ReasonHeader, corev1beta1.ReasonTenantQuotaExceeded)
	http.Error(r, corev1beta1.ReasonTenantQuotaExceeded, http.StatusTooManyRequests)
	body := r.Body.String()
	if got := loadResponse(r.Code, r.Header().Get(appclaim.ReasonHeader), body, "mock answer"); got != "quota-refusal" {
		t.Fatalf("typed refusal got %s", got)
	}
	for _, mismatch := range []string{"", "another-reason"} {
		if got := loadResponse(r.Code, mismatch, body, "mock answer"); got != "wrong-answer" {
			t.Fatalf("unmatched reason got %s", got)
		}
	}
	if got := loadResponse(r.Code, r.Header().Get(appclaim.ReasonHeader), strings.TrimSuffix(body, "\n"), "mock answer"); got != "wrong-answer" {
		t.Fatalf("wrong body got %s", got)
	}
	if got := loadResponse(http.StatusOK, "", "mock answer", "mock answer"); got != "answer" {
		t.Fatalf("mock answer got %s", got)
	}
}

// loadWave gives one request to each tenant and divides the requests between the two check pods.
func loadWave(start time.Time, stage string, tokens []string, observe func(tenantLoadAttempt)) []tenantLoadAttempt {
	deadline := time.Now().Add(loadWait)
	attempts := make([]tenantLoadAttempt, len(tokens))
	jobs := make(chan int)
	var workers sync.WaitGroup
	for range loadWorkers {
		workers.Go(func() {
			for i := range jobs {
				if time.Now().After(deadline) {
					attempts[i] = tenantLoadAttempt{Tenant: i, Pod: i % loadPods, Stage: stage, Result: "not-attempted"}
				} else {
					attempts[i] = loadAttempt(start, stage, i, i%loadPods, tokens[i], "/model", "mock answer")
				}
				if observe != nil {
					observe(attempts[i])
				}
			}
		})
	}
	for i := range tokens {
		jobs <- i
	}
	close(jobs)
	workers.Wait()
	return attempts
}

// loadRefusal probes each check immediately after the model answer of a limited tenant.
func loadRefusal(start time.Time, seed tenantLoadAttempt, pod int, token string) []tenantLoadAttempt {
	var probes []tenantLoadAttempt
	deadline := time.Now().Add(loadWait)
	for time.Now().Before(deadline) {
		a := loadAttempt(start, "refusal-probe", seed.Tenant, pod, token, "/", "ready")
		probes = append(probes, a)
		if a.Result == "quota-refusal" {
			break
		}
		time.Sleep(5 * time.Second)
	}
	return probes
}

// loadReadCoverage extracts only the successful read times and HTTP error counts of the quota
// controller calls for this test namespace. Raw gateway logs are never in the result.
func loadReadCoverage(out, namespace string, start time.Time) map[string]any {
	seen := map[string]bool{}
	customers := map[string]bool{}
	counts := map[string]int{}
	var first, last time.Time
	for line := range strings.Lines(out) {
		prefix, request, ok := strings.Cut(line, `"`)
		fields := strings.Fields(request)
		stamp := strings.Fields(prefix)
		if !ok || len(fields) < 4 || len(stamp) == 0 {
			continue
		}
		t, timeErr := time.Parse(time.RFC3339Nano, stamp[0])
		status, statusErr := strconv.Atoi(fields[3])
		if timeErr != nil || statusErr != nil || t.Before(start) {
			continue
		}
		if fields[0] == "POST" && fields[1] == "/v1/chat/completions" {
			counts["model "+strconv.Itoa(status)]++
			continue
		}
		if fields[0] != "GET" {
			continue
		}
		u, err := url.ParseRequestURI(fields[1])
		if err != nil {
			continue
		}
		if u.Path == "/customer/list" {
			counts[u.Path+" "+strconv.Itoa(status)]++
			continue
		}
		id := u.Query().Get("end_user")
		if u.Path == "/customer/info" {
			id = u.Query().Get("end_user_id")
		}
		if (u.Path != "/customer/info" && u.Path != "/spend/logs/v2") || !strings.HasPrefix(id, namespace+"/branch-") {
			continue
		}
		counts[u.Path+" "+strconv.Itoa(status)]++
		if u.Path == "/customer/info" && status == 200 {
			customers[id] = true
		}
		if u.Path != "/spend/logs/v2" || status != 200 || seen[id] {
			continue
		}
		seen[id] = true
		if first.IsZero() {
			first = t
		}
		last = t
	}
	result := map[string]any{"distinct_usage_reads": len(seen), "distinct_customer_reads": len(customers), "http_counts": counts, "log_line_limit": loadLogLimit, "log_lines": strings.Count(out, "\n")}
	if !first.IsZero() {
		result["first_to_last_ms"] = last.Sub(first).Milliseconds()
		result["start_to_last_ms"] = last.Sub(start).Milliseconds()
	}
	return result
}

func TestTenantLoadReadCoverage(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	line := func(sec int, path string, status int) string {
		return fmt.Sprintf("%s INFO: client - \"GET %s HTTP/1.1\" %d OK\n", start.Add(time.Duration(sec)*time.Second).Format(time.RFC3339Nano), path, status)
	}
	customer := func(tenant string) string { return "/customer/info?end_user_id=load%2F" + tenant }
	usage := func(tenant string) string { return "/spend/logs/v2?page=1&end_user=load%2F" + tenant }
	logs := line(0, customer("branch-0001"), 200) + line(1, usage("branch-0001"), 200) + line(2, usage("branch-0001"), 200) + line(3, customer("branch-0002"), 200) + line(4, usage("branch-0002"), 500)
	logs += line(5, "/customer/list", 200) + line(6, usage("branch-0002"), 200) + line(7, "/spend/logs/v2?end_user=other%2Fbranch-0003", 200)
	logs += strings.Replace(line(8, "/v1/chat/completions", 502), "GET", "POST", 1)
	got := loadReadCoverage(logs, "load", start)
	if got["distinct_usage_reads"] != 2 || got["distinct_customer_reads"] != 2 || got["first_to_last_ms"] != int64(5000) || got["start_to_last_ms"] != int64(6000) {
		t.Fatalf("wrong read coverage: %v", got)
	}
	counts := got["http_counts"].(map[string]int)
	if counts["/spend/logs/v2 500"] != 1 || counts["/spend/logs/v2 200"] != 3 || counts["/customer/list 200"] != 1 || counts["model 502"] != 1 {
		t.Fatalf("wrong HTTP counts: %v", counts)
	}
	missing := loadReadCoverage(line(0, customer("branch-0001"), 200)+line(1, usage("branch-0001"), 500), "load", start)
	if missing["distinct_usage_reads"] != 0 {
		t.Fatalf("failed read gave coverage: %v", missing)
	}
}

// loadDB reads only aggregate PostgreSQL counters, with no SQL text, user data or credentials.
func loadDB() []string {
	out, err := exec.Command("kubectl", "-n", systemNS, "exec", "deployment/"+release+"-postgres", "--",
		"psql", "-U", "litellm", "-d", "litellm", "-Atc", "SELECT xact_commit+xact_rollback, blks_read, blks_hit FROM pg_stat_database WHERE datname='litellm'").Output()
	if err != nil {
		return nil
	}
	fields := strings.Split(strings.TrimSpace(string(out)), "|")
	for _, field := range fields {
		if _, err := strconv.ParseUint(field, 10, 64); err != nil {
			return nil
		}
	}
	return fields
}

// loadResources samples the kubelet counters at each poll. The pod names are test-generated.
func loadResources(nodes []corev1.Node, pods map[string]string) map[string]any {
	type counter struct {
		CPU struct {
			Total uint64 `json:"usageCoreNanoSeconds"`
		} `json:"cpu"`
		Memory struct {
			Bytes uint64 `json:"workingSetBytes"`
		} `json:"memory"`
	}
	result := map[string]any{}
	for _, node := range nodes {
		var summary struct {
			Pods []struct {
				counter
				PodRef struct {
					Name      string
					Namespace string
				} `json:"podRef"`
			} `json:"pods"`
		}
		out, err := clientset.CoreV1().RESTClient().Get().Resource("nodes").Name(node.Name).SubResource("proxy").Suffix("stats", "summary").DoRaw(ctx)
		if err != nil || json.Unmarshal(out, &summary) != nil {
			continue
		}
		for _, p := range summary.Pods {
			if role := pods[p.PodRef.Namespace+"/"+p.PodRef.Name]; role != "" {
				result[role] = map[string]uint64{"cpu_core_ns": p.CPU.Total, "memory_working_set_bytes": p.Memory.Bytes}
			}
		}
	}
	return result
}

var _ = Describe("Tenant quota load", Label("tenant-load"), func() {
	DescribeTable("reads quotas and isolates tenants in a concurrent model workload", func(count int) {
		if count != 8 && os.Getenv("KOODAM_TENANT_LOAD") != "1" {
			Skip("Set KOODAM_TENANT_LOAD=1 for the large counts.")
		}
		const appName, version = "library", "library-v1"
		ns := fmt.Sprintf("koodam-e2e-load-%d", count)
		limited := 5
		if count == 8 {
			limited = 2
		}
		started := time.Now()
		var attempts []tenantLoadAttempt
		result := map[string]any{"tenants": count, "limited": limited, "workers": loadWorkers, "check_pods": loadPods,
			"planned_app_requests": 2 * count, "planned_gateway_model_calls": 2*count - limited, "planned_quota_refusals": limited, "usage_interval_ms": loadUsageInterval.Milliseconds(), "deadline_ms": loadWait.Milliseconds(),
			"date_utc": started.UTC(), "platform": runtime.GOOS + "/" + runtime.GOARCH, "cpus": runtime.NumCPU(), "state": "incomplete"}
		head, err := exec.Command("git", "rev-parse", "HEAD").Output()
		Expect(err).NotTo(HaveOccurred())
		result["source_head"] = strings.TrimSpace(string(head))
		DeferCleanup(func() {
			result["duration_ms"] = time.Since(started).Milliseconds()
			// The state gives the workload. A later failure of the cleanup stays a failure of the spec.
			result["cleanup_failed"] = result["state"] == "complete" && CurrentSpecReport().Failed()
			result["attempts"] = attempts
			outcomes := map[string]int{}
			for _, a := range attempts {
				outcomes[a.Stage+"/"+a.Result]++
			}
			result["outcomes"] = outcomes
			data, err := json.MarshalIndent(result, "", "  ")
			Expect(err).NotTo(HaveOccurred())
			if dir := os.Getenv(resultsEnv); dir != "" {
				Expect(os.WriteFile(filepath.Join(dir, fmt.Sprintf("tenant-load-%d-%s.json", count, started.UTC().Format("20060102T150405.000000000Z"))), append(data, '\n'), 0o600)).To(Succeed())
			}
			delete(result, "attempts")
			delete(result, "resource_samples")
			result["attempt_count"] = len(attempts)
			summary, _ := json.Marshal(result)
			_, _ = fmt.Fprintf(GinkgoWriter, "Tenant quota result: %s\n", summary)
		})
		DeferCleanup(func() {
			installChart()
			// The resource limits in this case replace the gateway pod. The suite's
			// previous port-forward still targets that pod, even after the chart is restored.
			if portForward != nil && portForward.Process != nil {
				_ = portForward.Process.Kill()
				_ = portForward.Wait()
			}
			portForward = forward(release+"-litellm", gatewayPort+":4000")
			Eventually(func() int {
				resp, err := httpClient.Get(gatewayURL + "/health/readiness")
				if err != nil {
					return 0
				}
				_ = resp.Body.Close()
				return resp.StatusCode
			}, 2*time.Minute, time.Second).Should(Equal(http.StatusOK), "The suite gateway must answer after the load test.")
		})
		Expect(k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			Eventually(func(g Gomega) {
				// The delete of 1,000 objects can take longer than the timeout of one client request. The next
				// request continues with the objects that stay.
				g.Expect(k8s.DeleteAllOf(ctx, &corev1beta1.AppVersion{}, client.InNamespace(ns))).To(Succeed())
				g.Expect(k8s.DeleteAllOf(ctx, &corev1beta1.TenantQuota{}, client.InNamespace(ns))).To(Succeed())
				for _, l := range []client.ObjectList{&corev1beta1.AppVersionList{}, &corev1beta1.TenantQuotaList{}} {
					g.Expect(k8s.List(ctx, l, client.InNamespace(ns))).To(Succeed())
					g.Expect(meta.LenList(l)).To(BeZero())
				}
			}, loadWait, 5*time.Second).Should(Succeed())
			Expect(k8s.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		})
		// The cleanup functions run in reverse order, so this one sees the result before the objects go.
		DeferCleanup(func() {
			if CurrentSpecReport().Failed() {
				result["state"] = "incomplete"
			}
		})
		values := filepath.Join(GinkgoT().TempDir(), "values-load.yaml")
		Expect(os.WriteFile(values, []byte(egressProxyValues()+"workspace:\n  networkPolicy:\n    namespaces: ["+ns+"]\ntenants:\n  refuseUnknown: true\n"), 0o600)).To(Succeed())
		installChart("-f", values, "-f", claimValues(), "--set", "gateway.bundled.litellm.resources.limits.cpu=1,gateway.bundled.litellm.resources.limits.memory=2Gi,gateway.bundled.postgres.resources.limits.cpu=1,gateway.bundled.postgres.resources.limits.memory=1Gi")
		for i := range count {
			name := loadTenant(i)
			q := &corev1beta1.TenantQuota{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: corev1beta1.TenantQuotaSpec{Tenant: name}}
			if i < limited {
				q.Spec.Requests = new(int64(1))
			}
			Expect(k8s.Create(ctx, q)).To(Succeed())
		}
		list := &corev1beta1.TenantQuotaList{}
		Eventually(func(g Gomega) {
			g.Expect(k8s.List(ctx, list, client.InNamespace(ns))).To(Succeed())
			ready := 0
			for _, q := range list.Items {
				if meta.IsStatusConditionTrue(q.Status.Conditions, corev1beta1.TenantQuotaReady) {
					ready++
				}
			}
			result["ready_quotas"] = ready
			g.Expect(ready).To(Equal(count))
		}, loadWait, 5*time.Second).Should(Succeed())
		Expect(k8s.Create(ctx, &corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: ns}})).To(Succeed())
		av := &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: version, Namespace: ns}, Spec: corev1beta1.AppVersionSpec{
			AppRef: corev1beta1.AppReference{Name: appName}, Replicas: new(int32(loadPods)), BudgetPerDay: new(resource.MustParse("10")),
			Template: corev1beta1.AppVersionTemplate{Model: mockModel, PodTemplate: corev1beta1.PodTemplate{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: corev1beta1.AppContainerName, Image: pythonImage, Command: []string{"python", "-u", "-c", tenantLoadServer},
				Ports:          []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
				ReadinessProbe: &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/", Port: intstr.FromString("http")}}},
			}}}}}},
		}
		Expect(k8s.Create(ctx, av)).To(Succeed())
		Eventually(func(g Gomega) {
			d := &appsv1.Deployment{}
			g.Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: "kd-" + version}, d)).To(Succeed())
			g.Expect(d.Status.ReadyReplicas).To(Equal(int32(loadPods)))
		}, 5*time.Minute, 2*time.Second).Should(Succeed())
		checks, check := expectClaimCheck(systemNS, ns, version)
		pods := &corev1.PodList{}
		Expect(k8s.List(ctx, pods, client.InNamespace(checks), client.MatchingLabels{"koodam.dev/claim-app-version": version, "koodam.dev/claim-namespace": ns})).To(Succeed())
		Expect(pods.Items).To(HaveLen(loadPods))
		sort.Slice(pods.Items, func(i, j int) bool { return pods.Items[i].Name < pods.Items[j].Name })
		roles := map[string]string{}
		for i, p := range pods.Items {
			roles[checks+"/"+p.Name] = fmt.Sprintf("check-%d", i)
			cmd := exec.Command("kubectl", "-n", checks, "port-forward", "pod/"+p.Name, fmt.Sprintf("%d:15080", 18544+i))
			Expect(cmd.Start()).To(Succeed())
			DeferCleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		}
		cm := &corev1.ConfigMap{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: checks, Name: check}, cm)).To(Succeed())
		result["limits_file_bytes"] = len(cm.Data["tenants.json"])
		limits, err := appclaim.ParseTenantLimits([]byte(cm.Data["tenants.json"]))
		Expect(err).NotTo(HaveOccurred())
		Expect(limits.Tenants).To(HaveLen(count))
		tokens := make([]string, count)
		for i := range tokens {
			tokens[i] = claimTokenFor("load-client", loadTenant(i), "")
		}
		for i := range loadPods {
			Eventually(func() string {
				a := loadAttempt(started, "warm-up", count-1, i, tokens[count-1], "/", "ready")
				attempts = append(attempts, a)
				return a.Result
			}, time.Minute, time.Second).Should(Equal("answer"))
		}
		images := map[string]any{}
		for i, p := range pods.Items {
			Expect(p.Status.ContainerStatuses).To(HaveLen(1))
			images[fmt.Sprintf("check-%d", i)] = p.Status.ContainerStatuses[0].ImageID
		}
		var appPods corev1.PodList
		Expect(k8s.List(ctx, &appPods, client.InNamespace(ns))).To(Succeed())
		Expect(appPods.Items).To(HaveLen(loadPods))
		for i, p := range appPods.Items {
			Expect(p.Status.ContainerStatuses).To(HaveLen(1))
			images[fmt.Sprintf("app-%d", i)] = p.Status.ContainerStatuses[0].ImageID
		}
		result["image_ids"] = images
		nodes := &corev1.NodeList{}
		Expect(k8s.List(ctx, nodes)).To(Succeed())
		var cluster []map[string]any
		for _, n := range nodes.Items {
			cluster = append(cluster, map[string]any{"kubelet": n.Status.NodeInfo.KubeletVersion, "architecture": n.Status.NodeInfo.Architecture, "capacity": n.Status.Capacity})
		}
		result["nodes"] = cluster
		Expect(k8s.List(ctx, pods, client.InNamespace(systemNS))).To(Succeed())
		for _, p := range pods.Items {
			for _, role := range []string{"controller-manager", "litellm", "postgres"} {
				if strings.HasPrefix(p.Name, release+"-"+role+"-") {
					roles[systemNS+"/"+p.Name] = role
					for _, c := range p.Status.ContainerStatuses {
						if c.Name == role || role == "controller-manager" && c.Name == "manager" {
							images[role] = c.ImageID
						}
					}
				}
			}
		}
		result["db_before"] = loadDB()
		measurementStart := time.Now()
		result["measurement_start_utc"] = measurementStart.UTC()
		// Sample throughout both model waves and quota propagation, even on a failed run.
		var samples []map[string]any
		sample := func() {
			row := loadResources(nodes.Items, roles)
			row["ms"] = time.Since(measurementStart).Milliseconds()
			samples = append(samples, row)
		}
		sample()
		stop, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ticker.C:
					sample()
				}
			}
		}()
		// Run observations before the cleanup removes the check pods and their quota records.
		defer func() {
			close(stop)
			<-done
			sample()
			result["resource_samples"] = samples
			result["resource_sample_count"] = len(samples)
			peak := map[string]uint64{}
			cpu := map[string]uint64{}
			for _, role := range roles {
				for _, row := range samples {
					if values, ok := row[role].(map[string]uint64); ok {
						peak[role] = max(peak[role], values["memory_working_set_bytes"])
					}
				}
				first, fok := samples[0][role].(map[string]uint64)
				last, lok := samples[len(samples)-1][role].(map[string]uint64)
				if fok && lok && last["cpu_core_ns"] >= first["cpu_core_ns"] {
					cpu[role] = last["cpu_core_ns"] - first["cpu_core_ns"]
				}
			}
			result["peak_sampled_memory_bytes"] = peak
			result["cpu_delta_core_ns"] = cpu
			result["db_after"] = loadDB()
			out, err := exec.Command("kubectl", "-n", systemNS, "logs", "deployment/"+release+"-litellm", "-c", "litellm", "--timestamps", "--since-time="+measurementStart.UTC().Format(time.RFC3339), "--tail="+strconv.Itoa(loadLogLimit)).Output()
			if err != nil {
				result["gateway"] = "unavailable"
				if !CurrentSpecReport().Failed() {
					Fail("Gateway log is unavailable.")
				}
				return
			}
			coverage := loadReadCoverage(string(out), ns, measurementStart)
			result["gateway"] = coverage
			if !CurrentSpecReport().Failed() {
				Expect(coverage["distinct_usage_reads"]).To(Equal(count), "The record must show a usage read of each tenant.")
				counts := coverage["http_counts"].(map[string]int)
				// The controller reads the spend of all tenants in one list. The status check has each tenant.
				Expect(counts["/customer/list 200"]).To(BeNumerically(">", 0))
				Expect(counts["model 200"]).To(Equal(2*count-limited), "The gateway must receive the model calls of the accepted requests only.")
				Expect(coverage["log_lines"]).To(BeNumerically("<", loadLogLimit), "The log reached its retention limit.")
				Expect(roles).To(HaveLen(loadPods + 3))
				Expect(result["db_before"]).To(HaveLen(3))
				Expect(result["db_after"]).To(HaveLen(3))
				for _, row := range []map[string]any{samples[0], samples[len(samples)-1]} {
					for _, role := range roles {
						Expect(row).To(HaveKey(role))
					}
				}
			}
		}()
		probes := make(chan []tenantLoadAttempt, limited*loadPods)
		wave := loadWave(started, "seed", tokens, func(a tenantLoadAttempt) {
			if a.Tenant < limited {
				for pod := range loadPods {
					go func() {
						if a.Result != "answer" {
							probes <- nil
							return
						}
						probes <- loadRefusal(started, a, pod, tokens[a.Tenant])
					}()
				}
			}
		})
		attempts = append(attempts, wave...)
		refusalMS := make(map[string]int64)
		result["refusal_delay_ms"] = refusalMS
		for range limited * loadPods {
			rows := <-probes
			attempts = append(attempts, rows...)
			if len(rows) > 0 {
				last := rows[len(rows)-1]
				if last.Result == "quota-refusal" {
					refusalMS[fmt.Sprintf("%d/%d", last.Tenant, last.Pod)] = last.EndMS - wave[last.Tenant].EndMS
				}
			}
		}
		for _, a := range wave {
			Expect(a.Result).To(Equal("answer"), "seed tenant %d", a.Tenant)
		}
		Expect(refusalMS).To(HaveLen(limited * loadPods))
		Eventually(func(g Gomega) {
			g.Expect(k8s.List(ctx, list, client.InNamespace(ns))).To(Succeed())
			counted := 0
			for _, q := range list.Items {
				if q.Status.Requests == 1 {
					counted++
				}
			}
			result["counted_after_seed"] = counted
			g.Expect(counted).To(Equal(count))
		}, loadWait, 5*time.Second).Should(Succeed())
		wave = loadWave(started, "isolation", tokens, nil)
		attempts = append(attempts, wave...)
		for _, a := range wave {
			want := "answer"
			if a.Tenant < limited {
				want = "quota-refusal"
			}
			Expect(a.Result).To(Equal(want), "isolation tenant %d", a.Tenant)
		}
		result["state"] = "complete"
	}, Entry("8 tenants in CI", 8), Entry("100 tenants", 100), Entry("1000 tenants", 1000), Entry("2000 tenants", 2000))
})
