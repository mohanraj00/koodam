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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/callerkey"
	"github.com/mohanraj00/koodam/internal/egress"
	"github.com/mohanraj00/koodam/test/utils"
)

// callerKeyProvider is the name of the fake upstream as a provider for the key of a caller.
const callerKeyProvider = "fake"

// callerKeyValues permits the key of a caller for the route fake-responses of values-e2e.yaml.
func callerKeyValues() string {
	return fmt.Sprintf("gateway:\n  bundled:\n    callerKeys:\n"+
		"      providers: [{name: %s, api: openai, url: 'http://%s.%s.svc:8080/v1', allowHTTP: true}]\n"+
		"      routes: [{model: fake-responses, provider: %[1]s}]\n", callerKeyProvider, fakeUpstream, systemNS)
}

// expectCallerKey sends model calls with the provider key of a caller from the app of a version. The
// version twoModels can also use the route fake-responses-b, which does not accept such a key.
// It examines the key that the provider got, the refusals, the spend, and that no log and no
// table has a key. Each key is a random marker of this run.
func expectCallerKey(namespace, version, twoModels, appURL, token string) {
	var markers []string
	marker := func(word string) string {
		m := "marker-" + word + "-" + rand.Text()
		markers = append(markers, m)
		return m
	}
	// call makes one model call from the app and gives back the status and the text of the call.
	callFrom := func(version, header, model string) string {
		req, err := http.NewRequest(http.MethodGet, strings.TrimSuffix(appURL, "/")+"/model?token", nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set(corev1beta1.AppVersionHeader, version)
		req.Header.Set("Authorization", "Bearer "+token)
		for name, v := range map[string]string{"X-Test-Caller-Key": header, "X-Test-Model": model} {
			if v != "" {
				req.Header.Set(name, v)
			}
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return err.Error()
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	call := func(header string) string { return callFrom(version, header, "") }
	// provider gives the SHA-256 of the key that the provider got last.
	provider := func() string {
		out, err := exec.Command("kubectl", "get", "--raw",
			fmt.Sprintf("/api/v1/namespaces/%s/services/%s:8080/proxy/", systemNS, fakeUpstream)).Output()
		Expect(err).NotTo(HaveOccurred())
		var got struct {
			LastKey string `json:"lastKey"`
		}
		Expect(json.Unmarshal(out, &got)).To(Succeed())
		return got.LastKey
	}
	hash := func(key string) string {
		sum := sha256.Sum256([]byte(key))
		return hex.EncodeToString(sum[:])
	}
	av := &corev1beta1.AppVersion{}
	Expect(k8s.Get(ctx, client.ObjectKey{Namespace: namespace, Name: version}, av)).To(Succeed())

	By("making a model call with the key of a caller")
	first := marker("first")
	Eventually(func() string { return call(callerKeyProvider + " " + first) }, 2*time.Minute, 2*time.Second).
		Should(HavePrefix("200 "), "The model call with the key of a caller did not work.")
	Expect(provider()).To(Equal(hash(first)), "The provider did not get the key of the caller.")

	By("making a model call with the key of the operator")
	Eventually(func() string { return call("") }, time.Minute, time.Second).Should(Equal("200"))
	operator := provider()
	Expect(operator).NotTo(Equal(hash(first)), "The gateway used the key of a caller for a second call.")

	By("refusing a header with no provider, a different provider and a route that is not in the list")
	key := marker("no-provider")
	Expect(call(key)).To(HavePrefix("403 " + egress.ReasonCallerKeyInvalid))
	Expect(call("other " + marker("other-provider"))).To(
		And(HavePrefix("403"), ContainSubstring("CallerKeyProviderMismatch")))
	Expect(callFrom(twoModels, callerKeyProvider+" "+marker("other-route"), "fake-responses-b")).To(
		And(HavePrefix("403"), ContainSubstring("CallerKeyNotAllowed")))

	By("refusing a call that names the model entry for the key of a caller")
	Expect(callFrom(version, "", "caller/fake-responses")).To(HavePrefix("403"))
	Expect(callFrom(version, callerKeyProvider+" "+marker("entry"), "caller/fake-responses")).To(HavePrefix("403"))
	Expect(provider()).To(Equal(operator), "The provider got a call that is refused.")

	By("hiding the error text of the provider, and keeping the route for the other callers")
	for range 4 {
		bad := marker("refused")
		out := call(callerKeyProvider + " " + bad)
		Expect(out).To(And(HavePrefix("400"), ContainSubstring(callerkey.ReasonProviderRefused)))
		Expect(out).NotTo(Or(ContainSubstring(bad), ContainSubstring("Incorrect")))
		Expect(provider()).To(Equal(hash(bad)))
	}
	last := marker("last")
	Expect(call(callerKeyProvider+" "+last)).To(HavePrefix("200 "), "A bad key stopped the route.")
	Expect(provider()).To(Equal(hash(last)))

	By("reading the spend records: the key source, and no spend for the key of a caller")
	type record struct {
		ModelGroup string  `json:"model_group"`
		Spend      float64 `json:"spend"`
	}
	Eventually(func(g Gomega) {
		var logs []record
		g.Expect(json.Unmarshal(spendLogs(g, av.Status.KeyHash), &logs)).To(Succeed())
		callers, operators := 0, 0
		for _, l := range logs {
			if l.ModelGroup == "caller/fake-responses" {
				callers++
				g.Expect(l.Spend).To(BeZero(), "A call with the key of a caller has a spend.")
			} else if l.Spend > 0 {
				operators++
			}
		}
		g.Expect(callers).To(BeNumerically(">=", 2), "The records do not have the calls with the key of a caller.")
		g.Expect(operators).To(BeNumerically(">=", 1), "The records do not have a spend for the key of the operator.")
	}, 2*time.Minute, 2*time.Second).Should(Succeed())

	By("finding no key in a log, a span or a table of the gateway")
	var all strings.Builder
	for _, ns := range []string{systemNS, systemNS + "-checks", namespace} {
		pods := &corev1.PodList{}
		Expect(k8s.List(ctx, pods, client.InNamespace(ns))).To(Succeed())
		for _, p := range pods.Items {
			out, err := exec.Command("kubectl", "-n", ns, "logs", p.Name, "--all-containers", "--tail=-1").Output()
			if p.Status.Phase == corev1.PodRunning {
				Expect(err).NotTo(HaveOccurred(), "The log of %s is not readable.", p.Name)
			}
			all.Write(out)
		}
	}
	spans := strings.Count(all.String(), `"keySource":"caller","keyProvider":"`+callerKeyProvider+`"`)
	Expect(spans).To(BeNumerically(">=", 6), "The egress spans do not have the key source.")
	dump, err := utils.Run(exec.Command("kubectl", "-n", systemNS, "exec", "deployment/"+release+"-postgres", "--",
		"pg_dump", "-U", "litellm", "--data-only", "--column-inserts", "litellm"))
	Expect(err).NotTo(HaveOccurred())
	Expect(dump).To(ContainSubstring("caller/fake-responses"), "The dump does not have the spend records.")
	all.WriteString(dump)
	for _, m := range markers {
		Expect(strings.Contains(all.String(), m)).To(BeFalse(), "A record has the key of a caller.")
		Expect(strings.Contains(all.String(), hash(m))).To(BeFalse(), "A record has the hash of a key.")
	}
}
