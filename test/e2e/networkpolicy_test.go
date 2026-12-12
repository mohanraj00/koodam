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
	"bufio"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/mohanraj00/koodam/test/utils"
)

// This spec applies the chart policy to a probe pod with the Workspace label. It checks direct
// connections before and after it applies the policy. It also checks the policies of the gateway and
// of its database, which are always on. kindnet enforces NetworkPolicy.
var _ = Describe("Workspace NetworkPolicy", Ordered, Label("workspace"), func() {
	const npNS, sourceNS, probe = "koodam-e2e-np", "koodam-e2e-np-source", "probe"

	// reach is true if the probe in namespace ns opens a TCP connection to addr in 5 seconds.
	reach := func(ns, addr string) bool {
		_, err := utils.Run(exec.Command("kubectl", "exec", "-n", ns, probe, "-c", probe, "--",
			"timeout", "5", "bash", "-c", `exec 3<>"/dev/tcp/$1"`, "--", addr))
		return err == nil
	}
	// podAddr returns the IP and the port of the gateway pod with the component label c.
	podAddr := func(c, port string) string {
		pods := &corev1.PodList{}
		Expect(k8s.List(ctx, pods, client.InNamespace(systemNS),
			client.MatchingLabels{"app.kubernetes.io/component": c})).To(Succeed())
		Expect(pods.Items).NotTo(BeEmpty(), "There is no "+c+" pod.")
		return pods.Items[0].Status.PodIP + "/" + port
	}

	BeforeAll(func() {
		for _, name := range []string{npNS, sourceNS} {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
			Expect(k8s.Create(ctx, ns)).To(Succeed())
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8s.Delete(ctx, ns))).To(Succeed()) })
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: probe, Namespace: name},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: new(false),
					Containers: []corev1.Container{{Name: probe, Image: workspaceImage,
						ImagePullPolicy: corev1.PullIfNotPresent, Command: []string{"sleep", "infinity"}}},
				}}
			if name == npNS {
				pod.Labels = map[string]string{"koodam.dev/workspace": probe}
				pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
					Name: "listener", Image: pythonImage,
					Command: []string{"python", "-m", "http.server", "2222", "--directory", "/tmp"},
				})
			}
			Expect(k8s.Create(ctx, pod)).To(Succeed())
			_, err := utils.Run(exec.Command("kubectl", "wait", "-n", name, "pod/"+probe,
				"--for=condition=Ready", "--timeout=2m"))
			Expect(err).NotTo(HaveOccurred())
		}
	})

	It("lets a Workspace pod reach only DNS, the gateway and the public internet", func() {
		gw, db := podAddr("litellm", "4000"), podAddr("postgres", "5432")
		svcAddr := func(ns, name, port string) string {
			svc := &corev1.Service{}
			Expect(k8s.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, svc)).To(Succeed())
			return svc.Spec.ClusterIP + "/" + port
		}
		apiAddr, gwSvc := svcAddr("default", "kubernetes", "443"), svcAddr(systemNS, release+"-litellm", "4000")
		// public is a public address on a permitted port. dnsOut is a public DNS server.
		const public, dnsOut = "1.1.1.1/443", "1.1.1.1/53"
		target := &corev1.Pod{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: npNS, Name: probe}, target)).To(Succeed())
		sshAddr := target.Status.PodIP + "/2222"

		By("blocking the gateway and its database for a pod with no Koodam label, and the database for a Workspace pod")
		Expect(reach(sourceNS, public)).To(BeTrue(), "The probe with no label has no network.")
		for _, a := range []string{gw, gwSvc, db} {
			Expect(reach(sourceNS, a)).To(BeFalse(), "A pod with no Koodam label can reach "+a+".")
		}
		Expect(reach(npNS, db)).To(BeFalse(), "A Workspace pod can reach the gateway database.")

		By("reaching each other target before the policy of the Workspace")
		for _, a := range []string{gw, gwSvc, apiAddr, public, dnsOut} {
			Expect(reach(npNS, a)).To(BeTrue(), "The probe cannot reach "+a+" with no policy.")
		}
		Eventually(func() bool { return reach(sourceNS, sshAddr) }, time.Minute, time.Second).Should(BeTrue(),
			"The probe in the other namespace cannot reach TCP port 2222 with no policy.")

		By("applying the chart policy to the namespace")
		out, err := utils.Run(exec.Command("helm", "template", release, "charts/koodam", "-n", systemNS,
			"-f", "charts/koodam/values-bundled.yaml", "-f", "test/e2e/testdata/values-e2e.yaml",
			"--set", "workspace.networkPolicy.namespaces={"+npNS+"}",
			"--show-only", "templates/workspace-networkpolicy.yaml"))
		Expect(err).NotTo(HaveOccurred(), out)
		file := filepath.Join(GinkgoT().TempDir(), "np.yaml")
		Expect(os.WriteFile(file, []byte(out), 0o600)).To(Succeed())
		out, err = utils.Run(exec.Command("kubectl", "apply", "-f", file))
		Expect(err).NotTo(HaveOccurred(), out)

		By("blocking the API server and public DNS, and keeping the gateway, DNS and the internet")
		Eventually(func() bool { return reach(npNS, apiAddr) }, time.Minute, 2*time.Second).Should(BeFalse(),
			"The policy does not block the API server.")
		Expect(reach(npNS, db)).To(BeFalse(), "The policies do not block the gateway database.")
		Expect(reach(npNS, dnsOut)).To(BeFalse(), "The policy does not block a public DNS server.")
		Expect(reach(npNS, gw)).To(BeTrue(), "The policy blocks the gateway.")
		Expect(reach(npNS, gwSvc)).To(BeTrue(), "The policy blocks the gateway Service.")
		Expect(reach(npNS, public)).To(BeTrue(), "The policy blocks the public internet.")
		out, err = utils.Run(exec.Command("kubectl", "exec", "-n", npNS, probe, "-c", probe, "--",
			"getent", "hosts", "kubernetes.default.svc.cluster.local"))
		Expect(err).NotTo(HaveOccurred(), "The policy blocks DNS: "+out)

		By("blocking TCP port 2222 from a pod in another namespace")
		Eventually(func() bool { return reach(sourceNS, sshAddr) }, time.Minute, 2*time.Second).Should(BeFalse(),
			"The policy permits a pod in another namespace to reach TCP port 2222.")

		By("reaching TCP port 2222 through the port-forward API")
		forwardCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		cmd := exec.CommandContext(forwardCtx, "kubectl", "-n", npNS, "port-forward",
			"--address", "127.0.0.1", "pod/"+probe, ":2222")
		cmd.Stderr = GinkgoWriter
		stdout, err := cmd.StdoutPipe()
		Expect(err).NotTo(HaveOccurred())
		Expect(cmd.Start()).To(Succeed())
		defer func() {
			cancel()
			_ = cmd.Wait()
		}()

		var port uint16
		_, err = fmt.Fscanf(bufio.NewReader(stdout), "Forwarding from 127.0.0.1:%d -> 2222\n", &port)
		Expect(err).NotTo(HaveOccurred(), "The port-forward does not open a local port.")
		resp, err := httpClient.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
		Expect(err).NotTo(HaveOccurred(), "The listener does not answer through the port-forward.")
		defer resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
	})
})
