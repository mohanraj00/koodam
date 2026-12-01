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
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/test/utils"
)

const (
	// wsLabel is on each object that the controller makes for a Workspace.
	wsLabel = "koodam.dev/workspace"
	// wsProfile binds wsNS. No Profile binds freeNS.
	wsProfile = "koodam-e2e-dev"
	wsNS      = "koodam-e2e-ws"
	freeNS    = "koodam-e2e-ws-unbound"
	wsName    = "dev"
	// wsKeyField is the field of the gateway key in the Secret <workspace>-gateway.
	wsKeyField = "ANTHROPIC_AUTH_TOKEN"
)

// The Workspace specs connect with ssh through the ProxyCommand that "koodam ssh setup" writes.
// The SSH client key is made at run time in a temporary HOME. The test never prints a key.
// Each Eventually gives its timeout. The specs do not change the defaults of the suite.
var _ = Describe("Workspaces", Ordered, Label("workspace"), func() {
	var (
		// home is the temporary HOME of koodam. It has .ssh with the client key and the host file.
		home   string
		koodam string
		env    []string
		ws     *corev1beta1.Workspace
		marker string
	)

	// sshIn runs command in the Workspace with the files in dev/.ssh: the host entry of koodam
	// ssh setup, the known hosts and the client key. dev is the HOME of 1 developer. stdin is the
	// stdin of ssh. It returns stdout and stderr. OpenSSH expands ~ with the passwd home, not
	// HOME, so the options give the paths. The ssh agent gives no key.
	sshIn := func(dev, command string, stdin io.Reader) (string, string, error) {
		c, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		dir := filepath.Join(dev, ".ssh")
		cmd := exec.CommandContext(c, "ssh", "-F", filepath.Join(dir, "config.d", "koodam"),
			"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=30",
			"-o", "IdentityAgent=none",
			"-o", "UserKnownHostsFile="+filepath.Join(dir, "koodam_known_hosts"),
			"-o", "IdentityFile="+filepath.Join(dir, "koodam_ed25519"),
			"koodam-"+wsName+"."+wsNS, command)
		var out, errOut bytes.Buffer
		// For a duplicate key in Env, exec uses the last value.
		cmd.Env, cmd.Stdout, cmd.Stderr = append(env[:len(env):len(env)], "HOME="+dev), &out, io.MultiWriter(GinkgoWriter, &errOut)
		cmd.Stdin = stdin
		cmd.WaitDelay = 5 * time.Second
		_, _ = fmt.Fprintf(GinkgoWriter, "ssh: %q\n", command)
		err := cmd.Run()
		return out.String(), errOut.String(), err
	}
	sshFrom := func(dev, command string) (string, string, error) { return sshIn(dev, command, nil) }
	// ssh runs command in the Workspace as the first developer. It returns stdout.
	ssh := func(command string) (string, error) {
		out, _, err := sshFrom(home, command)
		return out, err
	}

	BeforeAll(func() {
		var err error
		home, err = os.MkdirTemp("", "koodam-e2e-home-")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(os.RemoveAll, home)
		kubeconfig := os.Getenv("KUBECONFIG")
		if kubeconfig == "" {
			h, err := os.UserHomeDir()
			Expect(err).NotTo(HaveOccurred())
			kubeconfig = filepath.Join(h, ".kube", "config")
		}
		env = append(os.Environ(), "HOME="+home, "KUBECONFIG="+kubeconfig)

		By("building the koodam CLI")
		// koodam ssh setup writes the absolute path of this program in the ProxyCommand.
		koodam = filepath.Join(home, "bin", "koodam")
		Expect(os.MkdirAll(filepath.Dir(koodam), 0o700)).To(Succeed())
		_, err = utils.Run(exec.Command("go", "build", "-o", koodam, "./cmd/koodam"))
		Expect(err).NotTo(HaveOccurred())

		By("making the SSH client key in the temporary HOME")
		Expect(os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)).To(Succeed())
		key := filepath.Join(home, ".ssh", "koodam_ed25519")
		_, err = utils.Run(exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "koodam-e2e", "-f", key))
		Expect(err).NotTo(HaveOccurred())
		pub, err := os.ReadFile(key + ".pub")
		Expect(err).NotTo(HaveOccurred())

		By("making a Profile that binds " + wsNS + ", and the namespace " + freeNS + " with no Profile")
		// Register the cleanup before the first object, so that a failure in BeforeAll leaks nothing.
		DeferCleanup(cleanWorkspaces)
		objs := []client.Object{
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: wsNS,
				Labels: map[string]string{corev1beta1.ProfileLabel: wsProfile}}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: freeNS}},
			&corev1beta1.Profile{ObjectMeta: metav1.ObjectMeta{Name: wsProfile},
				Spec: corev1beta1.ProfileSpec{Namespaces: []string{wsNS}}},
		}
		for _, o := range objs {
			Expect(client.IgnoreAlreadyExists(k8s.Create(ctx, o))).To(Succeed())
		}
		ws = &corev1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: wsName, Namespace: wsNS},
			Spec: corev1beta1.WorkspaceSpec{
				SSHPublicKeys: []string{strings.TrimSpace(string(pub))},
				Image:         workspaceImage, Storage: resource.MustParse("1Gi"),
				Gateway:   &corev1beta1.WorkspaceGateway{Model: mockModel, BudgetPerDay: resource.MustParse("1")},
				Harnesses: []corev1beta1.HarnessSpec{{Name: "claude-code"}, {Name: "codex"}},
			}}
		b := make([]byte, 8)
		_, err = rand.Read(b)
		Expect(err).NotTo(HaveOccurred())
		marker = "koodam-e2e-" + hex.EncodeToString(b)

		By("storing a synthetic Codex login before the Workspace starts")
		cmd := exec.Command(koodam, "-n", wsNS, "login", "codex", "--stdin")
		cmd.Env = env
		login := rand.Text()
		cmd.Stdin = strings.NewReader(fmt.Sprintf(`{"tokens":{"id_token":%q,"access_token":%q,"refresh_token":%q}}`,
			login, login, login))
		Expect(cmd.Run()).To(Succeed(), "Cannot store the synthetic Codex login.")
	})

	AfterEach(func() { dumpWorkspaces() })

	It("keeps the tmux session after an SSH disconnect", Label(cloudLabel), func() {
		By("making the Workspace with the SSH public key")
		Expect(k8s.Create(ctx, ws)).To(Succeed())
		waitPhase(ws, corev1beta1.WorkspaceRunning)

		By("running koodam ssh setup in the temporary HOME")
		cmd := exec.Command(koodam, "-n", wsNS, "ssh", "setup", wsName, "--yes")
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		Expect(string(out)).To(ContainSubstring("SSH is configured"))
		Expect(k8s.Get(ctx, client.ObjectKeyFromObject(ws), ws)).To(Succeed())
		Expect(ws.Spec.SSHPublicKeys).To(HaveLen(1), "koodam ssh setup added the key a second time.")
		entry, err := os.ReadFile(filepath.Join(home, ".ssh", "config.d", "koodam"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(entry)).To(ContainSubstring("tunnel " + wsNS + "/" + wsName))

		By("connecting through koodam tunnel and running a command in tmux")
		Eventually(func() error { _, err := ssh("true"); return err }, 2*time.Minute, 5*time.Second).Should(Succeed())
		By("checking the login copy before an SSH login shell runs")
		_, err = ssh(`test -f ~/.codex/auth.json && cmp -s /etc/koodam/login/codex ~/.codex/auth.json && ` +
			`test "$(stat -c %a ~/.codex)" = 700 && test "$(stat -c %a ~/.codex/auth.json)" = 600`)
		Expect(err).NotTo(HaveOccurred(), "The Workspace did not get a private, writable Codex login.")
		By("finding the checked harnesses of spec.harnesses with no login shell")
		bins, err := ssh(`command -v claude codex && readlink -e /usr/local/bin/claude /usr/local/bin/codex && ` +
			`claude --version && codex --version`)
		Expect(err).NotTo(HaveOccurred(), bins)
		Expect(bins).To(HavePrefix("/usr/local/bin/claude\n/usr/local/bin/codex\n/koodam/bin/claude\n/koodam/bin/codex\n"),
			"The harnesses are not in /koodam/bin.")
		_, err = ssh("tmux new-session -d -s e2e && tmux send-keys -t e2e 'echo " + marker +
			" | tee ~/e2e-marker' Enter")
		Expect(err).NotTo(HaveOccurred())

		By("connecting again and reading the same tmux session")
		Eventually(func(g Gomega) {
			out, err := ssh("tmux capture-pane -p -t e2e")
			g.Expect(err).NotTo(HaveOccurred())
			lines := strings.Split(out, "\n")
			for i := range lines {
				lines[i] = strings.TrimSpace(lines[i])
			}
			// The echo output is a line with only the marker. The command line has more text.
			g.Expect(lines).To(ContainElement(marker))
		}, 2*time.Minute, 2*time.Second).Should(Succeed(), "The tmux session e2e does not have the output.")
	})

	// The second developer has the host entry and the host keys of the Workspace, but a key that
	// is not in spec.sshPublicKeys. The spec does not run koodam ssh setup for that developer,
	// because setup adds the key to the Workspace. It uses the Workspace of the spec above.
	It("refuses the SSH key of a second developer and still accepts the first developer", Label(cloudLabel), func() {
		waitPhase(ws, corev1beta1.WorkspaceRunning)
		entry, err := os.ReadFile(filepath.Join(home, ".ssh", "config.d", "koodam"))
		Expect(err).NotTo(HaveOccurred(), "koodam ssh setup did not run for the first developer.")
		known, err := os.ReadFile(filepath.Join(home, ".ssh", "koodam_known_hosts"))
		Expect(err).NotTo(HaveOccurred())

		By("making a second HOME with a second SSH key and the same host entry")
		second, err := os.MkdirTemp("", "koodam-e2e-home2-")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(os.RemoveAll, second)
		dir := filepath.Join(second, ".ssh")
		Expect(os.MkdirAll(filepath.Join(dir, "config.d"), 0o700)).To(Succeed())
		key := filepath.Join(dir, "koodam_ed25519")
		_, err = utils.Run(exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "koodam-e2e-second", "-f", key))
		Expect(err).NotTo(HaveOccurred())
		// The entry names the key with ~, and OpenSSH reads each IdentityFile. Thus the copy
		// names only the second key.
		const idLine = "IdentityFile ~/.ssh/koodam_ed25519"
		Expect(string(entry)).To(ContainSubstring(idLine))
		Expect(os.WriteFile(filepath.Join(dir, "config.d", "koodam"),
			[]byte(strings.ReplaceAll(string(entry), idLine, "IdentityFile "+key)), 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "koodam_known_hosts"), known, 0o600)).To(Succeed())

		By("connecting through koodam tunnel with the second key")
		// sshd sends this refusal only after the version exchange, the key exchange and the
		// host key check. Thus the tunnel was open, and the key check refused the key. A network
		// failure has the same exit code, so the spec tries again until it sees the refusal.
		Eventually(func(g Gomega) {
			_, stderr, err := sshFrom(second, "true")
			if err == nil {
				StopTrying("The Workspace accepted the key of the second developer.").Now()
			}
			var exit *exec.ExitError
			g.Expect(errors.As(err, &exit)).To(BeTrue(), "ssh did not run: %v", err)
			g.Expect(exit.ExitCode()).To(Equal(255))
			g.Expect(stderr).To(ContainSubstring("Permission denied (publickey)"))
		}, 2*time.Minute, 5*time.Second).Should(Succeed(), "sshd did not refuse the key of the second developer.")

		By("connecting again with the key of the first developer")
		_, err = ssh("true")
		Expect(err).NotTo(HaveOccurred(), "The first developer cannot connect after the refusal.")
		Expect(k8s.Get(ctx, client.ObjectKeyFromObject(ws), ws)).To(Succeed())
		Expect(ws.Spec.SSHPublicKeys).To(HaveLen(1), "The Workspace has a second key.")
	})

	// A kind cluster does not close the port-forward at a fast upload. Thus this spec does not
	// show that the limit prevents the drop. It shows that koodam ssh setup writes the limit,
	// that the tunnel with --max-upload-rate moves all the data, and that the limit controls the
	// rate. It uses the Workspace of the first spec.
	It("uploads data through koodam tunnel with an upload rate limit", func() {
		waitPhase(ws, corev1beta1.WorkspaceRunning)
		const (
			// rate is the value of the flag 512K: 512 KiB for each second.
			rate = 512 << 10
			size = 4 << 20
		)

		By("making a HOME with the key of the first developer")
		// The key is the same, so koodam ssh setup adds no key to the Workspace. The setup
		// changes only the files of this HOME. The other specs keep the entry with no limit.
		limited, err := os.MkdirTemp("", "koodam-e2e-home-rate-")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(os.RemoveAll, limited)
		to := filepath.Join(limited, ".ssh")
		Expect(os.MkdirAll(to, 0o700)).To(Succeed())
		for _, name := range []string{"koodam_ed25519", "koodam_ed25519.pub"} {
			b, err := os.ReadFile(filepath.Join(home, ".ssh", name))
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(to, name), b, 0o600)).To(Succeed())
		}

		By("running koodam ssh setup with --max-upload-rate in that HOME")
		cmd := exec.Command(koodam, "-n", wsNS, "ssh", "setup", wsName, "--yes", "--max-upload-rate", "512K")
		cmd.Env = append(env[:len(env):len(env)], "HOME="+limited)
		setupOut, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(setupOut))
		entry, err := os.ReadFile(filepath.Join(to, "config.d", "koodam"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(entry)).To(ContainSubstring(" tunnel --max-upload-rate 512K " + wsNS + "/" + wsName))
		Expect(k8s.Get(ctx, client.ObjectKeyFromObject(ws), ws)).To(Succeed())
		Expect(ws.Spec.SSHPublicKeys).To(HaveLen(1), "koodam ssh setup added the key a second time.")

		By("uploading 4 MiB through the tunnel and comparing the SHA-256 in the Workspace")
		data := make([]byte, size)
		_, err = rand.Read(data)
		Expect(err).NotTo(HaveOccurred())
		sum := sha256.Sum256(data)
		start := time.Now()
		out, _, err := sshIn(limited, "sha256sum", bytes.NewReader(data))
		took := time.Since(start)
		Expect(err).NotTo(HaveOccurred(), "The upload through the tunnel with the limit failed.")
		Expect(out).To(HavePrefix(hex.EncodeToString(sum[:])+" "), "The Workspace did not get the same data.")
		// At the limit, the data takes 8 seconds. The minimum is 6 seconds, so that the spec does
		// not depend on small changes of the time.
		Expect(took).To(BeNumerically(">=", time.Duration(size/rate-2)*time.Second),
			"The upload was faster than the limit permits.")
	})

	It("blocks the key at a suspend, stops the pod and keeps the PVC", func() {
		By("reading the gateway key while the Workspace is Running")
		Eventually(func() bool {
			_ = k8s.Get(ctx, client.ObjectKeyFromObject(ws), ws)
			return meta.IsStatusConditionTrue(ws.Status.Conditions, "GatewayKey")
		}, 2*time.Minute, time.Second).Should(BeTrue(), "The gateway key is not active.")
		hash := ws.Status.KeyHash
		s := &corev1.Secret{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: wsNS, Name: wsName + "-gateway"}, s)).To(Succeed())
		key := string(s.Data[wsKeyField])
		Expect(key != "").To(BeTrue(), "The gateway Secret has no key.")
		code, _ := modelCall(ctx, key)
		Expect(code).To(Equal(http.StatusOK), "The Workspace key did not work.")

		By("suspending the Workspace")
		setSuspend(ws, true)
		waitPhase(ws, corev1beta1.WorkspaceSuspended)
		Eventually(func() string {
			_ = k8s.Get(ctx, client.ObjectKeyFromObject(ws), ws)
			if c := meta.FindStatusCondition(ws.Status.Conditions, "GatewayKey"); c != nil {
				return c.Reason
			}
			return ""
		}, time.Minute, time.Second).Should(Equal("Revoked"))

		By("checking that the gateway refuses the key and has it blocked")
		Eventually(func(g Gomega) {
			code, errType := modelCall(ctx, key)
			g.Expect(code == http.StatusUnauthorized && errType == "auth_error").To(BeTrue(), fmt.Sprintf(
				"The gateway did not refuse the key: status %d, error type %q.", code, errType))
			g.Expect(keyInfo(hash).Blocked).To(BeTrue(), "The gateway did not block the key.")
		}, 30*time.Second, time.Second).Should(Succeed())

		By("checking that the pod stopped and the home PVC stays")
		Eventually(func(g Gomega) {
			sts := &appsv1.StatefulSet{}
			g.Expect(k8s.Get(ctx, client.ObjectKey{Namespace: wsNS, Name: wsName}, sts)).To(Succeed())
			g.Expect(sts.Spec.Replicas).NotTo(BeNil())
			g.Expect(*sts.Spec.Replicas).To(BeZero())
		}, time.Minute, time.Second).Should(Succeed(), "The StatefulSet does not have 0 replicas.")
		Eventually(func() int {
			pods := &corev1.PodList{}
			_ = k8s.List(ctx, pods, client.InNamespace(wsNS), client.MatchingLabels{wsLabel: wsName})
			return len(pods.Items)
		}, 2*time.Minute, time.Second).Should(BeZero(), "The Workspace pod did not stop.")
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: wsNS, Name: "home-" + wsName + "-0"}, pvc)).To(Succeed())
		Expect(pvc.DeletionTimestamp).To(BeNil(), "The home PVC is in deletion.")

		By("resuming the Workspace and reading the file from the first session")
		setSuspend(ws, false)
		waitPhase(ws, corev1beta1.WorkspaceRunning)
		Eventually(func(g Gomega) {
			out, err := ssh("cat ~/e2e-marker")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal(marker))
		}, 2*time.Minute, 5*time.Second).Should(Succeed(), "The home PVC did not keep the file.")
	})

	It("stops the Workspace for a Profile Hold and starts it with a new key after the release", func() {
		key, hash := holdKey(ws)

		By("holding the Profile " + wsProfile)
		h := makeHold("e2e-profile-stop", corev1beta1.HoldTarget{Kind: corev1beta1.HoldTargetProfile,
			Name: wsProfile})
		waitPhase(ws, corev1beta1.WorkspaceSuspended)
		Expect(meta.IsStatusConditionTrue(ws.Status.Conditions, corev1beta1.HoldHeld)).To(BeTrue(),
			"The Workspace has no true Held condition.")
		Expect(ws.Spec.Suspend).To(BeFalse(), "The Hold changed the spec of the Workspace.")

		By("checking that the gateway refuses the key and has it blocked")
		Eventually(func(g Gomega) {
			code, errType := modelCall(ctx, key)
			g.Expect(code == http.StatusUnauthorized && errType == "auth_error").To(BeTrue(), fmt.Sprintf(
				"The gateway did not refuse the key: status %d, error type %q.", code, errType))
			g.Expect(keyInfo(hash).Blocked).To(BeTrue(), "The gateway did not block the key.")
		}, 30*time.Second, time.Second).Should(Succeed())

		By("checking that the pod stopped and the home PVC stays")
		Eventually(func() int {
			pods := &corev1.PodList{}
			_ = k8s.List(ctx, pods, client.InNamespace(wsNS), client.MatchingLabels{wsLabel: wsName})
			return len(pods.Items)
		}, 2*time.Minute, time.Second).Should(BeZero(), "The Workspace pod did not stop.")
		pvc := &corev1.PersistentVolumeClaim{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: wsNS, Name: "home-" + wsName + "-0"}, pvc)).To(Succeed())
		Expect(pvc.DeletionTimestamp).To(BeNil(), "The home PVC is in deletion.")
		expectHeld(h)
		expectStopEvent(wsNS, wsName, h.Name)

		By("releasing the Hold and reading the file from the first session")
		releaseHold(h)
		waitPhase(ws, corev1beta1.WorkspaceRunning)
		_, next := holdKey(ws)
		Expect(next).NotTo(Equal(hash), "The Workspace got the blocked key again.")
		Eventually(func(g Gomega) {
			out, err := ssh("cat ~/e2e-marker")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(Equal(marker))
		}, 2*time.Minute, 5*time.Second).Should(Succeed(), "The home PVC did not keep the file.")
	})

	// The M1 exit test of v0.4 (#287): one Nookku test uses its own gateway key (#192).
	It("gives one Nookku test its own gateway key and revokes it after the TTL", func() {
		By("building the Workspace image with python3 and loading it on kind")
		// The nookku plugin needs python3 3.11 or later, and the default Workspace image has none.
		const pythonWorkspaceImage = "example.com/koodam-workspace-python:e2e"
		dir, err := utils.GetProjectDir()
		Expect(err).NotTo(HaveOccurred())
		out, err := utils.Run(exec.Command("docker", "build", "-t", pythonWorkspaceImage,
			"--build-arg", "BASE="+workspaceImage, filepath.Join(dir, "test", "e2e", "testdata", "workspace-python")))
		Expect(err).NotTo(HaveOccurred(), "Failed to build the Workspace image with python3: "+out)
		Expect(utils.LoadImageToKindClusterWithName(pythonWorkspaceImage)).To(Succeed())

		By("configuring the controller to install the Nookku files")
		// This digest is for the Nookku data image of Koodam v0.5.0.
		const nookkuImage = "ghcr.io/mohanraj00/koodam-nookku@sha256:be6c674c2699532e3d2b94a89a96b3ad7ea9b92ac0e694459987e1fe2e9d2a2e"
		DeferCleanup(func() { installChart() })
		installChart("--set", "nookku.image="+nookkuImage)

		By("permitting TestKeys and selecting the nookku plugin")
		Expect(k8s.Get(ctx, client.ObjectKeyFromObject(ws), ws)).To(Succeed())
		patch := client.MergeFrom(ws.DeepCopy())
		ws.Spec.Image = pythonWorkspaceImage
		ws.Spec.TestKeys = &corev1beta1.WorkspaceTestKeys{MaxBudget: resource.MustParse("1"),
			MaxTTL: metav1.Duration{Duration: 10 * time.Minute}}
		ws.Spec.Harnesses = []corev1beta1.HarnessSpec{{Name: "claude-code"},
			{Name: "codex", Plugins: []corev1beta1.HarnessPlugin{"nookku"}}}
		// The Workspace permits 2 models, so the TestKey can permit the 2 models (#295).
		models := []string{mockModel, "fake-responses-b"}
		ws.Spec.Gateway.Model, ws.Spec.Gateway.Models = "", models
		Expect(k8s.Patch(ctx, ws, patch)).To(Succeed())
		// Only the new pod has the marker. The old pod stays Running during the roll.
		Eventually(func() error { _, err := ssh("test -d /etc/koodam/nookku"); return err },
			5*time.Minute, 5*time.Second).Should(Succeed(), "The Workspace pod has no Nookku marker.")
		waitPhase(ws, corev1beta1.WorkspaceRunning)
		By("finding Nookku with and without a login shell")
		out, err = ssh("command -v nookku")
		Expect(err).NotTo(HaveOccurred(), "An SSH command cannot find Nookku.")
		Expect(strings.TrimSpace(out)).To(Equal("/usr/local/bin/nookku"))
		out, err = ssh("sh -lc 'command -v nookku'")
		Expect(err).NotTo(HaveOccurred(), "A login shell cannot find Nookku.")
		Expect(strings.TrimSpace(out)).To(Equal("/usr/local/bin/nookku"))

		out, err = ssh(`bash -lc 'test -d "$NOOKKU_TESTS_DIR" && printf %s "$NOOKKU_TESTS_DIR"'`)
		Expect(err).NotTo(HaveOccurred(), "A login shell has no Nookku test folder.")
		Expect(out).To(Equal("/home/dev/nookku-tests"))
		pod := &corev1.Pod{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: wsNS, Name: wsName + "-0"}, pod)).To(Succeed())
		Expect(pod.Status.InitContainerStatuses).To(ContainElement(And(
			HaveField("Name", "koodam-nookku-python"),
			HaveField("State.Terminated.ExitCode", BeZero()))), "The python3 check did not pass.")

		By("making a TestKey for one test")
		const testRunID = "e2e-nookku-1"
		Expect(k8s.Get(ctx, client.ObjectKeyFromObject(ws), ws)).To(Succeed())
		tk := &corev1beta1.TestKey{ObjectMeta: metav1.ObjectMeta{Name: "e2e-test", Namespace: wsNS},
			Spec: corev1beta1.TestKeySpec{
				WorkspaceRef: corev1beta1.TestKeyWorkspaceRef{Name: ws.Name, UID: ws.UID},
				TestRunID:    testRunID, Budget: resource.MustParse("0.5"),
				TTL: metav1.Duration{Duration: 3 * time.Minute}, Models: models}}
		Expect(k8s.Create(ctx, tk)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, client.ObjectKeyFromObject(tk), tk)).To(Succeed())
			c := meta.FindStatusCondition(tk.Status.Conditions, "Active")
			g.Expect(c).NotTo(BeNil())
			g.Expect(c.Reason).To(Equal("Issued"), c.Message)
		}, time.Minute, time.Second).Should(Succeed(), "The TestKey is not issued.")
		hash := tk.Status.KeyHash
		Expect(keyInfo(hash).Metadata).To(HaveKeyWithValue("koodam_test_id", testRunID),
			"The gateway key does not name the test.")
		Expect(keyInfo(hash).Models).To(ConsistOf(models), "The gateway key does not permit the 2 models.")

		By("calling the gateway from the pod with the key of the test")
		// The Workspace image has no curl, so the login shell of dev (bash) uses /dev/tcp. The key
		// goes only into the request, and the output is only the status line.
		call := `d=/etc/koodam/test-gateway; test -r "$d/key" || exit 3; u=$(cat "$d/base-url"); ` +
			`case $u in http://*) ;; *) exit 4 ;; esac; hp=${u#http://}; hp=${hp%%/*}; ` +
			`b='{"model":"'"$(cat "$d/model")"'","messages":[{"role":"user","content":"probe"}]}'; ` +
			`case $hp in *:*) h=${hp%:*} p=${hp##*:} ;; *) h=$hp p=80 ;; esac; ` +
			`exec 3<>"/dev/tcp/$h/$p" || exit 5; ` +
			`printf 'POST /v1/chat/completions HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n` +
			`Content-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s' ` +
			`"$hp" "$(cat "$d/key")" "${#b}" "$b" >&3; head -n 1 <&3`
		// The kubelet adds the slot files to the pod after a sync.
		Eventually(func(g Gomega) {
			out, err := ssh(call)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(strings.TrimSpace(out)).To(MatchRegexp(`^HTTP/1\.[01] 200 `))
		}, 2*time.Minute, 5*time.Second).Should(Succeed(), "The test key did not work from the pod.")
		out, err = ssh("cat /etc/koodam/test-gateway/models")
		Expect(err).NotTo(HaveOccurred(), "The slot has no models file.")
		Expect(strings.TrimSpace(out)).To(Equal(`["` + mockModel + `","fake-responses-b"]`))

		By("waiting for the revoke after the TTL")
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, client.ObjectKeyFromObject(tk), tk)).To(Succeed())
			g.Expect(tk.Status.RevokedAt).NotTo(BeNil())
		}, 6*time.Minute, 5*time.Second).Should(Succeed(), "The TestKey was not revoked.")
		Expect(keyInfo(hash).Blocked).To(BeTrue(), "The gateway did not block the test key.")
		Expect(tk.Status.Usage).NotTo(BeNil(), "The TestKey has no usage after the revoke.")
		Expect(tk.Status.Usage.Calls).To(BeNumerically(">=", 1), "The usage does not count the call of the test.")
		Expect(tk.Status.Usage.Models).To(HaveLen(1), "The usage has an item only for the model with a call.")
		Expect(tk.Status.Usage.Models[0].Model).To(Equal(mockModel))
		Expect(tk.Status.Usage.Models[0].Calls).To(BeNumerically(">=", 1), "The usage does not count the call of the model.")
		Eventually(func() bool {
			err := k8s.Get(ctx, client.ObjectKey{Namespace: wsNS, Name: "kt-" + wsName + "-testkey"}, &corev1.Secret{})
			return apierrors.IsNotFound(err)
		}, time.Minute, time.Second).Should(BeTrue(), "The slot Secret stays after the revoke.")
	})

	It("keeps a Workspace Pending in a namespace that no Profile binds", func() {
		free := &corev1beta1.Workspace{ObjectMeta: metav1.ObjectMeta{Name: wsName, Namespace: freeNS},
			Spec: corev1beta1.WorkspaceSpec{Image: workspaceImage, SSHPublicKeys: ws.Spec.SSHPublicKeys}}
		Expect(k8s.Create(ctx, free)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, client.ObjectKeyFromObject(free), free)).To(Succeed())
			g.Expect(free.Status.Phase).To(Equal(corev1beta1.WorkspacePending))
			c := meta.FindStatusCondition(free.Status.Conditions, "ProfileBound")
			g.Expect(c).NotTo(BeNil())
			g.Expect(c.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(c.Reason).To(Equal("NamespaceNotBound"))
		}, time.Minute, time.Second).Should(Succeed())
		err := k8s.Get(ctx, client.ObjectKey{Namespace: freeNS, Name: wsName}, &appsv1.StatefulSet{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "The controller made a StatefulSet in "+freeNS+".")
	})
})

// waitPhase waits until the Workspace ws has the phase p.
func waitPhase(ws *corev1beta1.Workspace, p corev1beta1.WorkspacePhase) {
	By("waiting for the phase " + string(p))
	Eventually(func() corev1beta1.WorkspacePhase {
		_ = k8s.Get(ctx, client.ObjectKeyFromObject(ws), ws)
		return ws.Status.Phase
	}, 5*time.Minute, time.Second).Should(Equal(p), "The Workspace does not have the phase "+string(p)+".")
}

// cleanWorkspaces deletes the Workspaces in the test namespaces, the Profile and the namespaces.
// It waits until the namespaces are gone, with the home PVC.
func cleanWorkspaces() {
	By("deleting the Workspaces, the Profile and the namespaces")
	namespaces := []string{wsNS, freeNS}
	for _, ns := range namespaces {
		_ = k8s.DeleteAllOf(ctx, &corev1beta1.Workspace{}, client.InNamespace(ns))
	}
	Eventually(func() int {
		n := 0
		for _, ns := range namespaces {
			l := &corev1beta1.WorkspaceList{}
			_ = k8s.List(ctx, l, client.InNamespace(ns))
			n += len(l.Items)
		}
		return n
	}, 2*time.Minute, time.Second).Should(BeZero(), "The finalizer kept a Workspace.")
	_ = k8s.Delete(ctx, &corev1beta1.Profile{ObjectMeta: metav1.ObjectMeta{Name: wsProfile}})
	for _, ns := range namespaces {
		_ = k8s.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	}
	Eventually(func() bool {
		for _, ns := range namespaces {
			if !apierrors.IsNotFound(k8s.Get(ctx, client.ObjectKey{Name: ns}, &corev1.Namespace{})) {
				return false
			}
		}
		return true
	}, 5*time.Minute, 2*time.Second).Should(BeTrue(), "A test namespace was not deleted.")
}

// setSuspend writes spec.suspend of ws with a merge patch.
func setSuspend(ws *corev1beta1.Workspace, suspend bool) {
	Expect(k8s.Get(ctx, client.ObjectKeyFromObject(ws), ws)).To(Succeed())
	patch := client.MergeFrom(ws.DeepCopy())
	ws.Spec.Suspend = suspend
	Expect(k8s.Patch(ctx, ws, patch)).To(Succeed())
}

// dumpWorkspaces writes the controller log, the Workspaces, the pods, the events and the
// Workspace pod log if the spec failed.
func dumpWorkspaces() {
	if !CurrentSpecReport().Failed() {
		return
	}
	for _, args := range [][]string{
		{"-n", systemNS, "logs", "-l", controllerSelector, "--tail", "200"},
		{"get", "statefulsets,pods,pvc", "-A", "-l", wsLabel, "-o", "wide"},
		{"get", "workspaces,testkeys", "-A", "-o", "yaml"},
		{"-n", wsNS, "get", "events", "--sort-by=.lastTimestamp"},
		{"-n", wsNS, "logs", wsName + "-0", "--tail", "100"},
	} {
		out, _ := utils.Run(exec.Command("kubectl", args...))
		_, _ = fmt.Fprintln(GinkgoWriter, out)
	}
}
