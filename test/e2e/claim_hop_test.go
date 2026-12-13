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
	"runtime"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/mohanraj00/koodam/test/utils"
)

// hopServer is an app that keeps its connections and answers each GET with 2 bytes.
const hopServer = `
import http.server
class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    disable_nagle_algorithm = True
    def do_GET(self):
        self.send_response(200)
        self.send_header("Content-Length", "2")
        self.end_headers()
        self.wfile.write(b"ok")
    def log_message(self, *args):
        pass
http.server.ThreadingHTTPServer(("", 8080), H).serve_forever()
`

// hopClient reads the token from its standard input. It sends requests to the addresses of its
// arguments in turn, with one connection for each address, and writes the percentiles in ms.
// Before the measurement, it waits until each address answers with 200. A Ready pod is not
// sufficient for that: by default, kube-proxy writes the rules of the node at most one time each
// second, and the node refuses a connection to a Service with no address in the rules. A measured
// request has no second try.
const hopClient = `
import http.client, json, sys, time
count, warm, hosts = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3:]
headers = {"Authorization": "Bearer " + sys.stdin.read().strip()}
def first(h):
    c = http.client.HTTPConnection(h, timeout=10)
    try:
        c.request("GET", "/", headers=headers)
        return "status %d" % c.getresponse().status
    except (OSError, http.client.HTTPException) as e:
        return repr(e)
    finally:
        c.close()
end = time.monotonic() + 60
for h in hosts:
    while (got := first(h)) != "status 200":
        if time.monotonic() > end:
            sys.exit("%s did not answer with 200 in 60 seconds: %s" % (h, got))
        time.sleep(0.1)
conns, times = {h: http.client.HTTPConnection(h, timeout=10) for h in hosts}, {h: [] for h in hosts}
for i in range(warm + count):
    for h in hosts:
        start = time.perf_counter()
        conns[h].request("GET", "/", headers=headers)
        r = conns[h].getresponse()
        r.read()
        ms = (time.perf_counter() - start) * 1000
        if r.status != 200:
            sys.exit("status %d" % r.status)
        if i >= warm:
            times[h].append(ms)
def at(v, p):
    return round(sorted(v)[int(len(v) * p / 100)], 3)
print(json.dumps([{"p50": at(times[h], 50), "p95": at(times[h], 95), "p99": at(times[h], 99)} for h in hosts]))
`

// This spec measures the cost of the network hop between the claim check and the App. It starts
// the same check 2 times: in the pod of the app, as before #492, and in its own pod. It
// writes the times to the log, and with resultsEnv also to a file. No time makes the spec fail,
// because a time in CI is not stable.
var _ = Describe("Claim check hop", Ordered, Label("hop"), func() {
	const (
		ns, sidecar, separate = "koodam-e2e-hop", "hop-sidecar", "hop-separate"
		app, check, runner    = "hop-app", "hop-check", "hop-client"
		count, warm, rounds   = 1000, 100, 5
	)
	BeforeAll(func() {
		claimValues()
		Expect(k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8s.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		Expect(k8s.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: check, Namespace: ns},
			Data: map[string]string{"jwks.json": claimJWKS}})).To(Succeed())
	})

	It("measures the same check in the pod of the app and in its own pod", func() {
		ready := func(port int32) *corev1.Probe {
			return &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{
				TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(port)}}}
		}
		server := corev1.Container{Name: app, Image: pythonImage, Command: []string{"python", "-u", "-c", hopServer},
			ReadinessProbe: ready(8080)}
		checkTo := func(host string) corev1.Container {
			return corev1.Container{Name: check, Image: managerImage, Command: []string{"/app-claim-check"},
				Args: []string{"--issuer", claimIssuer, "--audience", claimAudience, "--tenant-claim", "tenant",
					"--jwks-file", "/jwks/jwks.json", "--app", app, "--version", app, "--upstream-host", host,
					"--route", "15080=8080"},
				VolumeMounts:   []corev1.VolumeMount{{Name: check, MountPath: "/jwks", ReadOnly: true}},
				ReadinessProbe: ready(15080)}
		}
		for name, containers := range map[string][]corev1.Container{
			app: {server}, sidecar: {server, checkTo("127.0.0.1")}, separate: {checkTo(app + "." + ns + ".svc.cluster.local.")},
			runner: {{Name: runner, Image: pythonImage, Command: []string{"sleep", "3600"}}},
		} {
			labels, port := map[string]string{"hop": name}, int32(15080)
			if name == app {
				port = 8080
			}
			Expect(k8s.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
				Spec: corev1.PodSpec{Containers: containers, Volumes: []corev1.Volume{{Name: check,
					VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: check}}}}}}})).To(Succeed())
			Expect(k8s.Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec: corev1.ServiceSpec{Selector: labels, Ports: []corev1.ServicePort{{Port: port}}}})).To(Succeed())
		}
		_, err := utils.Run(exec.Command("kubectl", "-n", ns, "wait", "--for=condition=Ready", "pod", "--all",
			"--timeout", "5m"))
		Expect(err).NotTo(HaveOccurred())

		By("sending the requests to the 2 checks in turn")
		type times struct {
			P50 float64 `json:"p50"`
			P95 float64 `json:"p95"`
			P99 float64 `json:"p99"`
		}
		var inApp, own []times
		for range rounds {
			cmd := exec.Command("kubectl", "-n", ns, "exec", "-i", runner, "--", "python", "-c", hopClient,
				strconv.Itoa(count), strconv.Itoa(warm), sidecar+":15080", separate+":15080")
			cmd.Stdin = strings.NewReader(claimToken(runner))
			var stderr strings.Builder
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			Expect(err).NotTo(HaveOccurred(), "The client failed: %s", &stderr)
			var got []times
			Expect(json.Unmarshal(out, &got)).To(Succeed())
			Expect(got).To(HaveLen(2))
			inApp, own = append(inApp, got[0]), append(own, got[1])
		}

		By("writing the result")
		nodes := map[string]string{}
		l := &corev1.PodList{}
		Expect(k8s.List(ctx, l, client.InNamespace(ns))).To(Succeed())
		for _, p := range l.Items {
			nodes[p.Name] = p.Spec.NodeName
		}
		out, err := json.MarshalIndent(map[string]any{
			"date_utc": time.Now().UTC().Format(time.RFC3339), "test": CurrentSpecReport().FullText(),
			"requests_per_round": count, "warm_up_requests": warm, "rounds": rounds, "connections": 1,
			"platform": runtime.GOOS + "/" + runtime.GOARCH, "cpus": runtime.NumCPU(),
			// GitHub sets these 2 variables in a hosted runner.
			"runner": strings.TrimSpace(os.Getenv("RUNNER_ENVIRONMENT") + " " + os.Getenv("ImageOS")),
			"nodes":  nodes, "check_in_app_pod_ms": inApp, "check_in_own_pod_ms": own,
		}, "", "  ")
		Expect(err).NotTo(HaveOccurred())
		_, _ = fmt.Fprintf(GinkgoWriter, "The times of the claim check hop:\n%s\n", out)
		if dir := os.Getenv(resultsEnv); dir != "" {
			Expect(os.WriteFile(filepath.Join(dir, "app-claim-check-hop.json"), append(out, '\n'), 0o644)).To(Succeed())
		}
	})
})
