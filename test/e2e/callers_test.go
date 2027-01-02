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
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/internal/appclaim"
	"github.com/mohanraj00/koodam/test/utils"
)

// expectCallerLimits gives each caller of a tenant a maximum of one model call (#666). The gateway
// and then the claim check refuse the first caller, and the second caller continues. The App is
// in apps.protectedRecords, so no diagnostic record can have a caller label.
func expectCallerLimits(namespace, version, appURL string) {
	GinkgoHelper()
	const tenant, first, second = "callers-tenant", "marker-caller-first", "marker-caller-second"
	quota := &corev1beta1.TenantQuota{ObjectMeta: metav1.ObjectMeta{Name: "callers", Namespace: namespace},
		Spec: corev1beta1.TenantQuotaSpec{Tenant: tenant, Period: corev1beta1.TenantQuotaPeriodDay,
			Callers: &corev1beta1.TenantCallerLimits{Requests: new(int64(1))}}}
	Expect(k8s.Create(ctx, quota)).To(Succeed())
	DeferCleanup(func() {
		_ = k8s.Delete(ctx, quota)
		Eventually(func() error { return k8s.Get(ctx, client.ObjectKeyFromObject(quota), &corev1beta1.TenantQuota{}) },
			2*time.Minute, time.Second).ShouldNot(Succeed(), "The finalizer kept the TenantQuota.")
	})
	read := func() *corev1beta1.TenantQuota {
		q := &corev1beta1.TenantQuota{}
		Expect(k8s.Get(ctx, client.ObjectKeyFromObject(quota), q)).To(Succeed())
		return q
	}
	Eventually(func() []metav1.Condition { return read().Status.Conditions }, 2*time.Minute, time.Second).Should(
		WithTransform(func(c []metav1.Condition) bool { return meta.IsStatusConditionTrue(c, corev1beta1.TenantQuotaReady) },
			BeTrue()), "The TenantQuota is not Ready.")

	// call makes one request, and the App makes one model call. It gives back the status and the
	// reason of the claim check, and the answer of the App. The code of the App sends the first
	// caller in the header Koodam-Caller, and this must have no effect.
	call := func(caller string) (int, string) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(appURL, "/")+"/model?token", nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set(corev1beta1.AppVersionHeader, version)
		req.Header.Set("Authorization", "Bearer "+claimTokenFor(caller, tenant, ""))
		req.Header.Set("X-Test-Forged-Caller", first)
		resp, err := httpClient.Do(req)
		if err != nil {
			return 0, ""
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(resp.Header.Get(appclaim.ReasonHeader) + string(b))
	}
	answer := func(caller string) func() string {
		return func() string { _, text := call(caller); return text }
	}

	By("making the one model call of the first caller")
	Eventually(answer(first), 2*time.Minute, time.Second).Should(Equal("200"))
	By("waiting until the gateway refuses the next model call of the first caller")
	Eventually(answer(first), time.Minute, time.Second).Should(Or(HavePrefix("429"),
		HavePrefix(appclaim.ReasonCallerQuotaExceeded)))
	By("waiting until the claim check refuses the first caller")
	Eventually(answer(first), 4*time.Minute, 2*time.Second).Should(HavePrefix(appclaim.ReasonCallerQuotaExceeded))

	By("making a model call of the second caller")
	status, text := call(second)
	Expect(status).To(Equal(http.StatusOK))
	Expect(text).To(Equal("200"), "The limit of the first caller has an effect on the second caller.")
	Eventually(func() map[string]bool {
		got := map[string]bool{}
		for _, c := range read().Status.Callers {
			got[c.Caller] = c.Exceeded && c.Requests == 1
		}
		return got
	}, 2*time.Minute, 2*time.Second).Should(Equal(map[string]bool{first: true, second: true}))

	By("searching the diagnostic records for the callers")
	checks, _ := expectClaimCheck(systemNS, namespace, version)
	diagnostic := map[string][]string{
		"App ingress span":     {"-n", checks, "logs", "-l", "koodam.dev/claim-app-version=" + version, "--tail=-1"},
		"Egress span":          {"-n", systemNS, "logs", "-l", "app.kubernetes.io/component=egress-proxy", "--tail=-1"},
		"Gateway log":          {"-n", systemNS, "logs", "deployment/" + release + "-litellm", "--tail=-1"},
		"Gateway database log": {"-n", systemNS, "logs", "deployment/" + release + "-postgres", "--tail=-1"},
		"Manager log":          {"-n", systemNS, "logs", "-l", "control-plane=controller-manager", "--tail=-1"},
		"Events":               {"get", "events", "-A", "-o", "yaml"},
		"Tables of LiteLLM": {"-n", systemNS, "exec", "deployment/" + release + "-postgres", "--", "pg_dump", "-U", "litellm",
			"--data-only", "--inserts", "--schema=public", "litellm"},
	}
	for name, args := range diagnostic {
		out, err := utils.Stdout(exec.Command("kubectl", args...))
		Expect(err == nil && out != "").To(BeTrue(), name+" is not available.")
		Expect(strings.Contains(out, "marker-caller-first") || strings.Contains(out, "marker-caller-second")).To(
			BeFalse(), name+" has a caller label.")
	}

	By("setting a rate limit for each caller")
	Eventually(func() error {
		q := read()
		q.Spec.Callers = &corev1beta1.TenantCallerLimits{RateLimit: &corev1beta1.TenantRateLimit{
			RequestsPerSecond: resource.MustParse("10m"), Burst: new(int32(1))}}
		return k8s.Update(ctx, q)
	}, time.Minute, time.Second).Should(Succeed())
	Eventually(answer(second), 4*time.Minute, time.Second).Should(HavePrefix(appclaim.ReasonCallerRateLimited))
}
