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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/appclaim"
	"github.com/mohanraj00/koodam/internal/egress"
	"github.com/mohanraj00/koodam/internal/gateway"
	"github.com/mohanraj00/koodam/test/utils"
)

// otherTenant is the label of a tenant that sends no request to the app.
const otherTenant = "other-tenant"

// condGatewayKeyReady is the condition of an AppVersion with an active gateway key.
const condGatewayKeyReady = "GatewayKey"

// resultsEnv names a folder. If it is set, the key rotation spec writes its result there.
const resultsEnv = "KOODAM_E2E_RESULTS"

// appServer is the app of the test. It answers each GET with the name of its AppVersion, also in the
// header Koodam-Test-Version. For the
// path /model, it makes a model call and answers with the status of that call. The body and a
// header of the model call have the label of a different tenant, in each field from which the
// gateway can read a customer. With the query "token", the call has the tenant token of the
// request. With the header Koodam-Test-Input, that text is the input of the model call, and the app
// answers with the text of the model. For the path /claims, it answers with each request header that has
// "claim" in its name.
// The path /lookup is the synthetic operation of examples/app-monitor, and /lookup-wrong has a wrong result.
// With the header X-Test-Caller-Key, the model call has this value in Koodam-Provider-Key, and the
// answer also has the text of the model call. X-Test-Model selects a different model.
// The app also listens on 15080, the port of the claim check in its own pod, and it writes
// the path of each request with the text "marker" to its log, with the port.
const appServer = `
import http.server, json, os, threading, urllib.error, urllib.request
OTHER = "` + otherTenant + `"
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = os.environ["KOODAM_APP_VERSION"].encode()
        if self.path.startswith("/model"):
            body = self.model().encode()
        if self.path.startswith("/claims"):
            body = json.dumps({k: v for k, v in self.headers.items() if "claim" in k.lower()}).encode()
        if self.path.startswith("/lookup"):
            wrong = self.path == "/lookup-wrong"
            body = json.dumps({"id": "synthetic-1", "title": "" if wrong else "Synthetic book"}).encode()
        status = {"/missing": 404, "/failed": 500, "/unavailable": 503}.get(self.path, 200)
        self.send_response(status)
        self.send_header("Koodam-Test-Version", os.environ["KOODAM_APP_VERSION"])
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def model(self):
        model = self.headers.get("X-Test-Model") or os.environ["KOODAM_GATEWAY_MODEL"]
        text = self.headers.get("Koodam-Test-Input")
        # The tool reply gives the gateway guard a block to examine.
        content = [{"role": "user", "content": text},
            {"type": "function_call", "call_id": "c1", "name": "read", "arguments": "{}"},
            {"type": "function_call_output", "call_id": "c1", "output": text}] if text else "hi"
        data = json.dumps({"model": model, "input": content, "user": OTHER,
            "metadata": {"user_id": OTHER}, "litellm_metadata": {"user": OTHER},
            "safety_identifier": OTHER}).encode()
        with open(os.environ["KOODAM_GATEWAY_KEY_FILE"]) as f:
            key = f.read().strip()
        headers = {"Content-Type": "application/json", "Authorization": "Bearer " + key,
            "x-litellm-customer-id": OTHER, "x-litellm-end-user-id": OTHER}
        if "token" in self.path:
            headers["Koodam-Tenant-Token"] = self.headers.get("Koodam-Tenant-Token", "")
        forged = self.headers.get("X-Test-Forged-Caller")
        if forged:
            headers["Koodam-Caller"] = forged
        caller = self.headers.get("X-Test-Caller-Key")
        if caller:
            headers["Koodam-Provider-Key"] = caller
        req = urllib.request.Request(os.environ["KOODAM_GATEWAY_URL"] + "/v1/responses", data=data, headers=headers)
        # The gateway address is the egress proxy. The call uses no proxy variable.
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        try:
            with opener.open(req, timeout=30) as r:
                if text:
                    return json.load(r)["output"][0]["content"][0]["text"]
                return str(r.status) + (" " + r.read().decode() if caller else "")
        except urllib.error.HTTPError as e:
            return (str(e.code) + " " + (e.headers.get("Koodam-Reason") or "") +
                (" " + e.read().decode() if caller else "")).strip()
        except Exception as e:
            return "error " + type(e).__name__
    def log_message(self, *args):
        pass
    def parse_request(self):
        ok = super().parse_request()
        if ok and "marker" in self.path:
            print("port", self.server.server_address[1], self.path, flush=True)
        return ok
threading.Thread(target=http.server.ThreadingHTTPServer(("", 15080), H).serve_forever, daemon=True).start()
http.server.ThreadingHTTPServer(("", 8080), H).serve_forever()
`

// The thin App spec is the M2 exit test: an App serves 2 versions with a split, from the Helm
// install of the suite. That install has apps.enabled and no site input for the App. The spec
// adds the egress proxy and the claim check, and it gives back the chart of the suite at its end. Envoy
// Gateway is the Gateway API implementation of the test. Koodam does not depend on it.
var _ = Describe("Thin App", Ordered, Label("app"), func() {
	const (
		appNS = "koodam-e2e-app"
		// The pin of Envoy Gateway (Apache-2.0). Its chart has the Gateway API CRDs.
		egChart, egVersion, egNS = "oci://docker.io/envoyproxy/gateway-helm", "1.10.0", "envoy-gateway-system"
		gwName, appName, v1, v2  = "public", "shop", "shop-v1", "shop-v2"
		// static is a version with no model. It has no gateway key.
		static       = "shop-static"
		localURL     = "http://127.0.0.1:18080/"
		drainSeconds = 45
	)
	var fwd *exec.Cmd
	// token is the signed claim of each request of call. With no token, call sends no claim.
	var token string
	// chartArgs are the Helm arguments of the spec.
	var chartArgs []string

	gatewayObject := func(kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		u.SetAPIVersion("gateway.networking.k8s.io/v1")
		u.SetKind(kind)
		u.SetNamespace(namespace)
		u.SetName(name)
		return u
	}
	version := func(name string) *corev1beta1.AppVersion {
		return &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: appNS},
			Spec: corev1beta1.AppVersionSpec{
				AppRef: corev1beta1.AppReference{Name: appName}, BudgetPerDay: new(resource.MustParse("1")),
				Template: corev1beta1.AppVersionTemplate{Model: "fake-responses",
					PodTemplate: corev1beta1.PodTemplate{Spec: corev1.PodSpec{Containers: []corev1.Container{{
						Name: corev1beta1.AppContainerName, Image: pythonImage,
						Command: []string{"python", "-u", "-c", appServer},
						Ports:   []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
						ReadinessProbe: &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{
							HTTPGet: &corev1.HTTPGetAction{Path: "/", Port: intstr.FromString("http")}}},
					}}}}},
			}}
	}
	weight := func(name string, w int32) corev1beta1.AppEndpointVersion {
		return corev1beta1.AppEndpointVersion{Name: name, Weight: &w}
	}
	endpoint := func() corev1beta1.AppEndpointStatus {
		app := &corev1beta1.App{}
		if err := k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: appName}, app); err != nil ||
			len(app.Status.Endpoints) != 1 {
			return corev1beta1.AppEndpointStatus{}
		}
		return app.Status.Endpoints[0]
	}
	// call sends n requests through the Gateway and counts the answers of each version. With pin,
	// each request has the version header.
	call := func(n int, pin string) map[string]int {
		got := map[string]int{}
		for range n {
			req, err := http.NewRequest(http.MethodGet, localURL, nil)
			Expect(err).NotTo(HaveOccurred())
			if pin != "" {
				req.Header.Set(corev1beta1.AppVersionHeader, pin)
			}
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			resp, err := httpClient.Do(req)
			if err != nil {
				got["error"]++
				continue
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				got[fmt.Sprint(resp.StatusCode)]++
				continue
			}
			got[string(body)]++
		}
		return got
	}

	BeforeAll(func() {
		token = claimToken("e2e-client")
		// The claim check needs the egress proxy: then each version has a NetworkPolicy that
		// permits ingress from the namespace of the Envoy proxy to the check container only. The
		// cleanups run in the reverse order, so the chart of the suite comes back last.
		DeferCleanup(func() {
			By("installing the chart of the suite again")
			installChart()
			forwardGateway()
		})
		// The chart makes a Role of the proxy in the namespace of the App, so the namespace is first.
		Expect(client.IgnoreAlreadyExists(k8s.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: appNS}}))).To(Succeed())
		proxy := filepath.Join(GinkgoT().TempDir(), "values-app-proxy.yaml")
		Expect(os.WriteFile(proxy, []byte(egressProxyValues()+fmt.Sprintf(
			"workspace:\n  networkPolicy:\n    namespaces: [%s]\napps:\n  ingressNamespaces: [%s]\n"+
				"  claimCheck:\n    claimHeaders: [{claim: roles, header: Koodam-Claim-Roles}]\n", appNS, egNS)+
			anonymousValues(appNS)+callerKeyValues()),
			0o600)).To(Succeed())
		By("upgrading the chart with the egress proxy and the claim check")
		chartArgs = []string{"-f", proxy, "-f", claimValues()}
		installChart(chartArgs...)
		forwardGateway()
		DeferCleanup(func() {
			if fwd != nil && fwd.Process != nil {
				_ = fwd.Process.Kill()
			}
			_ = k8s.DeleteAllOf(ctx, &corev1beta1.AppVersion{}, client.InNamespace(appNS))
			Eventually(func() int {
				l := &corev1beta1.AppVersionList{}
				_ = k8s.List(ctx, l, client.InNamespace(appNS))
				return len(l.Items)
			}, 2*time.Minute, time.Second).Should(BeZero(), "The finalizer kept an AppVersion.")
			_ = k8s.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: appNS}})
			_ = k8s.Delete(ctx, gatewayObject("GatewayClass", "", "koodam-e2e", nil))
			_, _ = utils.Run(exec.Command("helm", "uninstall", "eg", "-n", egNS, "--wait"))
		})

		By("installing Envoy Gateway " + egVersion)
		out, err := utils.Run(exec.Command("helm", "upgrade", "--install", "eg", egChart, "--version", egVersion,
			"-n", egNS, "--create-namespace", "--wait", "--timeout", "10m"))
		Expect(err).NotTo(HaveOccurred(), "Failed to install Envoy Gateway: "+out)

		By("making the Gateway, the App and 3 versions")
		twoModels, noModel := version(v2), version(static)
		twoModels.Spec.Template.Model, twoModels.Spec.Template.Models = "", []string{"fake-responses", "fake-responses-b"}
		noModel.Spec.Template.Model, noModel.Spec.BudgetPerDay = "", nil
		Expect(client.IgnoreAlreadyExists(k8s.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: appNS}}))).To(Succeed())
		for _, o := range []client.Object{
			gatewayObject("GatewayClass", "", "koodam-e2e", map[string]any{
				"controllerName": "gateway.envoyproxy.io/gatewayclass-controller"}),
			gatewayObject("Gateway", appNS, gwName, map[string]any{"gatewayClassName": "koodam-e2e",
				"listeners": []any{map[string]any{"name": "http", "protocol": "HTTP", "port": int64(80)}}}),
			&corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: appNS},
				Spec: corev1beta1.AppSpec{DrainSeconds: new(int32(drainSeconds)),
					Endpoints: []corev1beta1.AppEndpoint{{Name: "web", Port: "http",
						Gateway:  corev1beta1.AppGatewayReference{Name: gwName},
						Versions: []corev1beta1.AppEndpointVersion{weight(v1, 80), weight(v2, 20), weight(static, 0)}}}}},
			version(v1), twoModels, noModel,
		} {
			Expect(k8s.Create(ctx, o)).To(Succeed())
		}
	})

	AfterEach(func() {
		if !CurrentSpecReport().Failed() {
			return
		}
		for _, args := range [][]string{
			{"get", "apps,appversions,httproutes,gateways,deployments,pods,networkpolicies", "-n", appNS, "-o", "wide"},
			{"get", "apps,httproutes", "-n", appNS, "-o", "yaml"},
			{"get", "deployments,pods,services,networkpolicies,referencegrants", "-n", systemNS + "-checks", "-o", "wide"},
			{"logs", "-n", systemNS, "-l", "control-plane=controller-manager", "--tail", "100"},
		} {
			out, _ := utils.Run(exec.Command("kubectl", args...))
			_, _ = fmt.Fprintln(GinkgoWriter, out)
		}
	})

	It("serves 2 versions with the weights of the endpoint", func() {
		By("waiting for the route and the pods of the 2 versions")
		Eventually(func() string { return endpoint().RouteState }, 5*time.Minute, 2*time.Second).
			Should(Equal(corev1beta1.AppRouteAccepted))
		// The route can be Accepted before a version has its key. Then the weight in effect is 0.
		Eventually(func() []corev1beta1.AppEndpointVersion { return endpoint().Weights }, 5*time.Minute, 2*time.Second).
			Should(Equal([]corev1beta1.AppEndpointVersion{weight(v1, 80), weight(v2, 20), weight(static, 0)}))
		for _, v := range []string{v1, v2, static} {
			_, err := utils.Run(exec.Command("kubectl", "-n", appNS, "rollout", "status", "deployment/kd-"+v,
				"--timeout", "5m"))
			Expect(err).NotTo(HaveOccurred(), "The pods of "+v+" did not start.")
			expectClaimCheck(systemNS, appNS, v)
		}

		By("refusing a template change on a version with a key")
		live := &corev1beta1.AppVersion{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: v2}, live)).To(Succeed())
		live.Spec.Template.PodTemplate.Spec.Containers[0].Image = "registry.example.com/other:v1"
		Expect(apierrors.IsInvalid(k8s.Update(ctx, live))).To(BeTrue(), "The admission policy refuses the change.")

		By("reading the 2 models of one key, and no key for the version with no model")
		Expect(keyInfo(live.Status.KeyHash).Models).To(ConsistOf("fake-responses", "fake-responses-b"))
		keyless := &corev1beta1.AppVersion{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: static}, keyless)).To(Succeed())
		Expect(keyless.Status.KeyAlias).To(BeEmpty())
		Expect(keyless.Status.KeyHash).To(BeEmpty())
		Expect(apierrors.IsNotFound(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: "kd-" + static},
			&corev1.Secret{}))).To(BeTrue(), "A version with no model has no key Secret.")

		By("forwarding a local port to the Envoy proxy of the Gateway")
		var svc string
		Eventually(func() int {
			l := &corev1.ServiceList{}
			_ = k8s.List(ctx, l, client.InNamespace(egNS), client.MatchingLabels{
				"gateway.envoyproxy.io/owning-gateway-name": gwName, "gateway.envoyproxy.io/owning-gateway-namespace": appNS})
			if len(l.Items) == 1 {
				svc = l.Items[0].Name
			}
			return len(l.Items)
		}, 3*time.Minute, 2*time.Second).Should(Equal(1))
		// A port-forward to a proxy pod that is not ready stops, so wait for the proxy first.
		_, err := utils.Run(exec.Command("kubectl", "-n", egNS, "wait", "--for=condition=Available", "deployment",
			"-l", "gateway.envoyproxy.io/owning-gateway-name="+gwName, "--timeout", "5m"))
		Expect(err).NotTo(HaveOccurred(), "The Envoy proxy of the Gateway did not start.")
		fwd = exec.Command("kubectl", "-n", egNS, "port-forward", "svc/"+svc, "18080:80")
		fwd.Stdout, fwd.Stderr = GinkgoWriter, GinkgoWriter
		Expect(fwd.Start()).To(Succeed())
		Eventually(func() map[string]int {
			got := call(5, "")
			delete(got, v1)
			delete(got, v2)
			return got
		}, 3*time.Minute, 2*time.Second).Should(BeEmpty(), "Each answer comes from a version.")

		By("sending 200 requests with no header")
		got := call(200, "")
		Expect(got[v1]+got[v2]).To(Equal(200), "Each answer comes from a version: %v", got)
		// The weights are 80 and 20. The limits are wide, so that the test is stable.
		Expect(got[v2]).To(BeNumerically(">=", 10), "v2 gets a part of the traffic: %v", got)
		Expect(got[v1]).To(BeNumerically(">", got[v2]), "v1 gets the larger part: %v", got)

		By("refusing a request with no signed claim or with a claim of a different key")
		valid := token
		for _, bad := range []string{"", valid[:len(valid)-4] + "AAAA"} {
			token = bad
			Expect(call(5, "")).To(Equal(map[string]int{"401": 5}))
		}
		token = valid
		// The version has its NetworkPolicy, so the status says that the check protects it.
		Eventually(func() string {
			av := &corev1beta1.AppVersion{}
			if err := k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: v1}, av); err != nil {
				return err.Error()
			}
			if check := meta.FindStatusCondition(av.Status.Conditions, "ClaimCheck"); check != nil {
				return check.Reason
			}
			return ""
		}, time.Minute, 2*time.Second).Should(Equal("Enforced"))
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: "kd-" + v1},
			&networkingv1.NetworkPolicy{})).To(Succeed())

		By("keeping a session on one version with the header")
		Expect(call(30, v2)).To(Equal(map[string]int{v2: 30}))
		Expect(call(30, v1)).To(Equal(map[string]int{v1: 30}))
		// The version with no model has the weight 0, so a caller cannot select it with the header.
		Expect(call(10, static)).NotTo(HaveKey(static))

		By("giving a weight to the version with no model")
		app := &corev1beta1.App{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: appName}, app)).To(Succeed())
		app.Spec.Endpoints[0].Versions = []corev1beta1.AppEndpointVersion{weight(v1, 80), weight(v2, 20), weight(static, 1)}
		Expect(k8s.Update(ctx, app)).To(Succeed())
		Eventually(func() map[string]int { return call(10, static) }, time.Minute, time.Second).
			Should(Equal(map[string]int{static: 10}), "The version with no model serves with no gateway key.")
	})

	It("counts the HTTP answers and the claim decisions of a version", func() {
		checks, _ := expectClaimCheck(systemNS, appNS, v1)
		pods := &corev1.PodList{}
		Expect(k8s.List(ctx, pods, client.InNamespace(checks), client.MatchingLabels{"koodam.dev/claim-app-version": v1})).To(Succeed())
		Expect(pods.Items).To(HaveLen(1), "This fixture has one check replica for the version.")
		forward := exec.Command("kubectl", "-n", checks, "port-forward", "pod/"+pods.Items[0].Name, "15079:15079")
		forward.Stdout, forward.Stderr = GinkgoWriter, GinkgoWriter
		Expect(forward.Start()).To(Succeed())
		DeferCleanup(func() { _ = forward.Process.Kill(); _ = forward.Wait() })
		read := func(g Gomega) map[string]float64 {
			resp, err := httpClient.Get("http://127.0.0.1:15079/metrics")
			g.Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			g.Expect(resp.StatusCode).To(Equal(200))
			body, err := io.ReadAll(resp.Body)
			g.Expect(err).NotTo(HaveOccurred())
			values := map[string]float64{}
			for line := range strings.Lines(string(body)) {
				key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
				if ok && strings.HasPrefix(key, "koodam_app_") && !strings.Contains(key, "_bucket{") {
					values[key], err = strconv.ParseFloat(value, 64)
					g.Expect(err).NotTo(HaveOccurred())
				}
			}
			return values
		}
		var before map[string]float64
		Eventually(func(g Gomega) { before = read(g) }, time.Minute, time.Second).Should(Succeed())
		for _, sample := range []struct {
			path   string
			status int
			valid  bool
		}{
			{"", 200, true}, {"missing", 404, true}, {"failed", 500, true}, {"", 401, false},
		} {
			req, err := http.NewRequest(http.MethodGet, localURL+sample.path, nil)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set(corev1beta1.AppVersionHeader, v1)
			if sample.valid {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			resp, err := httpClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			_, err = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(sample.status))
		}
		Eventually(func(g Gomega) {
			after := read(g)
			for class, count := range map[string]float64{"2xx": 1, "4xx": 2, "5xx": 1} {
				labels := fmt.Sprintf(`{app="%s",namespace="%s",status_class="%s",version="%s"}`, appName, appNS, class, v1)
				for _, metric := range []string{"koodam_app_requests_total", "koodam_app_request_duration_seconds_count"} {
					key := metric + labels
					g.Expect(after).To(HaveKey(key))
					g.Expect(after[key]-before[key]).To(Equal(count), key)
				}
			}
			for reason, count := range map[string]float64{"ok": 3, "syntax": 1} {
				key := fmt.Sprintf(`koodam_app_claim_decisions_total{app="%s",namespace="%s",reason="%s",version="%s"}`, appName, appNS, reason, v1)
				g.Expect(after).To(HaveKey(key))
				g.Expect(after[key]-before[key]).To(Equal(count), key)
			}
		}, 10*time.Second, time.Second).Should(Succeed())
	})

	// The release workflow sets utils.SamplesEnv. The sample is the spans of the requests above,
	// as the check pods of the App wrote them. The drain of the next spec stops the
	// pods of v1, so this spec reads the spans first.
	It("writes the release sample of the App ingress spans", func() {
		dir := os.Getenv(utils.SamplesEnv)
		if dir == "" {
			Skip(utils.SamplesEnv + " is not set")
		}
		By("reading the spans of the check containers")
		out, err := exec.Command("kubectl", "-n", systemNS+"-checks", "logs", "-l", "koodam.dev/claim-app="+appName,
			"--tail=-1", "--max-log-requests=10").Output()
		Expect(err).NotTo(HaveOccurred())
		// kubectl logs also gives the stderr of the container. Only a JSON line is a span.
		var lines []byte
		outcomes := map[string]bool{}
		for line := range strings.Lines(string(out)) {
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var sp appclaim.Span
			Expect(json.Unmarshal([]byte(line), &sp)).To(Succeed(), line)
			Expect(sp.V).To(Equal(appclaim.SpanVersion), "A span has no contract version: %s", line)
			Expect(sp.Kind).To(Equal(appclaim.KindIngress))
			outcomes[sp.Outcome] = true
			lines = append(lines, line...)
		}
		// The spec before sent requests with a valid claim, with no claim and with a bad signature.
		Expect(outcomes).To(HaveKey("ok"), "The spans have no request with a valid claim.")
		Expect(outcomes).To(HaveKey(string(appclaim.RefusedSyntax)), "The spans have no request with no claim.")
		Expect(outcomes).To(HaveKey(string(appclaim.RefusedSignature)), "The spans have no bad signature.")

		By("checking the sample for credentials and writing it")
		Expect(utils.WriteSamples(dir, map[string][]byte{utils.AppSpanSample: lines}, token, masterKey)).To(Succeed())
	})

	// The cases that only the processes of the monitor control are in tests/test_app_monitor.py.
	It("gives an alert for each planted failure from the example monitor", func() {
		checks, _ := expectClaimCheck(systemNS, appNS, v1)
		file := filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(file, []byte(token), 0o600)).To(Succeed())
		trial := exec.Command("python3", "-B", "test/e2e/testdata/app_monitor_trial.py",
			"--url", localURL, "--token-file", file, "--namespace", checks, "--app-namespace", appNS,
			"--app", appName, "--period", "5",
			"--cases", "healthy,http_500_after_claim,wrong_result,dependency_unavailable,stale_metrics")
		out, err := utils.Run(trial)
		Expect(err).NotTo(HaveOccurred(), out)
	})

	// A container of the App can listen on the port of the claim check. While the check is down, no
	// request, and thus no bearer token, gets to that listener or to the app container (#492).
	It("gives the App the selected claims of the token", func() {
		claims := func(token string) string {
			req, err := http.NewRequest(http.MethodGet, localURL+"claims", nil)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Koodam-Claim-Roles", "forged")
			req.Header.Set("Koodam-Claim-Other", "forged")
			resp, err := httpClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			return fmt.Sprintf("%d %s", resp.StatusCode, body)
		}
		By("sending a token with 2 roles, and forged headers")
		Expect(claims(claimTokenWith("e2e-client", "team-e2e", `"roles":["desk","reader"],`))).
			To(Equal(`200 {"Koodam-Claim-Roles": "desk,reader"}`))
		By("sending a token with no role, and the same forged headers")
		Expect(claims(token)).To(Equal("200 {}"))
		By("sending a token with a line break in a role")
		Expect(claims(claimTokenWith("e2e-client", "team-e2e", `"roles":"desk\nreader",`))).To(HavePrefix("401 "))
	})

	It("serves an App at an HTTPS address, and takes a new certificate with no restart", func() {
		v := version(httpsVersion)
		v.Spec.AppRef.Name, v.Spec.Template.Model, v.Spec.BudgetPerDay = httpsApp, "", nil
		expectHTTPSEndpoint(v, "koodam-e2e", egNS)
	})

	It("signs in a browser in front of the claim check, and signs it out", Label("signin"), func() {
		v := version(signinVersion)
		v.Spec.AppRef.Name, v.Spec.Template.Model, v.Spec.BudgetPerDay = signinApp, "", nil
		v.Spec.Template.PodTemplate.Spec.Containers[0].Command = []string{"python", "-u", "-c", signinAppServer}
		expectBrowserSignIn(v, "koodam-e2e", egNS)
	})

	It("permits requests with no claim only for an App of the operator list, in the limits of the App", func() {
		v := version(anonymousVersion)
		v.Spec.AppRef.Name, v.Spec.Template.Model, v.Spec.BudgetPerDay = anonymousApp, "", nil
		v.Spec.Template.PodTemplate.Spec.Containers[0].Command = []string{"python", "-u", "-c", anonymousServer}
		expectAnonymousApp(v, gwName, localURL)
	})

	It("sends no request to the App while the claim check is down", func() {
		checks, check := expectClaimCheck(systemNS, appNS, v1)
		// get sends one request with the signed claim to v1, and it gives back the status.
		get := func(path string) int {
			req, err := http.NewRequest(http.MethodGet, localURL+path, nil)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set(corev1beta1.AppVersionHeader, v1)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := httpClient.Do(req)
			if err != nil {
				return 0
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}
		appLog := func() string {
			out, err := exec.Command("kubectl", "-n", appNS, "logs", "deployment/kd-"+v1, "--tail=-1").Output()
			Expect(err).NotTo(HaveOccurred())
			return string(out)
		}
		scale := func(ns, name, replicas string) {
			_, err := utils.Run(exec.Command("kubectl", "-n", ns, "scale", "deployment/"+name, "--replicas="+replicas))
			Expect(err).NotTo(HaveOccurred())
		}
		pods := &corev1.PodList{}
		Expect(k8s.List(ctx, pods, client.InNamespace(appNS),
			client.MatchingLabels{"koodam.dev/app-version": v1})).To(Succeed())
		Expect(pods.Items).To(HaveLen(1))

		By("showing that the two listeners of the App write the markers that they get")
		Expect(get("marker-up")).To(Equal(http.StatusOK))
		_, err := utils.Run(exec.Command("kubectl", "-n", appNS, "exec", pods.Items[0].Name, "--", "python", "-c",
			`import urllib.request; urllib.request.urlopen("http://127.0.0.1:15080/marker-local").read()`))
		Expect(err).NotTo(HaveOccurred())
		Eventually(appLog, 30*time.Second, time.Second).Should(And(ContainSubstring("port 8080 /marker-up"),
			ContainSubstring("port 15080 /marker-local")))

		By("calling the Service and the pod of the version from a client that is not the check")
		// The first address is the control: the client gets the 401 of the check through the Gateway.
		script := `import sys, urllib.error, urllib.request
for a in sys.argv[1:]:
    try:
        print(a, urllib.request.urlopen("http://" + a + "/marker-direct", timeout=5).status)
    except urllib.error.HTTPError as e:
        print(a, e.code)
    except Exception as e:
        print(a, "blocked")
`
		gateways := &corev1.ServiceList{}
		Expect(k8s.List(ctx, gateways, client.InNamespace(egNS), client.MatchingLabels{
			"gateway.envoyproxy.io/owning-gateway-name": gwName})).To(Succeed())
		Expect(gateways.Items).To(HaveLen(1))
		control := gateways.Items[0].Name + "." + egNS + ".svc"
		closed := []string{"kd-" + v1 + "." + appNS + ".svc:8080", pods.Items[0].Status.PodIP + ":8080",
			pods.Items[0].Status.PodIP + ":15080"}
		run := append([]string{"-n", "default", "run", "direct-client", "--image", pythonImage, "--restart=Never",
			"--rm", "-i", "--quiet", "--command", "--", "python", "-c", script, control}, closed...)
		out, err := exec.Command("kubectl", run...).Output()
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).To(ContainSubstring(control + " 401"))
		for _, address := range closed {
			Expect(string(out)).To(ContainSubstring(address + " blocked"))
		}

		By("deleting the check Deployment while the controller runs")
		deleted := &appsv1.Deployment{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: checks, Name: check}, deleted)).To(Succeed())
		Expect(k8s.Delete(ctx, deleted)).To(Succeed())
		Eventually(func(g Gomega) {
			again := &appsv1.Deployment{}
			g.Expect(k8s.Get(ctx, client.ObjectKey{Namespace: checks, Name: check}, again)).To(Succeed())
			g.Expect(again.UID).NotTo(Equal(deleted.UID))
			g.Expect(get("")).To(Equal(http.StatusOK))
		}, 2*time.Minute, time.Second).Should(Succeed(), "The controller did not make the check again.")

		By("stopping the check pods of the version and the controller that makes them again")
		controllers := &appsv1.DeploymentList{}
		Expect(k8s.List(ctx, controllers, client.InNamespace(systemNS),
			client.MatchingLabels{"control-plane": "controller-manager"})).To(Succeed())
		Expect(controllers.Items).To(HaveLen(1))
		manager := controllers.Items[0]
		DeferCleanup(func() {
			scale(systemNS, manager.Name, strconv.Itoa(int(*manager.Spec.Replicas)))
			_, err := utils.Run(exec.Command("kubectl", "-n", systemNS, "rollout", "status", "deployment/"+manager.Name,
				"--timeout", "3m"))
			Expect(err).NotTo(HaveOccurred())
			Eventually(func() int { return get("") }, 3*time.Minute, time.Second).Should(Equal(http.StatusOK),
				"The controller did not start the check again.")
		})
		scale(systemNS, manager.Name, "0")
		_, err = utils.Run(exec.Command("kubectl", "-n", systemNS, "wait", "--for=delete", "pod", "-l",
			"control-plane=controller-manager", "--timeout", "2m"))
		Expect(err).NotTo(HaveOccurred())
		scale(checks, check, "0")
		Eventually(func() int {
			l := &corev1.PodList{}
			Expect(k8s.List(ctx, l, client.InNamespace(checks), client.MatchingLabels{
				"koodam.dev/claim-app-version": v1})).To(Succeed())
			return len(l.Items)
		}, 2*time.Minute, time.Second).Should(BeZero())

		By("sending 30 requests with a valid claim while the check is down")
		for i := range 30 {
			Expect(get(fmt.Sprintf("marker-down-%d", i))).NotTo(Equal(http.StatusOK))
			time.Sleep(200 * time.Millisecond)
		}
		Expect(appLog()).NotTo(Or(ContainSubstring("marker-down"), ContainSubstring("marker-direct")),
			"A request got to a container of the App with no check.")
	})

	// The gateway must count a model call for the tenant of the request, not for a label that
	// the code in a pod sends (#415). The test is the proof for the pinned gateway image.
	It("counts a model call only on the tenant of the token", func() {
		// claimToken signs each claim for this tenant.
		const tenant, forger = "team-e2e", "tenant-forge"
		customer := gateway.TenantCustomerID(appNS, tenant)
		// get sends one request with the signed claim to the path of the version v1.
		get := func(path string) string {
			req, err := http.NewRequest(http.MethodGet, strings.TrimSuffix(localURL, "/")+path, nil)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set(corev1beta1.AppVersionHeader, v1)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := httpClient.Do(req)
			if err != nil {
				return err.Error()
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			return fmt.Sprintf("%d %s", resp.StatusCode, body)
		}
		// count gives the successful model calls that the gateway has for a customer.
		count := func(customer string) int {
			const layout = "2006-01-02 15:04:05"
			q := url.Values{"end_user": {customer}, "status_filter": {"success"}, "page": {"1"}, "page_size": {"1"},
				"start_date": {time.Now().Add(-time.Hour).UTC().Format(layout)},
				"end_date":   {time.Now().Add(time.Hour).UTC().Format(layout)}}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, gatewayURL+"/spend/logs/v2?"+q.Encode(), nil)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+masterKey)
			resp, err := httpClient.Do(req)
			if err != nil {
				return -1
			}
			defer func() { _ = resp.Body.Close() }()
			var logs struct {
				Total *int `json:"total"`
			}
			if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&logs) != nil || logs.Total == nil {
				return -1
			}
			return *logs.Total
		}

		By("making a model call from the app with the tenant token of the request")
		calls := 0
		Eventually(func() string {
			out := get("/model?token")
			if out == "200 200" {
				calls++
			}
			return out
		}, 2*time.Minute, 2*time.Second).Should(Equal("200 200"), "The model call with the tenant token did not work.")

		By("refusing a model call of the app with no tenant token")
		Expect(get("/model")).To(Equal("200 403 " + egress.ReasonTenantTokenMissing))

		By("reading the count of the gateway for the tenant of the token and for the tenant of the body")
		Eventually(func() int { return count(customer) }, 3*time.Minute, 2*time.Second).Should(Equal(calls),
			"The gateway did not count the model call on the tenant of the token.")
		Expect(count(otherTenant)).To(BeZero(), "The gateway counted a call on the tenant of the body.")

		By("making a model call from an Agent pod with the label of the tenant")
		a := sampleAgent(forger, "sleep 900")
		a.Namespace = appNS
		Expect(k8s.Create(ctx, a)).To(Succeed())
		DeferCleanup(func() { _ = k8s.Delete(ctx, a) })
		pod := ""
		Eventually(func(g Gomega) {
			pods := &corev1.PodList{}
			g.Expect(k8s.List(ctx, pods, client.InNamespace(appNS), client.MatchingLabels{agentLabel: forger})).To(Succeed())
			g.Expect(pods.Items).To(HaveLen(1))
			g.Expect(pods.Items[0].Status.Phase).To(Equal(corev1.PodRunning))
			pod = pods.Items[0].Name
		}, 3*time.Minute, time.Second).Should(Succeed(), "The Agent pod does not run.")
		curl := `curl -sS -o /dev/null -w '%{http_code}' --max-time 30 -H "Authorization: Bearer $OPENAI_API_KEY" ` +
			`-H 'Content-Type: application/json' -H 'x-litellm-customer-id: ` + tenant + `' ` +
			`-d '{"model":"` + mockModel + `","messages":[{"role":"user","content":"hi"}],"user":"` + tenant + `"}' ` +
			`"$OPENAI_BASE_URL/chat/completions"`
		Eventually(func() string {
			out, _ := utils.Stdout(exec.Command("kubectl", "exec", "-n", appNS, pod, "--", "sh", "-c", curl))
			return out
		}, time.Minute, 2*time.Second).Should(Equal("200"), "The model call of the Agent pod did not work.")
		Eventually(func() int { return count(egress.NoTenantCustomer) }, 3*time.Minute, 2*time.Second).
			Should(BeNumerically(">=", 1), "The gateway did not count the Agent call on the reserved customer.")
		Expect(count(customer)).To(Equal(calls), "The gateway counted the Agent call on the tenant.")

		By("refusing the gateway key of the App in a model call from the Agent pod")
		appKey := &corev1.Secret{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: "kd-" + v1}, appKey)).To(Succeed())
		// The key goes to the pod on the standard input. Thus no command line and no log has it.
		relay := `read -r key; curl -sS -o /dev/null -D - --max-time 30 -H "Authorization: Bearer $key" ` +
			`-H 'Content-Type: application/json' ` +
			`-d '{"model":"` + mockModel + `","messages":[{"role":"user","content":"hi"}]}' ` +
			`"$OPENAI_BASE_URL/chat/completions" | tr -d '\r' | grep -i -e '^HTTP/' -e '^koodam-reason:'`
		cmd := exec.Command("kubectl", "exec", "-i", "-n", appNS, pod, "--", "sh", "-c", relay)
		cmd.Stdin = strings.NewReader(string(appKey.Data["key"]) + "\n")
		out, err := cmd.Output()
		Expect(err).NotTo(HaveOccurred(), "The model call with the key of the App did not run.")
		Expect(string(out)).To(And(ContainSubstring(" 403"), ContainSubstring(egress.ReasonAppKeyOutOfPod)),
			"The proxy did not refuse the key of the App from the Agent pod.")
	})

	It("keeps no body of a model call in a record, and each label only in the records of the page", func() {
		expectNoBodyInRecords(appNS, v1, localURL, false)
	})

	It("uses the provider key of a caller for one call, and keeps it out of the gateway", func() {
		expectCallerKey(appNS, v1, v2, localURL, token)
	})

	// The list stays for the next specs, because they do not read the records.
	It("keeps no label of a call in the records of a protected App", func() {
		protectApp(appNS, appName, v1, "--protected-records", chartArgs...)
		expectNoBodyInRecords(appNS, v1, localURL, true)
	})

	It("refuses a caller of a tenant at its limit, and keeps the caller out of the protected records", func() {
		protectApp(appNS, appName, v1, "--tenant-token-caller", append(chartArgs, "--set", "tenants.callerLimits=true")...)
		expectCallerLimits(appNS, v1, localURL)
	})

	It("drains a retiring version and then revokes its key", func() {
		av := &corev1beta1.AppVersion{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: v1}, av)).To(Succeed())
		av.Spec.Lifecycle = corev1beta1.AppVersionRetiring
		Expect(k8s.Update(ctx, av)).To(Succeed())

		By("sending each new session to the other version")
		Eventually(func() []corev1beta1.AppEndpointVersion { return endpoint().Weights }, time.Minute, time.Second).
			Should(Equal([]corev1beta1.AppEndpointVersion{weight(v1, 0), weight(v2, 20), weight(static, 1)}))
		// Each answer comes from a version that stays, so an error or a 503 fails the test.
		rest := func() int {
			got := call(20, "")
			return got[v2] + got[static]
		}
		Eventually(rest, time.Minute, time.Second).Should(Equal(20))

		By("revoking the key after the drain time")
		Eventually(func() bool {
			if err := k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: v1}, av); err != nil {
				return false
			}
			return meta.IsStatusConditionTrue(av.Status.Conditions, corev1beta1.AppVersionRevoked)
		}, drainSeconds*time.Second+3*time.Minute, 2*time.Second).Should(BeTrue())
		Expect(meta.IsStatusConditionTrue(av.Status.Conditions, corev1beta1.AppVersionSessionsEnded)).To(BeTrue())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: "kd-" + v1},
				&appsv1.Deployment{}))
		}, time.Minute, time.Second).Should(BeTrue())
		// The other versions serve all the traffic.
		Expect(rest()).To(Equal(20))
	})
	// A key rotation is a new version with the same template. The weight moves to the new version,
	// and the old version retires: it drains with its key, and then the controller blocks the key
	// (#184). Each model call of a client must work in the rotation.
	It("rotates the gateway key of a 2-replica version with no failed call", func() {
		const v3, replicas = "shop-v3", int32(2)
		getVersion := func(name string) *corev1beta1.AppVersion {
			av := &corev1beta1.AppVersion{}
			Expect(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: name}, av)).To(Succeed())
			return av
		}
		ready := func(name string) int32 {
			d := &appsv1.Deployment{}
			if k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: "kd-" + name}, d) != nil {
				return -1
			}
			return d.Status.ReadyReplicas
		}
		setWeights := func(w ...corev1beta1.AppEndpointVersion) {
			Eventually(func() error {
				app := &corev1beta1.App{}
				if err := k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: appName}, app); err != nil {
					return err
				}
				app.Spec.Endpoints[0].Versions = w
				return k8s.Update(ctx, app)
			}, time.Minute, time.Second).Should(Succeed())
		}
		// model sends one request through the Gateway to the path that makes a model call with the
		// tenant token. It gives back the version that answered and the answer.
		model := func() (string, string) {
			req, err := http.NewRequest(http.MethodGet, localURL+"model?token", nil)
			if err != nil {
				return "", err.Error()
			}
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := httpClient.Do(req)
			if err != nil {
				return "", "error " + err.Error()
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			return resp.Header.Get("Koodam-Test-Version"), fmt.Sprintf("%d %s", resp.StatusCode, body)
		}

		By("giving the version with the key 2 replicas and all the traffic")
		Eventually(func() error {
			av := getVersion(v2)
			av.Spec.Replicas = new(replicas)
			return k8s.Update(ctx, av)
		}, time.Minute, time.Second).Should(Succeed())
		setWeights(weight(v2, 1), weight(static, 0))
		Eventually(func() int32 { return ready(v2) }, 3*time.Minute, time.Second).Should(Equal(replicas))
		Eventually(func() []corev1beta1.AppEndpointVersion { return endpoint().Weights }, time.Minute, time.Second).
			Should(Equal([]corev1beta1.AppEndpointVersion{weight(v2, 1), weight(static, 0)}))
		Eventually(func() string { _, out := model(); return out }, 2*time.Minute, time.Second).Should(Equal("200 200"))
		// Envoy can send a request to the version of the old route for a short time.
		Eventually(func() string { got, _ := model(); return got }, time.Minute, time.Second).Should(Equal(v2))

		By("sending model calls without a stop in the rotation")
		var (
			mu       sync.Mutex
			answers  = map[string]int{}
			failures []string
			// afterRevoke counts the answers of the old version after its key is blocked.
			afterRevoke, total int
			revoked            bool
			// step is the step of the test at the time of each call, for the record of a failure.
			step = "the calls to the old version only"
		)
		stop, done := make(chan struct{}), make(chan struct{})
		start := time.Now()
		go func() {
			defer GinkgoRecover()
			defer close(done)
			for {
				select {
				case <-stop:
					return
				default:
				}
				sent := time.Now()
				got, out := model()
				took := time.Since(sent).Round(time.Millisecond)
				mu.Lock()
				total++
				if out == "200 200" && (got == v2 || got == v3) {
					answers[got]++
					if revoked && got == v2 {
						afterRevoke++
					}
				} else {
					failures = append(failures, fmt.Sprintf("%s after %s, in %s: %s, version %q, %s",
						time.Now().UTC().Format(time.RFC3339Nano), time.Since(start).Round(time.Millisecond), step,
						took, got, out))
				}
				mu.Unlock()
				time.Sleep(100 * time.Millisecond)
			}
		}()
		stopCalls := func() {
			select {
			case <-stop:
			default:
				close(stop)
			}
			<-done
		}
		DeferCleanup(stopCalls)
		count := func(name string) int {
			mu.Lock()
			defer mu.Unlock()
			return answers[name]
		}
		// stepBy starts a step of the test and records its name for the failures.
		stepBy := func(text string) {
			By(text)
			mu.Lock()
			step = text
			mu.Unlock()
		}
		Eventually(func() int { return count(v2) }, time.Minute, time.Second).Should(BeNumerically(">=", 20))

		stepBy("making the new version with the same template and a new key")
		next := version(v3)
		next.Spec.Template = getVersion(v2).Spec.Template
		next.Spec.Replicas = new(replicas)
		Expect(k8s.Create(ctx, next)).To(Succeed())
		Eventually(func() int32 { return ready(v3) }, 3*time.Minute, time.Second).Should(Equal(replicas))
		Eventually(func() bool {
			return meta.IsStatusConditionTrue(getVersion(v3).Status.Conditions, condGatewayKeyReady)
		}, 2*time.Minute, time.Second).Should(BeTrue())
		oldAlias, newAlias := getVersion(v2).Status.KeyAlias, getVersion(v3).Status.KeyAlias
		Expect(newAlias).NotTo(BeEmpty())
		Expect(newAlias).NotTo(Equal(oldAlias), "The new version has the key of the old version.")

		stepBy("moving the traffic to the new version")
		setWeights(weight(v2, 1), weight(v3, 1), weight(static, 0))
		Eventually(func() int { return count(v3) }, 2*time.Minute, time.Second).Should(BeNumerically(">=", 20))

		stepBy("retiring the old version")
		Eventually(func() error {
			av := getVersion(v2)
			av.Spec.Lifecycle = corev1beta1.AppVersionRetiring
			return k8s.Update(ctx, av)
		}, time.Minute, time.Second).Should(Succeed())
		Eventually(func() []corev1beta1.AppEndpointVersion { return endpoint().Weights }, time.Minute, time.Second).
			Should(Equal([]corev1beta1.AppEndpointVersion{weight(v2, 0), weight(v3, 1), weight(static, 0)}))

		stepBy("blocking the old key after the drain time")
		Eventually(func() bool {
			return meta.IsStatusConditionTrue(getVersion(v2).Status.Conditions, corev1beta1.AppVersionRevoked)
		}, drainSeconds*time.Second+3*time.Minute, 2*time.Second).Should(BeTrue())
		mu.Lock()
		revoked, step = true, "the time after the revoke"
		mu.Unlock()
		Eventually(func() int32 { return ready(v2) }, time.Minute, time.Second).Should(Equal(int32(-1)))
		before := count(v3)
		Eventually(func() int { return count(v3) - before }, time.Minute, time.Second).Should(BeNumerically(">=", 20))
		stopCalls()
		elapsed := time.Since(start)

		mu.Lock()
		defer mu.Unlock()
		_, _ = fmt.Fprintf(GinkgoWriter, "rotation: %d calls, %d failures, answers %v, %s\n",
			total, len(failures), answers, elapsed.Round(time.Second))
		Expect(failures).To(BeEmpty(), "A model call failed in the rotation.")
		Expect(afterRevoke).To(BeZero(), "The old version answered after its key was blocked.")

		if dir := os.Getenv(resultsEnv); dir != "" {
			By("writing the result of the rotation")
			out, err := json.MarshalIndent(map[string]any{
				"date_utc": time.Now().UTC().Format(time.RFC3339), "test": CurrentSpecReport().FullText(),
				"replicas": replicas, "drain_seconds": drainSeconds, "seconds": int(elapsed.Seconds()),
				"calls": total, "failures": len(failures), "answers": answers,
				"old_key_alias": oldAlias, "new_key_alias": newAlias, "old_key_revoked": true,
			}, "", "  ")
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(dir, "app-key-rotation.json"), append(out, '\n'), 0o644)).To(Succeed())
		}
	})
})
