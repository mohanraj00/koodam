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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/test/utils"
)

// The names of the HTTPS endpoint. They are the names of docs/app-https.md.
const (
	httpsHost    = "books.example.com"
	httpsApp     = "library"
	httpsVersion = "library-v1"
	httpsGateway = "public"
	httpsSecret  = "books-tls"
	// httpsGatewayNS is the namespace of the Gateway and the certificate, and httpsOtherNS is a
	// namespace that the listener does not admit.
	httpsGatewayNS = "koodam-e2e-public"
	httpsOtherNS   = "koodam-e2e-other"
	// The local ports of the HTTPS listener and of the HTTP listener.
	httpsPort, redirectPort = "18443", "18081"
)

// testCA is a certificate authority that only the test uses.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestCA() *testCA {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "koodam e2e"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	Expect(err).NotTo(HaveOccurred())
	cert, err := x509.ParseCertificate(der)
	Expect(err).NotTo(HaveOccurred())
	return &testCA{cert: cert, key: key}
}

// secretData makes a certificate for host with the serial number, as the data of a TLS Secret.
func (ca *testCA) secretData(host string, serial int64) map[string][]byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, key.Public(), ca.key)
	Expect(err).NotTo(HaveOccurred())
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	Expect(err).NotTo(HaveOccurred())
	return map[string][]byte{
		corev1.TLSCertKey:       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		corev1.TLSPrivateKeyKey: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}),
	}
}

// client gives back an HTTP client that trusts only the CA. It sends each connection to the local
// port, so the test needs no DNS name. Each request has its own connection.
func (ca *testCA) client(port string) *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	return &http.Client{Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: pool},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:"+port)
			}}}
}

// httpsAnswer is the answer of one request.
type httpsAnswer struct {
	status         int
	body, location string
	// serial is the serial number of the certificate of the server.
	serial int64
}

// get sends one request. An error gives an answer with the status 0 and the error as its body.
func get(c *http.Client, url, token string) httpsAnswer {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	Expect(err).NotTo(HaveOccurred())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		return httpsAnswer{body: err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	a := httpsAnswer{status: resp.StatusCode, body: string(body), location: resp.Header.Get("Location")}
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		a.serial = resp.TLS.PeerCertificates[0].SerialNumber.Int64()
	}
	return a
}

// gatewayResource makes an object of the Gateway API.
func gatewayResource(kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetAPIVersion("gateway.networking.k8s.io/v1")
	u.SetKind(kind)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

// podStarts gives back the UID and the restarts of each pod of a version and of its check.
func podStarts(namespace, checks, version string) map[string]int32 {
	starts := map[string]int32{}
	for ns, labels := range map[string]client.MatchingLabels{
		namespace: {"koodam.dev/app-version": version},
		checks:    {"koodam.dev/claim-app-version": version, "koodam.dev/claim-namespace": namespace},
	} {
		l := &corev1.PodList{}
		Expect(k8s.List(ctx, l, client.InNamespace(ns), labels)).To(Succeed())
		Expect(l.Items).NotTo(BeEmpty(), "The version has no pod in "+ns+".")
		for _, p := range l.Items {
			for _, c := range p.Status.ContainerStatuses {
				starts[string(p.UID)+"/"+c.Name] = c.RestartCount
			}
		}
	}
	return starts
}

// expectHTTPSEndpoint does the steps of docs/app-https.md with a test certificate authority: a
// Gateway with an HTTPS listener for one host name, an App behind it, and a new certificate. v is
// the version of the App. class is the GatewayClass, and proxyNS is the namespace of the pods of
// the Gateway.
func expectHTTPSEndpoint(v *corev1beta1.AppVersion, class, proxyNS string) {
	appNS, ca := v.Namespace, newTestCA()
	https := map[string]any{"name": "https", "protocol": "HTTPS", "port": int64(443), "hostname": httpsHost,
		"tls": map[string]any{"mode": "Terminate", "certificateRefs": []any{map[string]any{"name": httpsSecret}}},
		"allowedRoutes": map[string]any{"namespaces": map[string]any{"from": "Selector",
			"selector": map[string]any{"matchLabels": map[string]any{corev1.LabelMetadataName: appNS}}}}}
	http80 := map[string]any{"name": "http", "protocol": "HTTP", "port": int64(80), "hostname": httpsHost,
		"allowedRoutes": map[string]any{"namespaces": map[string]any{"from": "Same"}}}
	parent := func(listener string) []any {
		return []any{map[string]any{"name": httpsGateway, "namespace": httpsGatewayNS, "sectionName": listener}}
	}
	redirect := func(to map[string]any) []any {
		return []any{map[string]any{"filters": []any{
			map[string]any{"type": "RequestRedirect", "requestRedirect": to}}}}
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: httpsSecret, Namespace: httpsGatewayNS},
		Type: corev1.SecretTypeTLS, Data: ca.secretData(httpsHost, 100)}
	// The route of the other namespace has the host name of the App. It redirects each request.
	foreign := gatewayResource("HTTPRoute", httpsOtherNS, "books", map[string]any{"parentRefs": parent("https"),
		"hostnames": []any{httpsHost}, "rules": redirect(map[string]any{"hostname": "other.example.com"})})

	By("making the Gateway with an HTTPS listener, the redirect and the App")
	for _, ns := range []string{httpsGatewayNS, httpsOtherNS} {
		o := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
		Expect(k8s.Create(ctx, o)).To(Succeed())
		DeferCleanup(func() { _ = k8s.Delete(ctx, o) })
	}
	app := &corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: httpsApp, Namespace: appNS},
		Spec: corev1beta1.AppSpec{Endpoints: []corev1beta1.AppEndpoint{{Name: "web", Port: "http",
			Hostnames: []string{httpsHost},
			Gateway: corev1beta1.AppGatewayReference{Name: httpsGateway, Namespace: httpsGatewayNS,
				SectionName: "https"},
			Versions: []corev1beta1.AppEndpointVersion{{Name: v.Name, Weight: new(int32(1))}}}}}}
	for _, o := range []client.Object{secret,
		gatewayResource("Gateway", httpsGatewayNS, httpsGateway, map[string]any{"gatewayClassName": class,
			"listeners": []any{https, http80}}),
		gatewayResource("HTTPRoute", httpsGatewayNS, "redirect", map[string]any{"parentRefs": parent("http"),
			"hostnames": []any{httpsHost}, "rules": redirect(map[string]any{"scheme": "https", "statusCode": int64(301)})}),
		foreign, app, v,
	} {
		Expect(k8s.Create(ctx, o)).To(Succeed())
		DeferCleanup(func() { _ = k8s.Delete(ctx, o) })
	}

	By("waiting for the route, the pods and the claim check")
	Eventually(func() string {
		_ = k8s.Get(ctx, client.ObjectKeyFromObject(app), app)
		if len(app.Status.Endpoints) != 1 {
			return ""
		}
		return app.Status.Endpoints[0].RouteState
	}, 5*time.Minute, 2*time.Second).Should(Equal(corev1beta1.AppRouteAccepted))
	checks, _ := expectClaimCheck(systemNS, appNS, v.Name)
	owner := client.MatchingLabels{"gateway.envoyproxy.io/owning-gateway-name": httpsGateway,
		"gateway.envoyproxy.io/owning-gateway-namespace": httpsGatewayNS}
	services := &corev1.ServiceList{}
	Eventually(func() int {
		_ = k8s.List(ctx, services, client.InNamespace(proxyNS), owner)
		return len(services.Items)
	}, 3*time.Minute, 2*time.Second).Should(Equal(1))
	_, err := utils.Run(exec.Command("kubectl", "-n", proxyNS, "wait", "--for=condition=Available", "deployment",
		"-l", "gateway.envoyproxy.io/owning-gateway-namespace="+httpsGatewayNS, "--timeout", "5m"))
	Expect(err).NotTo(HaveOccurred(), "The proxy of the Gateway did not start.")
	keepForward(proxyNS, "svc/"+services.Items[0].Name, httpsPort+":443")
	keepForward(proxyNS, "svc/"+services.Items[0].Name, redirectPort+":80")
	// answer sends a request again only if it got no HTTP answer, because the forward can start again.
	answer := func(c *http.Client, url, token string) (a httpsAnswer) {
		Eventually(func() int { a = get(c, url, token); return a.status }, 30*time.Second, time.Second).
			ShouldNot(BeZero(), "The Gateway gave no answer.")
		return a
	}

	const url = "https://" + httpsHost + "/"
	token, secure := claimToken("e2e-reader"), ca.client(httpsPort)
	By("calling the App through HTTPS with a token")
	Eventually(func() httpsAnswer { return get(secure, url, token) }, 3*time.Minute, 2*time.Second).
		Should(Equal(httpsAnswer{status: http.StatusOK, body: v.Name, serial: 100}))

	By("calling the App through HTTPS with no token")
	refused := answer(secure, url, "")
	Expect(refused.status).To(Equal(http.StatusUnauthorized))
	Expect(refused.body).NotTo(ContainSubstring(v.Name))

	By("calling port 80")
	plain := answer(ca.client(redirectPort), "http://"+httpsHost+"/", token)
	Expect(plain.status).To(Equal(http.StatusMovedPermanently), plain.body)
	Expect(strings.TrimSuffix(plain.location, "/")).To(Equal("https://" + httpsHost))

	By("examining the route of a namespace that the listener does not admit")
	Eventually(func() string { return routeAccepted(foreign) }, time.Minute, time.Second).
		Should(Equal("False NotAllowedByListeners"))
	for range 10 {
		Expect(answer(secure, url, token).status).To(Equal(http.StatusOK), "The route of the other namespace has an effect.")
	}

	By("replacing the certificate")
	before := podStarts(appNS, checks, v.Name)
	Eventually(func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
			return err
		}
		secret.Data = ca.secretData(httpsHost, 200)
		return k8s.Update(ctx, secret)
	}, time.Minute, time.Second).Should(Succeed())
	Eventually(func() int64 { return get(secure, url, token).serial }, 2*time.Minute, time.Second).
		Should(Equal(int64(200)))
	Expect(answer(secure, url, token)).To(Equal(httpsAnswer{status: http.StatusOK, body: v.Name, serial: 200}))
	Expect(podStarts(appNS, checks, v.Name)).To(Equal(before), "A pod of the App started again.")
}

// routeAccepted gives back the status and the reason of the condition Accepted of an HTTPRoute.
func routeAccepted(route *unstructured.Unstructured) string {
	live := route.DeepCopy()
	if k8s.Get(ctx, client.ObjectKeyFromObject(route), live) != nil {
		return ""
	}
	parents, _, _ := unstructured.NestedSlice(live.Object, "status", "parents")
	for _, p := range parents {
		list, _, _ := unstructured.NestedSlice(p.(map[string]any), "conditions")
		for _, c := range list {
			if m := c.(map[string]any); m["type"] == "Accepted" {
				return fmt.Sprintf("%v %v", m["status"], m["reason"])
			}
		}
	}
	return ""
}
