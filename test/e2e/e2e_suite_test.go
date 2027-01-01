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
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/test/utils"
)

const (
	// systemNS has the controller and the bundled gateway.
	systemNS = "koodam-system"
	// runNS has the test Agents.
	runNS = "koodam-e2e"
	// release is the Helm release name. The chart names the LiteLLM Service "<release>-litellm".
	release = "koodam"
	// gatewayPort is the local port that forwards to the bundled LiteLLM Service.
	gatewayPort = "14000"
	// callTimeout is the limit for each network call of the test.
	callTimeout = 10 * time.Second
	// fakeUpstream is the name of the fake upstream model. testdata/values-e2e.yaml has its URL.
	fakeUpstream = "fake-upstream"
	// pythonImage runs testdata/fake_responses.py.
	pythonImage = "docker.io/library/python:3.13-alpine"
	// cloudLabel is on the specs of the public cloud test. The external mode runs only these specs.
	cloudLabel = "cloud"
	// releaseChart is the default chart of the external mode.
	releaseChart = "oci://ghcr.io/mohanraj00/charts/koodam"
	// The release images of the external mode. E2E_IMAGE_TAG gives the tag.
	releaseManagerRepo   = "ghcr.io/mohanraj00/koodam"
	releaseWorkspaceRepo = "ghcr.io/mohanraj00/koodam-workspace"
)

var (
	// managerImage is the manager image that the suite builds and loads into kind.
	managerImage = "example.com/koodam:v0.0.1"
	// workspaceImage is the workspace image that the suite builds from images/workspace.
	workspaceImage = "example.com/koodam-workspace:v0.0.1"
	ctx            = context.Background()
	restCfg        *rest.Config
	k8s            client.Client
	clientset      *kubernetes.Clientset
	// masterKey is the gateway master key. The suite makes it and never prints it.
	masterKey   string
	gatewayURL  = "http://127.0.0.1:" + gatewayPort
	portForward *exec.Cmd
	httpClient  = &http.Client{Timeout: callTimeout}

	// external is true if E2E_EXTERNAL is 1. Then the suite uses a cluster that exists, with the
	// release chart and the release images. docs/cloud-test.md has the steps.
	external = os.Getenv("E2E_EXTERNAL") == "1"
	// chart is the chart that helm installs. bundledValues is the values-bundled.yaml of that chart.
	chart         = "charts/koodam"
	bundledValues = "charts/koodam/values-bundled.yaml"
	// clusterChecked is true when the suite can change the cluster. In the external mode, the
	// context guard and the Agent check set it. AfterSuite changes the cluster only if it is true.
	clusterChecked = !external
	// runID is the value of utils.RunLabel on each Agent that this run makes.
	runID string
)

// TestE2E installs the chart with the bundled gateway and runs the e2e specs. The default mode
// uses kind. The external mode (E2E_EXTERNAL=1) uses a cluster that exists.
func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	_, _ = fmt.Fprintf(GinkgoWriter, "Starting koodam e2e test suite\n")
	RunSpecs(t, "e2e suite")
}

var _ = BeforeSuite(func() {
	var err error
	runID, err = utils.NewRunID()
	Expect(err).NotTo(HaveOccurred())
	if external {
		useExternalCluster()
	} else {
		By("building the manager image")
		_, err = utils.Run(exec.Command("make", "docker-build", "IMG="+managerImage))
		Expect(err).NotTo(HaveOccurred(), "Failed to build the manager image")

		By("loading the manager image on kind")
		Expect(utils.LoadImageToKindClusterWithName(managerImage)).To(Succeed())

		By("building the workspace image and loading it on kind")
		_, err = utils.Run(exec.Command("make", "docker-build-workspace", "WORKSPACE_IMG="+workspaceImage))
		Expect(err).NotTo(HaveOccurred(), "Failed to build the workspace image")
		Expect(utils.LoadImageToKindClusterWithName(workspaceImage)).To(Succeed())
	}

	restCfg, err = ctrl.GetConfig()
	Expect(err).NotTo(HaveOccurred())
	restCfg.Timeout = callTimeout
	scheme := runtime.NewScheme()
	Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
	Expect(corev1beta1.AddToScheme(scheme)).To(Succeed())
	k8s, err = client.New(restCfg, client.Options{Scheme: scheme})
	Expect(err).NotTo(HaveOccurred())
	clientset, err = kubernetes.NewForConfig(restCfg)
	Expect(err).NotTo(HaveOccurred())
	if external {
		checkNoAgents()
		clusterChecked = true
	}

	By("making the namespaces")
	for _, ns := range []string{systemNS, runNS} {
		err := k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
	}

	By("making the master key Secret with a random key")
	b := make([]byte, 24)
	_, err = rand.Read(b)
	Expect(err).NotTo(HaveOccurred())
	masterKey = "sk-" + hex.EncodeToString(b)
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "koodam-gateway", Namespace: systemNS}}
	Expect(client.IgnoreNotFound(k8s.Delete(ctx, s))).To(Succeed())
	s.StringData = map[string]string{"master-key": masterKey}
	Expect(k8s.Create(ctx, s)).To(Succeed(), "Failed to make the master key Secret")

	By("making the fake upstream model for the Codex calls")
	makeFakeUpstream()

	By("installing the chart with the bundled gateway")
	installChart()

	forwardGateway()
})

// forwardGateway forwards gatewayURL to the bundled gateway. Use it again after a chart change that
// starts the gateway pod again, because a port-forward stays on its first pod.
func forwardGateway() {
	By("forwarding a local port to the bundled gateway")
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
	}, 2*time.Minute, time.Second).Should(Equal(http.StatusOK))
}

// useExternalCluster stops the suite if the current kube context is not E2E_CONTEXT, or if the
// label filter is not "cloud". It makes no change to the cluster. Then it pulls the release chart
// and selects the release images. It does not build an image and does not use kind.
func useExternalCluster() {
	By("checking the kube context of the external cluster")
	want := os.Getenv("E2E_CONTEXT")
	Expect(want).NotTo(BeEmpty(), "Set E2E_CONTEXT to the kube context of the test cluster.")
	out, err := utils.Run(exec.Command("kubectl", "config", "current-context"))
	Expect(err).NotTo(HaveOccurred())
	Expect(strings.TrimSpace(out)).To(Equal(want),
		"The current kube context is not E2E_CONTEXT. The suite made no change to the cluster.")
	// The other specs need kind, or images that the suite builds.
	Expect(GinkgoLabelFilter()).To(Equal(cloudLabel),
		"The external mode runs only the cloud specs. Add -ginkgo.label-filter=cloud.")

	version := os.Getenv("E2E_CHART_VERSION")
	Expect(version).NotTo(BeEmpty(), "Set E2E_CHART_VERSION to the release chart version.")
	tag := os.Getenv("E2E_IMAGE_TAG")
	if tag == "" {
		tag = version
	}
	ref := os.Getenv("E2E_CHART")
	if ref == "" {
		ref = releaseChart
	}
	managerImage = releaseManagerRepo + ":" + tag
	workspaceImage = releaseWorkspaceRepo + ":" + tag

	By("pulling the release chart " + ref + " " + version)
	dir, err := os.MkdirTemp("", "koodam-e2e-chart-")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(os.RemoveAll, dir)
	_, err = utils.Run(exec.Command("helm", "pull", ref, "--version", version, "--untar", "--untardir", dir))
	Expect(err).NotTo(HaveOccurred(), "Failed to pull the release chart")
	chart = filepath.Join(dir, "koodam")
	bundledValues = filepath.Join(chart, "values-bundled.yaml")
}

// checkNoAgents stops the suite if runNS has Agents before the first spec. It makes no change to
// the cluster. The suite deletes only the Agents of its own run, so an Agent of an earlier run or
// of a person stays, and a spec can fail on a name that exists.
func checkNoAgents() {
	By("checking that " + runNS + " has no Agents")
	list := &corev1beta1.AgentList{}
	err := k8s.List(ctx, list, client.InNamespace(runNS))
	if meta.IsNoMatchError(err) {
		// The cluster has no Agent CRD yet, thus it has no Agents.
		return
	}
	Expect(err).NotTo(HaveOccurred())
	names := make([]string, 0, len(list.Items))
	for _, a := range list.Items {
		names = append(names, a.Name)
	}
	Expect(utils.CheckNoAgents(runNS, names)).To(Succeed(), "The suite made no change to the cluster.")
}

// deleteRunAgents deletes the Agents in runNS that have the run ID of this run, and waits until
// they are gone. It deletes no other object. The controller removes the finalizer of each Agent,
// so the caller must call it before the chart uninstall.
func deleteRunAgents() error {
	list := &corev1beta1.AgentList{}
	if err := k8s.List(ctx, list, client.InNamespace(runNS),
		client.MatchingLabels{utils.RunLabel: runID}); err != nil {
		return err
	}
	all := make([]*corev1beta1.Agent, 0, len(list.Items))
	for i := range list.Items {
		all = append(all, &list.Items[i])
	}
	owned := utils.OwnedBy(all, runID)
	for _, a := range owned {
		uid := a.UID
		if err := k8s.Delete(ctx, a, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	deadline := time.Now().Add(5 * time.Minute)
	for _, a := range owned {
		for {
			err := k8s.Get(ctx, client.ObjectKeyFromObject(a), &corev1beta1.Agent{})
			if apierrors.IsNotFound(err) {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the Agent %s/%s is not gone after 5 minutes: %v", runNS, a.Name, err)
			}
			time.Sleep(time.Second)
		}
	}
	return nil
}

// installChart installs or upgrades the chart with the values of the suite and the extra helm
// arguments. With no extra argument, it gives the chart of the suite again.
func installChart(extra ...string) {
	i := strings.LastIndex(managerImage, ":")
	j := strings.LastIndex(workspaceImage, ":")
	args := []string{"upgrade", "--install", release, chart,
		"-n", systemNS, "-f", bundledValues,
		"-f", "test/e2e/testdata/values-e2e.yaml",
		"--set", "image.repository=" + managerImage[:i], "--set", "image.tag=" + managerImage[i+1:],
		"--set", "metrics.enabled=true", "--set", "jobTTLSeconds=" + strconv.Itoa(jobTTL),
		"--wait", "--timeout", "10m"}
	if external {
		// The release chart gives the default Workspace image. Keep it on the same release.
		args = append(args, "--set", "workspace.image.repository="+workspaceImage[:j],
			"--set", "workspace.image.tag="+workspaceImage[j+1:])
	} else {
		// The App parts are in the one install of the suite. They need no site input. No cloud
		// spec uses them.
		args = append(args, "--set", "apps.enabled=true")
	}
	args = append(args, extra...)
	// An install with no claim check deletes the namespace of the check pods. Helm cannot make the
	// namespace again until that delete is complete.
	checks := "ns/" + systemNS + "-checks"
	if phase, _ := exec.Command("kubectl", "get", checks, "--ignore-not-found", "-o",
		"jsonpath={.status.phase}").Output(); string(phase) == "Terminating" {
		_, err := utils.Run(exec.Command("kubectl", "wait", "--for=delete", checks, "--timeout", "3m"))
		Expect(err).NotTo(HaveOccurred(), "The namespace of the check pods did not go.")
	}
	out, err := utils.Run(exec.Command("helm", args...))
	Expect(err).NotTo(HaveOccurred(), "Failed to install the chart: "+out)
}

// makeFakeUpstream runs testdata/fake_responses.py in systemNS behind the Service fakeUpstream.
func makeFakeUpstream() {
	dir, err := utils.GetProjectDir()
	Expect(err).NotTo(HaveOccurred())
	src, err := os.ReadFile(filepath.Join(dir, "test", "e2e", "testdata", "fake_responses.py"))
	Expect(err).NotTo(HaveOccurred())
	labels := map[string]string{"app": fakeUpstream}
	om := metav1.ObjectMeta{Name: fakeUpstream, Namespace: systemNS, Labels: labels}
	objs := []client.Object{
		&corev1.ConfigMap{ObjectMeta: om, Data: map[string]string{"fake.py": string(src)}},
		&appsv1.Deployment{ObjectMeta: om, Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "fake", Image: pythonImage, Command: []string{"python", "-u", "/app/fake.py"},
					Ports: []corev1.ContainerPort{{ContainerPort: 8080}},
					ReadinessProbe: &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{Path: "/", Port: intstr.FromInt32(8080)}}},
					VolumeMounts: []corev1.VolumeMount{{Name: "app", MountPath: "/app"}},
				}},
				Volumes: []corev1.Volume{{Name: "app", VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{
						Name: fakeUpstream}}}}},
			}},
		}},
		&corev1.Service{ObjectMeta: om, Spec: corev1.ServiceSpec{Selector: labels,
			Ports: []corev1.ServicePort{{Port: 8080, TargetPort: intstr.FromInt32(8080)}}}},
	}
	for _, o := range objs {
		Expect(client.IgnoreAlreadyExists(k8s.Create(ctx, o))).To(Succeed())
	}
	_, err = utils.Run(exec.Command("kubectl", "-n", systemNS, "rollout", "status",
		"deployment/"+fakeUpstream, "--timeout", "5m"))
	Expect(err).NotTo(HaveOccurred(), "The fake upstream did not start.")
}

// forward starts "kubectl port-forward" to the Service svc in systemNS. The caller stops it.
func forward(svc, ports string) *exec.Cmd {
	cmd := exec.Command("kubectl", "-n", systemNS, "port-forward", "svc/"+svc, ports)
	cmd.Stdout, cmd.Stderr = GinkgoWriter, GinkgoWriter
	Expect(cmd.Start()).To(Succeed())
	return cmd
}

var _ = AfterSuite(func() {
	if portForward != nil && portForward.Process != nil {
		_ = portForward.Process.Kill()
	}
	if !clusterChecked {
		By("not uninstalling the chart, because the context guard did not pass")
		return
	}
	// The external cluster stays after the run. The Agents of this run go, so that a second run
	// can make Agents with the same names. Each spec collected its evidence in its AfterEach.
	if external {
		By("deleting the Agents of this run from " + runNS)
		// The controller removes the finalizer of each Agent. If the delete fails, the chart
		// stays, so that the controller can complete the delete.
		Expect(deleteRunAgents()).To(Succeed(), "The chart stays. Delete the Agents with the label "+
			utils.RunLabel+"="+runID+" in "+runNS+", and then uninstall the chart.")
	}
	By("uninstalling the chart")
	_, _ = utils.Run(exec.Command("helm", "uninstall", release, "-n", systemNS))
})
