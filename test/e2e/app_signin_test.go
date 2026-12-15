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
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/test/utils"
)

// The names of the browser sign-in. They are the names of docs/app-signin.md.
const (
	signinHost, loginHost    = "desk.example.com", "login.example.com"
	signinApp, signinVersion = "desk", "desk-v1"
	// signinNS is the namespace of the Gateway, of its certificate and of the test issuer.
	signinNS                     = "koodam-e2e-signin"
	signinGateway, signinSecret  = "signin", "desk-tls"
	signinClient, signinClientSc = "koodam-e2e-desk", "desk-oidc"
	signinPolicy, signinIssuer   = "desk-signin", "oidc-issuer"
	// The local ports of the HTTPS listener and of the test issuer.
	signinPort, loginPort = "18444", "18090"
)

// signinAppServer is the app of the sign-in spec. It answers each GET with the caller label of
// the claim check, the names of the cookies that it gets, and if it gets an Authorization header.
const signinAppServer = `
import http.server, json
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        names = sorted(p.split("=", 1)[0].strip() for p in self.headers.get("Cookie", "").split(";") if p.strip())
        body = json.dumps({"caller": self.headers.get("Koodam-Caller", ""), "cookies": names,
            "authorization": "Authorization" in self.headers}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *args):
        pass
http.server.ThreadingHTTPServer(("", 8080), H).serve_forever()
`

// browser is an HTTP client with a cookie jar. It follows no redirect by itself, so the test sees
// each step. It sends each connection for a host name to the local port of that host name.
type browser struct {
	c   *http.Client
	jar *cookiejar.Jar
}

// step is the answer of one request of a browser.
type step struct {
	url, location, body string
	status              int
	cookies             []*http.Cookie
}

func newBrowser(ca *testCA, ports map[string]string) *browser {
	jar, err := cookiejar.New(nil)
	Expect(err).NotTo(HaveOccurred())
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	return &browser{jar: jar, c: &http.Client{Jar: jar, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: pool},
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				host, _, err := net.SplitHostPort(address)
				if err != nil || ports[host] == "" {
					return nil, fmt.Errorf("the test has no port for %s", address)
				}
				return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:"+ports[host])
			}}}}
}

// get sends one GET. With a token, the request has the token in the Authorization header. An
// error gives a step with the status 0 and the error as its body.
func (b *browser) get(target, token string) step {
	req, err := http.NewRequest(http.MethodGet, target, nil)
	Expect(err).NotTo(HaveOccurred())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := b.c.Do(req)
	if err != nil {
		return step{url: target, body: err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	s := step{url: target, status: resp.StatusCode, body: string(body), cookies: resp.Cookies()}
	if loc, err := resp.Location(); err == nil {
		s.location = loc.String()
	}
	return s
}

// follow sends a GET and follows each redirect, with a maximum of 10. It gives back each step.
func (b *browser) follow(target string) []step {
	var steps []step
	for range 10 {
		s := b.get(target, "")
		steps = append(steps, s)
		if s.location == "" {
			return steps
		}
		target = s.location
	}
	Fail("More than 10 redirects from " + steps[0].url)
	return steps
}

// last gives back the last step.
func last(steps []step) step { return steps[len(steps)-1] }

// cookieNames gives back the names of the cookies of the jar for a URL.
func (b *browser) cookieNames(target string) []string {
	u, err := url.Parse(target)
	Expect(err).NotTo(HaveOccurred())
	cookies := b.jar.Cookies(u)
	names := make([]string, 0, len(cookies))
	for _, c := range cookies {
		names = append(names, c.Name)
	}
	return names
}

// appAnswer is the JSON answer of signinAppServer.
type appAnswer struct {
	Caller        string   `json:"caller"`
	Cookies       []string `json:"cookies"`
	Authorization bool     `json:"authorization"`
}

func parseAppAnswer(s step) appAnswer {
	Expect(s.status).To(Equal(http.StatusOK), s.url+" "+s.body)
	var a appAnswer
	Expect(json.Unmarshal([]byte(s.body), &a)).To(Succeed(), s.body)
	return a
}

// isSignInPage is true for the sign-in page of the test issuer.
func isSignInPage(s step) bool {
	return s.status == http.StatusOK && strings.HasPrefix(s.url, "http://"+loginHost+"/authorize?") &&
		strings.Contains(s.body, "sign-in page")
}

// policyAccepted gives back the status and the reason of the condition Accepted of a policy of
// Envoy Gateway, for each ancestor.
func policyAccepted(policy *unstructured.Unstructured) string {
	live := policy.DeepCopy()
	if k8s.Get(ctx, client.ObjectKeyFromObject(policy), live) != nil {
		return ""
	}
	ancestors, _, _ := unstructured.NestedSlice(live.Object, "status", "ancestors")
	var got []string
	for _, a := range ancestors {
		list, _, _ := unstructured.NestedSlice(a.(map[string]any), "conditions")
		for _, c := range list {
			if m := c.(map[string]any); m["type"] == "Accepted" {
				got = append(got, fmt.Sprintf("%v %v", m["status"], m["reason"]))
			}
		}
	}
	return strings.Join(got, ",")
}

// issuerObjects gives back the objects of the test issuer: its key, its program, its Deployment
// and its Service. The client secret is the secret of the client of the App.
func issuerObjects(clientSecret string) []client.Object {
	dir, err := utils.GetProjectDir()
	Expect(err).NotTo(HaveOccurred())
	src, err := os.ReadFile(filepath.Join(dir, "test", "e2e", "testdata", "oidc_issuer.py"))
	Expect(err).NotTo(HaveOccurred())
	claimValues()
	key, err := json.Marshal(map[string]string{"n": claimRSA.N.String(), "d": claimRSA.D.String()})
	Expect(err).NotTo(HaveOccurred())
	labels := map[string]string{"app": signinIssuer}
	om := metav1.ObjectMeta{Name: signinIssuer, Namespace: signinNS, Labels: labels}
	env := []corev1.EnvVar{{Name: "ISSUER", Value: claimIssuer}, {Name: "AUDIENCE", Value: claimAudience},
		{Name: "CLIENT_ID", Value: signinClient}, {Name: "KID", Value: claimRSAKid}}
	return []client.Object{
		&corev1.Secret{ObjectMeta: om, Data: map[string][]byte{"key.json": key, "client-secret": []byte(clientSecret)}},
		&corev1.ConfigMap{ObjectMeta: om, Data: map[string]string{"issuer.py": string(src)}},
		&appsv1.Deployment{ObjectMeta: om, Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "issuer", Image: pythonImage, Command: []string{"python", "-u", "/app/issuer.py"}, Env: env,
					Ports: []corev1.ContainerPort{{ContainerPort: 8080}},
					ReadinessProbe: &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080)}}},
					VolumeMounts: []corev1.VolumeMount{{Name: "app", MountPath: "/app"},
						{Name: "keys", MountPath: "/keys", ReadOnly: true}},
				}},
				Volumes: []corev1.Volume{
					{Name: "app", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: signinIssuer}}}},
					{Name: "keys", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
						SecretName: signinIssuer}}},
				},
			}},
		}},
		&corev1.Service{ObjectMeta: om, Spec: corev1.ServiceSpec{Selector: labels,
			Ports: []corev1.ServicePort{{Port: 8080, TargetPort: intstr.FromInt32(8080)}}}},
	}
}

// clusterText gives back the logs of each pod of the namespaces, the events of the cluster and the
// objects of the sign-in as one text. The test only searches it, and it writes no part of it.
func clusterText(namespaces []string, objects ...string) string {
	var all strings.Builder
	for _, ns := range namespaces {
		pods := &corev1.PodList{}
		Expect(k8s.List(ctx, pods, client.InNamespace(ns))).To(Succeed())
		for _, p := range pods.Items {
			out, _ := exec.Command("kubectl", "-n", ns, "logs", p.Name, "--all-containers", "--tail=-1").Output()
			all.Write(out)
		}
	}
	out, err := exec.Command("kubectl", "get", "events", "-A", "-o", "json").Output()
	Expect(err).NotTo(HaveOccurred())
	all.Write(out)
	for _, o := range objects {
		parts := strings.SplitN(o, "/", 2)
		out, err := exec.Command("kubectl", "-n", parts[0], "get", parts[1], "-o", "json").Output()
		Expect(err).NotTo(HaveOccurred(), "Failed to read "+o)
		all.Write(out)
	}
	return all.String()
}

// keepForward runs "kubectl port-forward" until the cleanup of the spec, and it starts the forward
// again when it ends. kubectl ends a forward after one connection that the pod resets.
func keepForward(namespace, target, ports string) {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			fwd := exec.Command("kubectl", "-n", namespace, "port-forward", target, ports)
			fwd.Stdout, fwd.Stderr = GinkgoWriter, GinkgoWriter
			if fwd.Start() == nil {
				ended := make(chan struct{})
				go func() { _ = fwd.Wait(); close(ended) }()
				select {
				case <-stop:
					_ = fwd.Process.Kill()
					<-ended
					return
				case <-ended:
				}
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Second):
			}
		}
	}()
	DeferCleanup(func() { close(stop); <-done })
}

// expectBrowserSignIn does the steps of docs/app-signin.md with a test issuer: a Gateway with an
// HTTPS listener, an App behind it, and the OIDC policy of Envoy Gateway on the route of the App. v
// is the version of the App, with signinAppServer. class is the GatewayClass, and proxyNS is the
// namespace of the pods of the Gateway.
func expectBrowserSignIn(v *corev1beta1.AppVersion, class, proxyNS string) {
	appNS, ca := v.Namespace, newTestCA()
	secretBytes := make([]byte, 24)
	_, err := rand.Read(secretBytes)
	Expect(err).NotTo(HaveOccurred())
	clientSecret := hex.EncodeToString(secretBytes)
	https := map[string]any{"name": "https", "protocol": "HTTPS", "port": int64(443), "hostname": signinHost,
		"tls": map[string]any{"mode": "Terminate", "certificateRefs": []any{map[string]any{"name": signinSecret}}},
		"allowedRoutes": map[string]any{"namespaces": map[string]any{"from": "Selector",
			"selector": map[string]any{"matchLabels": map[string]any{corev1.LabelMetadataName: appNS}}}}}
	route := "kd-" + signinApp + ".web"
	policy := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"targetRefs": []any{map[string]any{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute", "name": route}},
		"oidc": map[string]any{
			"provider": map[string]any{"issuer": claimIssuer,
				"authorizationEndpoint": "http://" + loginHost + "/authorize",
				"tokenEndpoint":         "http://" + signinIssuer + "." + signinNS + ".svc.cluster.local:8080/token",
				"endSessionEndpoint":    "http://" + loginHost + "/endsession"},
			"clientID":           signinClient,
			"clientSecret":       map[string]any{"name": signinClientSc},
			"redirectURL":        "https://" + signinHost + "/oauth2/callback",
			"logoutPath":         "/logout",
			"forwardAccessToken": true,
			"cookieConfig":       map[string]any{"sameSite": "Lax"},
		}}}}
	policy.SetAPIVersion("gateway.envoyproxy.io/v1alpha1")
	policy.SetKind("SecurityPolicy")
	policy.SetNamespace(appNS)
	policy.SetName(signinPolicy)

	By("making the Gateway, the test issuer, the App and the sign-in policy")
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: signinNS}}
	Expect(k8s.Create(ctx, ns)).To(Succeed())
	DeferCleanup(func() { _ = k8s.Delete(ctx, ns) })
	app := &corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: signinApp, Namespace: appNS},
		Spec: corev1beta1.AppSpec{Endpoints: []corev1beta1.AppEndpoint{{Name: "web", Port: "http",
			Hostnames: []string{signinHost},
			Gateway: corev1beta1.AppGatewayReference{Name: signinGateway, Namespace: signinNS,
				SectionName: "https"},
			Versions: []corev1beta1.AppEndpointVersion{{Name: v.Name, Weight: new(int32(1))}}}}}}
	objects := append(issuerObjects(clientSecret),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: signinSecret, Namespace: signinNS},
			Type: corev1.SecretTypeTLS, Data: ca.secretData(signinHost, 300)},
		gatewayResource("Gateway", signinNS, signinGateway, map[string]any{"gatewayClassName": class,
			"listeners": []any{https}}),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: signinClientSc, Namespace: appNS},
			Data: map[string][]byte{"client-secret": []byte(clientSecret)}},
		app, v, policy)
	for _, o := range objects {
		Expect(k8s.Create(ctx, o)).To(Succeed())
		DeferCleanup(func() { _ = k8s.Delete(ctx, o) })
	}

	By("waiting for the route, the claim check, the policy and the issuer")
	Eventually(func() string {
		_ = k8s.Get(ctx, client.ObjectKeyFromObject(app), app)
		if len(app.Status.Endpoints) != 1 {
			return ""
		}
		return app.Status.Endpoints[0].RouteState
	}, 5*time.Minute, 2*time.Second).Should(Equal(corev1beta1.AppRouteAccepted))
	checks, checkName := expectClaimCheck(systemNS, appNS, v.Name)
	Eventually(func() string { return policyAccepted(policy) }, 2*time.Minute, 2*time.Second).
		Should(Equal("True Accepted"))
	_, err = utils.Run(exec.Command("kubectl", "-n", signinNS, "rollout", "status", "deployment/"+signinIssuer,
		"--timeout", "5m"))
	Expect(err).NotTo(HaveOccurred(), "The test issuer did not start.")
	owner := client.MatchingLabels{"gateway.envoyproxy.io/owning-gateway-name": signinGateway,
		"gateway.envoyproxy.io/owning-gateway-namespace": signinNS}
	services := &corev1.ServiceList{}
	Eventually(func() int {
		_ = k8s.List(ctx, services, client.InNamespace(proxyNS), owner)
		return len(services.Items)
	}, 3*time.Minute, 2*time.Second).Should(Equal(1))
	_, err = utils.Run(exec.Command("kubectl", "-n", proxyNS, "wait", "--for=condition=Available", "deployment",
		"-l", "gateway.envoyproxy.io/owning-gateway-namespace="+signinNS, "--timeout", "5m"))
	Expect(err).NotTo(HaveOccurred(), "The proxy of the Gateway did not start.")
	keepForward(proxyNS, "svc/"+services.Items[0].Name, signinPort+":443")
	keepForward(signinNS, "svc/"+signinIssuer, loginPort+":8080")
	ports := map[string]string{signinHost: signinPort, loginHost: loginPort}
	appURL := "https://" + signinHost + "/"
	// forwarded waits until the two forwards carry a request: a new browser gets the redirect to
	// the sign-in page.
	forwarded := func() {
		Eventually(func() bool { return isSignInPage(last(newBrowser(ca, ports).follow(appURL))) },
			time.Minute, time.Second).Should(BeTrue(), "The local forwards do not carry a request.")
	}
	issuerLog := func() string {
		out, err := exec.Command("kubectl", "-n", signinNS, "logs", "deployment/"+signinIssuer, "--tail=-1").Output()
		Expect(err).NotTo(HaveOccurred())
		return string(out)
	}
	// signIn opens the App in a new browser, gets the sign-in page and sends the form of the user.
	// It gives back the browser and each step, from the first request to the answer of the App.
	signIn := func(user string) (*browser, []step) {
		b := newBrowser(ca, ports)
		var steps []step
		Eventually(func() bool {
			steps = b.follow(appURL)
			return isSignInPage(last(steps))
		}, 2*time.Minute, 2*time.Second).Should(BeTrue(), "The App gave no sign-in page.")
		return b, append(steps, b.follow(last(steps).url+"&user="+user)...)
	}

	By("signing in, and reading the caller name")
	reader, steps := signIn("e2e-reader")
	answer := parseAppAnswer(last(steps))
	Expect(answer.Caller).To(Equal("e2e-reader"))
	Expect(answer.Authorization).To(BeFalse(), "The App got the Authorization header.")
	// Envoy removes its HMAC, expiry and refresh cookies, and it sends the two token cookies on to
	// the App in their encrypted form.
	Expect(answer.Cookies).To(ConsistOf(HavePrefix("AccessToken-"), HavePrefix("IdToken-")))
	var set []*http.Cookie
	for _, s := range steps {
		set = append(set, s.cookies...)
	}
	Expect(set).NotTo(BeEmpty(), "The sign-in set no cookie.")
	for _, c := range set {
		// At the callback, Envoy deletes the cookies of the flow with no attributes.
		if c.MaxAge < 0 || (!c.Expires.IsZero() && c.Expires.Before(time.Now())) {
			continue
		}
		Expect(c.Secure && c.HttpOnly && c.SameSite == http.SameSiteLaxMode).To(BeTrue(),
			"The cookie "+c.Name+" is not Secure, HttpOnly and SameSite=Lax.")
	}
	Expect(parseAppAnswer(reader.get(appURL, "")).Caller).To(Equal("e2e-reader"))
	Expect(issuerLog()).To(ContainSubstring("signed in user=e2e-reader nonce=no"))

	By("sending only the cookies that the App gets")
	session := &url.URL{Scheme: "https", Host: signinHost, Path: "/"}
	var atApp []*http.Cookie
	for _, c := range reader.jar.Cookies(session) {
		if slices.Contains(answer.Cookies, c.Name) {
			atApp = append(atApp, c)
		}
	}
	Expect(atApp).To(HaveLen(2))
	fromApp := newBrowser(ca, ports)
	fromApp.jar.SetCookies(session, atApp)
	Expect(isSignInPage(last(fromApp.follow(appURL)))).To(BeTrue(), "The cookies that the App gets gave a session.")

	By("sending a valid token with no session")
	direct := newBrowser(ca, ports).get(appURL, claimToken("e2e-script"))
	Expect(direct.status).To(Equal(http.StatusFound), direct.body)
	Expect(direct.location).To(HavePrefix("http://" + loginHost + "/authorize?"))

	By("signing out, and getting the sign-in page again")
	copied := reader.jar.Cookies(session)
	out := reader.follow("https://" + signinHost + "/logout")
	Expect(isSignInPage(last(out))).To(BeTrue(), "The sign-out did not end at the sign-in page.")
	Expect(issuerLog()).To(ContainSubstring("end-session user=e2e-reader hint=yes"))
	Expect(reader.cookieNames(appURL)).To(BeEmpty(), "The sign-out left a cookie of the session.")

	By("sending the cookies of the session after the sign-out")
	replay := newBrowser(ca, ports)
	replay.jar.SetCookies(session, copied)
	// The cookies stay valid until the access token expires. docs/app-signin.md gives this limit.
	Expect(parseAppAnswer(replay.get(appURL, "")).Caller).To(Equal("e2e-reader"))

	By("letting a session with no refresh token expire")
	short, steps := signIn("e2e-short")
	Expect(parseAppAnswer(last(steps)).Caller).To(Equal("e2e-short"))
	time.Sleep(12 * time.Second)
	forwarded()
	Expect(isSignInPage(last(short.follow(appURL)))).To(BeTrue(), "An expired session got to the App.")

	By("letting a session with a refresh token expire")
	renewed, steps := signIn("e2e-refresh")
	Expect(parseAppAnswer(last(steps)).Caller).To(Equal("e2e-refresh"))
	time.Sleep(12 * time.Second)
	forwarded()
	Expect(parseAppAnswer(last(renewed.follow(appURL))).Caller).To(Equal("e2e-refresh"))
	Expect(strings.Count(issuerLog(), "refresh user=e2e-refresh")).To(Equal(1))

	By("signing out a session with a refresh token, and sending a copy after its token expires")
	// The test issuer revokes the refresh tokens of the user at the end of the session. Thus the
	// copy ends when its access token expires.
	renewedCopy := renewed.jar.Cookies(session)
	Expect(isSignInPage(last(renewed.follow("https://" + signinHost + "/logout")))).To(BeTrue())
	Expect(issuerLog()).To(ContainSubstring("end-session user=e2e-refresh hint=yes"))
	time.Sleep(12 * time.Second)
	forwarded()
	thief := newBrowser(ca, ports)
	thief.jar.SetCookies(session, renewedCopy)
	Expect(isSignInPage(last(thief.follow(appURL)))).To(BeTrue(), "A copy of a signed-out session got a new token.")
	Expect(issuerLog()).To(ContainSubstring("refresh refused"))
	Expect(strings.Count(issuerLog(), "refresh user=e2e-refresh")).To(Equal(1))

	By("calling the pods of the App and of the check from a client that is not the Gateway")
	pods := &corev1.PodList{}
	Expect(k8s.List(ctx, pods, client.InNamespace(appNS), client.MatchingLabels{"koodam.dev/app-version": v.Name})).
		To(Succeed())
	Expect(pods.Items).NotTo(BeEmpty())
	checkPods := &corev1.PodList{}
	Expect(k8s.List(ctx, checkPods, client.InNamespace(checks), client.MatchingLabels{
		"koodam.dev/claim-app-version": v.Name, "koodam.dev/claim-namespace": appNS})).To(Succeed())
	Expect(checkPods.Items).NotTo(BeEmpty())
	checkPod := checkPods.Items[0]
	Expect(checkPod.Spec.Containers).NotTo(BeEmpty())
	Expect(checkPod.Spec.Containers[0].Ports).NotTo(BeEmpty())
	closed := []string{pods.Items[0].Status.PodIP + ":8080",
		fmt.Sprintf("%s:%d", checkPod.Status.PodIP, checkPod.Spec.Containers[0].Ports[0].ContainerPort),
		"kd-" + v.Name + "." + appNS + ".svc:8080", checkName + "." + checks + ".svc:8080"}
	script := `import sys, urllib.error, urllib.request
for a in sys.argv[1:]:
    try:
        print(a, urllib.request.urlopen("http://" + a + "/", timeout=5).status)
    except urllib.error.HTTPError as e:
        print(a, e.code)
    except Exception:
        print(a, "blocked")
`
	run := append([]string{"-n", "default", "run", "signin-client", "--image", pythonImage, "--restart=Never",
		"--rm", "-i", "--quiet", "--command", "--", "python", "-c", script}, closed...)
	probe, err := exec.Command("kubectl", run...).Output()
	Expect(err).NotTo(HaveOccurred())
	for _, address := range closed {
		Expect(string(probe)).To(ContainSubstring(address+" blocked"), string(probe))
	}

	By("looking for each token and the client secret in the logs, the events and the status")
	issuedOut, err := exec.Command("kubectl", "-n", signinNS, "exec", "deployment/"+signinIssuer, "--",
		"cat", "/tmp/issued").Output()
	Expect(err).NotTo(HaveOccurred(), "Failed to read the values of the test issuer.")
	text := clusterText([]string{proxyNS, signinNS, appNS, checks, systemNS},
		appNS+"/securitypolicy/"+signinPolicy, appNS+"/httproute/"+route, appNS+"/app/"+signinApp,
		appNS+"/appversion/"+v.Name, signinNS+"/gateway/"+signinGateway)
	values := map[string]int{}
	codes := 0
	for line := range strings.SplitSeq(strings.TrimSpace(string(issuedOut)), "\n") {
		kind, value, ok := strings.Cut(line, " ")
		Expect(ok).To(BeTrue())
		values[kind]++
		// The test does not write a value: a failure names only the kind.
		if kind == "code" {
			if strings.Contains(text, value) {
				codes++
			}
			continue
		}
		Expect(strings.Contains(text, value)).To(BeFalse(), "A value of the kind "+kind+" is in the cluster text.")
	}
	Expect(strings.Contains(text, clientSecret)).To(BeFalse(), "The client secret is in the cluster text.")
	Expect(values).To(HaveKey("access"))
	Expect(values).To(HaveKey("refresh"))
	_, _ = fmt.Fprintf(GinkgoWriter, "Issued values: %v. Codes in the cluster text: %d\n", values, codes)

	By("removing the sign-in policy, and calling the App with no token")
	Expect(k8s.Delete(ctx, policy)).To(Succeed())
	Eventually(func() int { return newBrowser(ca, ports).get(appURL, "").status }, 2*time.Minute, 2*time.Second).
		Should(Equal(http.StatusUnauthorized))
}
