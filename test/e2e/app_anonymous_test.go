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
	"os/exec"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/test/utils"
)

// The anonymous App of the suite and its limits. The App has 2 check pods, and each pod gets one
// half of the rate.
const (
	anonymousApp     = "counts"
	anonymousVersion = "counts-v1"
	anonymousHost    = "counts.example.com"
	anonymousPods    = 2
	anonymousRate    = 5
	anonymousBurst   = 5
	anonymousBytes   = 64
	// senderMarker is an address that no record and no request of the App can have.
	senderMarker = "192.0.2.77"
)

// anonymousValues is the list of the operator, as an item of the Helm values under "apps".
func anonymousValues(namespace string) string {
	return fmt.Sprintf("  anonymous:\n  - {app: %s/%s, maxBodyBytes: %d, requestsPerSecond: %d, burst: %d}\n",
		namespace, anonymousApp, anonymousBytes, anonymousRate, anonymousBurst)
}

// anonymousServer is the App. It answers each POST with the headers that it got.
const anonymousServer = `
import http.server, json
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = json.dumps(list(self.headers.items())).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length") or 0))
        self.do_GET()
    def log_message(self, *args):
        pass
http.server.ThreadingHTTPServer(("", 8080), H).serve_forever()
`

// postAnonymous sends one request with no claim through the Gateway. With no length, the request
// has a chunked body.
func postAnonymous(url, host string, size int, length bool) (status int, reason, body string, err error) {
	var data io.Reader = strings.NewReader(strings.Repeat("x", size))
	if !length {
		data = io.NopCloser(data)
	}
	req, err := http.NewRequest(http.MethodPost, url, data)
	if err != nil {
		return 0, "", "", err
	}
	req.Host = host
	for _, name := range []string{"X-Forwarded-For", "X-Real-Ip", "Forwarded", "True-Client-Ip"} {
		req.Header.Set(name, senderMarker)
	}
	req.Header.Set("Koodam-Caller", "forged")
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Koodam-Reason"), string(text), err
}

// expectAnonymousApp makes an App in the list of the operator with 2 check pods. It examines the
// limits, the headers of the App and the records, and that the App other keeps its claim check.
func expectAnonymousApp(v *corev1beta1.AppVersion, gateway, url string) {
	app := &corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: anonymousApp, Namespace: v.Namespace},
		Spec: corev1beta1.AppSpec{Endpoints: []corev1beta1.AppEndpoint{{Name: "web", Port: "http",
			Hostnames: []string{anonymousHost}, Gateway: corev1beta1.AppGatewayReference{Name: gateway},
			Versions: []corev1beta1.AppEndpointVersion{{Name: v.Name, Weight: new(int32(100))}}}}}}
	v.Spec.Replicas = new(int32(anonymousPods))
	for _, o := range []client.Object{app, v} {
		Expect(k8s.Create(ctx, o)).To(Succeed())
		DeferCleanup(func() { _ = k8s.Delete(ctx, o) })
	}
	checks, _ := expectClaimCheck(systemNS, v.Namespace, v.Name)
	pods := &corev1.PodList{}
	Expect(k8s.List(ctx, pods, client.InNamespace(checks),
		client.MatchingLabels{"koodam.dev/claim-app-version": v.Name})).To(Succeed())
	Expect(pods.Items).To(HaveLen(anonymousPods))

	// send tries again after a 429, because the requests before use the rate too.
	send := func(g Gomega, size int, length bool) (int, string, string) {
		status, reason, body, err := postAnonymous(url, anonymousHost, size, length)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(status).NotTo(Equal(http.StatusTooManyRequests))
		return status, reason, body
	}
	By("sending a request with no claim to the App and to a different App")
	var body string
	Eventually(func(g Gomega) {
		var status int
		status, _, body = send(g, anonymousBytes, true)
		g.Expect(status).To(Equal(http.StatusOK))
	}, 3*time.Minute, time.Second).Should(Succeed())
	var headers [][2]string
	Expect(json.Unmarshal([]byte(body), &headers)).To(Succeed())
	Expect(body).NotTo(ContainSubstring(senderMarker))
	for _, h := range headers {
		Expect(strings.ToLower(h[0])).NotTo(Or(ContainSubstring("forwarded-for"), ContainSubstring("address"),
			HavePrefix("koodam-")), "The App got the header %s.", h[0])
	}
	status, _, _, err := postAnonymous(url, "shop.example.com", 1, true)
	Expect(err).NotTo(HaveOccurred())
	Expect(status).To(Equal(http.StatusUnauthorized), "A different App does not keep its claim check.")

	By("sending a body that is too large")
	for _, length := range []bool{true, false} {
		Eventually(func(g Gomega) {
			status, reason, _ := send(g, anonymousBytes+1, length)
			g.Expect(status).To(Equal(http.StatusRequestEntityTooLarge))
			g.Expect(reason).To(Equal("BodyTooLarge"))
		}, 30*time.Second, time.Second).Should(Succeed())
	}

	By("sending more requests than the rate of the App to its 2 check pods")
	var mu sync.Mutex
	got := map[string]int{}
	start := time.Now()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for time.Since(start) < 15*time.Second {
				status, reason, _, err := postAnonymous(url, anonymousHost, 1, true)
				mu.Lock()
				if err != nil {
					got["error"]++
				} else {
					got[strings.TrimSpace(fmt.Sprint(status, " ", reason))]++
				}
				mu.Unlock()
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
	wg.Wait()
	seconds := time.Since(start).Seconds()
	_, _ = fmt.Fprintf(GinkgoWriter, "%.1f s: %v\n", seconds, got)
	Expect(got).To(HaveLen(2), "An answer is not 200 and not 429: %v", got)
	Expect(got["429 AppRateLimited"]).To(BeNumerically(">", 0))
	// The sum of the bursts of the pods is the burst and one less than the number of pods, at most.
	Expect(float64(got["200"])).To(BeNumerically("<=", anonymousBurst+anonymousPods-1+anonymousRate*seconds))
	// One pod cannot give this number of answers, so the 2 pods share the rate of the App.
	Expect(float64(got["200"])).To(BeNumerically(">", 3+anonymousRate*seconds/anonymousPods))

	By("reading the spans of each check pod and the condition of the version")
	for _, p := range pods.Items {
		out, err := utils.Run(exec.Command("kubectl", "-n", checks, "logs", p.Name, "--tail=-1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(And(ContainSubstring(`"outcome":"anonymous"`), ContainSubstring(`"outcome":"AppRateLimited"`)))
		Expect(out).NotTo(Or(ContainSubstring(senderMarker), ContainSubstring(`"caller"`), ContainSubstring("forged")))
	}
	live := &corev1beta1.AppVersion{}
	Expect(k8s.Get(ctx, client.ObjectKeyFromObject(v), live)).To(Succeed())
	Expect(live.Status.Conditions).To(ContainElement(And(HaveField("Type", "ClaimCheck"),
		HaveField("Status", metav1.ConditionFalse), HaveField("Reason", "Anonymous"))))
}
