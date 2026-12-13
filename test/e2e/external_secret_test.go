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
	"encoding/hex"
	"fmt"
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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/test/utils"
)

// The External Secrets spec does the steps of docs/external-secrets.md with the manifests in
// testdata/external-secrets. External Secrets Operator writes the connection string of a library App
// from a secret store in the cluster. The store is a small server, so the test needs no cloud account.
// Koodam does not depend on the operator.
//
// A failed Expect prints its values. Thus a check of a secret value compares two strings and gives
// only the result to Expect. A secret value goes to a command on stdin, never in an argument.
var _ = Describe("External Secrets", Ordered, Label("external-secrets"), func() {
	const (
		appNS, storeNS, operatorNS = "library-secrets", "library-store", "external-secrets"
		appName, v1, v2            = "library", "library-v1", "library-v2"
		// The pin of External Secrets Operator (Apache-2.0).
		esoChart, esoVersion = "oci://ghcr.io/external-secrets/charts/external-secrets", "2.15.0"
		// dbImage is the PostgreSQL pin of the chart (PostgreSQL License). The App uses its psql.
		dbImage = "docker.io/library/postgres:16-alpine" +
			"@sha256:721873c34ceb9f8d8fc265984940dc982404c105f19ad51be9fdc5970a6080ea"
		store  = "library-store"
		dbName = "library-db"
		// oldValue is a pod that reads the first value at its start.
		oldValue = "old-value"
		// The two login roles of the App. A rotation moves the App from one role to the other.
		roleA, roleB = "librarian_a", "librarian_b"
		// The two ways to read the Secret: the variable of the pod start, and the mounted file.
		fromEnv, fromFile = `"$DATABASE_URL"`, `"$(cat /etc/library-db/url)"`
		schema            = `CREATE ROLE librarian NOLOGIN;
CREATE ROLE librarian_b LOGIN IN ROLE librarian;
CREATE TABLE loans (id serial PRIMARY KEY, book text NOT NULL);
GRANT SELECT, INSERT ON loans TO librarian;
GRANT USAGE ON SEQUENCE loans_id_seq TO librarian;
`
	)
	// secrets has each secret value of the test. The last spec looks for them in the logs.
	var secrets []string
	newSecret := func() string {
		GinkgoHelper()
		b := make([]byte, 24)
		_, err := rand.Read(b)
		Expect(err).NotTo(HaveOccurred())
		s := hex.EncodeToString(b)
		secrets = append(secrets, s)
		return s
	}
	url := func(role, password string) string {
		return "postgresql://" + role + ":" + password + "@" + dbName + "." + storeNS + ".svc.cluster.local:5432/library"
	}
	var urlA, urlB string

	app := func(version string) string { return "deployment/kd-" + version }
	// stdin runs a command in a pod with a secret text on stdin. An error gives no output, because
	// the output can have a part of the text.
	stdin := func(target, text string, command ...string) {
		GinkgoHelper()
		cmd := exec.Command("kubectl", append([]string{"exec", "-i", "-n", storeNS, target, "--"}, command...)...)
		cmd.Stdin = strings.NewReader(text)
		_, err := utils.Run(cmd)
		Expect(err == nil).To(BeTrue(), "The command with a secret text on stdin failed in "+target)
	}
	sql := func(text string) {
		GinkgoHelper()
		stdin("pod/"+dbName, text, "psql", "-U", "postgres", "-d", "library", "-v", "ON_ERROR_STOP=1", "-q")
	}
	// put writes the value of the App into the store.
	put := func(value string) {
		GinkgoHelper()
		stdin("deployment/"+store, value, "sh", "-c", "cat > /data/.new && mv /data/.new /data/library-db")
	}
	// psql runs one SQL command in a pod of the App namespace with the connection string of conn.
	psql := func(target, conn, command string) (string, error) {
		out, err := utils.Run(exec.Command("kubectl", "exec", "-n", appNS, target, "--", "sh", "-c",
			"psql "+conn+` -v ON_ERROR_STOP=1 -qAtc "`+command+`"`))
		return strings.TrimSpace(out), err
	}
	currentUser := func(target, conn string) func() (string, error) {
		return func() (string, error) { return psql(target, conn, "SELECT current_user") }
	}
	// synced tells if the Secret of the App has value. It does not give back the value.
	synced := func(value string) func() bool {
		return func() bool {
			s := &corev1.Secret{}
			return k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: dbName}, s) == nil && string(s.Data["url"]) == value
		}
	}
	// ready gives the Ready condition of the ExternalSecret, as "status reason".
	ready := func() (string, error) {
		return utils.Run(exec.Command("kubectl", "get", "externalsecret", dbName, "-n", appNS, "-o",
			`jsonpath={range .status.conditions[?(@.type=="Ready")]}{.status} {.reason}{end}`))
	}
	// again tells the operator to examine an object now, and not at the end of an interval.
	again := func(kind, name string) {
		GinkgoHelper()
		_, err := utils.Run(exec.Command("kubectl", "annotate", kind, name, "-n", appNS, "--overwrite",
			fmt.Sprintf("force-sync=%d", time.Now().UnixNano())))
		Expect(err).NotTo(HaveOccurred())
	}
	sync := func() {
		GinkgoHelper()
		again("externalsecret", dbName)
	}
	scaleStore := func(replicas string) {
		GinkgoHelper()
		_, err := utils.Run(exec.Command("kubectl", "scale", "deployment/"+store, "-n", storeNS, "--replicas", replicas))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", "rollout", "status", "deployment/"+store, "-n", storeNS,
			"--timeout", "3m"))
		Expect(err).NotTo(HaveOccurred())
		if replicas == "0" {
			// The rollout is complete while the last pod stops, and that pod still answers.
			Eventually(func() (int, error) {
				pods := &corev1.PodList{}
				err := k8s.List(ctx, pods, client.InNamespace(storeNS), client.MatchingLabels{"app": store})
				return len(pods.Items), err
			}, time.Minute, time.Second).Should(BeZero())
		}
	}
	// podSpec is the same for the App versions and for the old-value pod: a variable and a file from
	// the Secret.
	podSpec := func() corev1.PodSpec {
		return corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: corev1beta1.AppContainerName, Image: dbImage,
				Command: []string{"nc", "-lk", "-p", "8080", "-e", "/bin/cat"},
				Ports:   []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
				ReadinessProbe: &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{
					TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString("http")}}},
				Env: []corev1.EnvVar{{Name: "PGCONNECT_TIMEOUT", Value: "5"},
					{Name: "DATABASE_URL", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: dbName}, Key: "url"}}}},
				VolumeMounts: []corev1.VolumeMount{{Name: "db", MountPath: "/etc/library-db", ReadOnly: true}},
			}},
			Volumes: []corev1.Volume{{Name: "db", VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{SecretName: dbName}}}},
		}
	}
	rollout := func(version string) {
		GinkgoHelper()
		Eventually(func() error {
			_, err := utils.Run(exec.Command("kubectl", "-n", appNS, "rollout", "status", app(version), "--timeout", "10s"))
			return err
		}, 5*time.Minute, 2*time.Second).Should(Succeed(), "The pod of "+version+" did not start.")
	}
	startVersion := func(name string) {
		GinkgoHelper()
		Expect(k8s.Create(ctx, &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: appNS},
			Spec: corev1beta1.AppVersionSpec{AppRef: corev1beta1.AppReference{Name: appName},
				Template: corev1beta1.AppVersionTemplate{PodTemplate: corev1beta1.PodTemplate{Spec: podSpec()}}}})).To(Succeed())
		rollout(name)
	}
	// replacePod deletes the pod of a version. The Deployment then makes a new pod.
	replacePod := func(version string) {
		GinkgoHelper()
		_, err := utils.Run(exec.Command("kubectl", "delete", "pod", "-n", appNS, "-l", "koodam.dev/app-version="+version,
			"--grace-period", "1"))
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeAll(func() {
		DeferCleanup(func() {
			_ = k8s.DeleteAllOf(ctx, &corev1beta1.AppVersion{}, client.InNamespace(appNS))
			Eventually(func(g Gomega) {
				l := &corev1beta1.AppVersionList{}
				g.Expect(k8s.List(ctx, l, client.InNamespace(appNS))).To(Succeed())
				g.Expect(l.Items).To(BeEmpty())
			}, 2*time.Minute, time.Second).Should(Succeed(), "The finalizer kept an AppVersion.")
			// The operator removes its finalizers, so it goes after its resources.
			_, _ = utils.Run(exec.Command("kubectl", "delete", "externalsecrets,secretstores", "--all", "-n", appNS,
				"--timeout", "1m"))
			_, _ = utils.Run(exec.Command("helm", "uninstall", "external-secrets", "-n", operatorNS, "--wait"))
			for _, ns := range []string{appNS, storeNS, operatorNS} {
				_ = k8s.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
			}
		})

		By("starting the secret store and the database")
		dir, err := utils.GetProjectDir()
		Expect(err).NotTo(HaveOccurred())
		testdata := filepath.Join(dir, "test/e2e/testdata/external-secrets")
		server, err := os.ReadFile(filepath.Join(testdata, "store.py"))
		Expect(err).NotTo(HaveOccurred())
		token := newSecret()
		meta := func(ns, name string) metav1.ObjectMeta {
			return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app": name}}
		}
		fromSecret := func(variable, name, key string) corev1.EnvVar {
			return corev1.EnvVar{Name: variable, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: key}}}
		}
		service := func(name string, port int32) *corev1.Service {
			return &corev1.Service{ObjectMeta: meta(storeNS, name), Spec: corev1.ServiceSpec{
				Selector: map[string]string{"app": name},
				Ports:    []corev1.ServicePort{{Port: port, TargetPort: intstr.FromInt32(port)}}}}
		}
		// The operator reads a Secret for a webhook store only if the Secret has this label.
		appToken := meta(appNS, "library-store-token")
		appToken.Labels = map[string]string{"external-secrets.io/type": "webhook"}
		for _, o := range []client.Object{
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: appNS}},
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: storeNS}},
			&corev1.Secret{ObjectMeta: appToken, StringData: map[string]string{"token": token}},
			&corev1.Secret{ObjectMeta: meta(storeNS, "token"), StringData: map[string]string{"token": token}},
			&corev1.Secret{ObjectMeta: meta(storeNS, "admin"), StringData: map[string]string{"password": newSecret()}},
			&corev1.ConfigMap{ObjectMeta: meta(storeNS, store), Data: map[string]string{"store.py": string(server)}},
			&appsv1.Deployment{ObjectMeta: meta(storeNS, store), Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": store}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": store}},
					Spec: corev1.PodSpec{
						TerminationGracePeriodSeconds: new(int64(1)),
						Containers: []corev1.Container{{
							Name: "store", Image: pythonImage, Command: []string{"python", "-u", "/app/store.py"},
							Env: []corev1.EnvVar{fromSecret("TOKEN", "token", "token")},
							ReadinessProbe: &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt32(8080)}}},
							VolumeMounts: []corev1.VolumeMount{{Name: "app", MountPath: "/app"}, {Name: "data", MountPath: "/data"}},
						}},
						Volumes: []corev1.Volume{
							{Name: "data", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
							{Name: "app", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
								LocalObjectReference: corev1.LocalObjectReference{Name: store}}}}},
					}}}},
			service(store, 8080),
			// pg_isready uses TCP, because the server of the first start listens only on a socket file.
			&corev1.Pod{ObjectMeta: meta(storeNS, dbName), Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "postgres", Image: dbImage,
				Env: []corev1.EnvVar{{Name: "POSTGRES_DB", Value: "library"},
					fromSecret("POSTGRES_PASSWORD", "admin", "password")},
				ReadinessProbe: &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{
					Exec: &corev1.ExecAction{Command: []string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres"}}}},
			}}}},
			service(dbName, 5432),
			&corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: appNS},
				Spec: corev1beta1.AppSpec{DrainSeconds: new(int32(5))}},
		} {
			Expect(k8s.Create(ctx, o)).To(Succeed())
		}
		scaleStore("1")
		_, err = utils.Run(exec.Command("kubectl", "wait", "-n", storeNS, "pod/"+dbName,
			"--for=condition=Ready", "--timeout=3m"))
		Expect(err).NotTo(HaveOccurred())

		By("writing the first value into the database and the store")
		password := newSecret()
		urlA = url(roleA, password)
		sql(schema + "CREATE ROLE " + roleA + " LOGIN PASSWORD '" + password + "' IN ROLE librarian;\n")
		put(urlA)

		By("installing External Secrets Operator " + esoVersion)
		out, err := utils.Run(exec.Command("helm", "upgrade", "--install", "external-secrets", esoChart,
			"--version", esoVersion, "-n", operatorNS, "--create-namespace",
			"-f", filepath.Join(testdata, "operator-values.yaml"),
			"--set", "scopedNamespace="+appNS, "--wait", "--timeout", "5m"))
		Expect(err).NotTo(HaveOccurred(), "Failed to install External Secrets Operator: "+out)
		for _, f := range []string{"secret-store.yaml", "external-secret.yaml"} {
			_, err := utils.Run(exec.Command("kubectl", "apply", "-n", appNS, "-f", filepath.Join(testdata, f)))
			Expect(err).NotTo(HaveOccurred())
		}
	})

	AfterEach(func() {
		if !CurrentSpecReport().Failed() {
			return
		}
		// No command here gives a Secret or the data of one.
		for _, args := range [][]string{
			{"get", "appversions,deployments,pods,externalsecrets,secretstores", "-n", appNS, "-o", "wide"},
			{"get", "events", "-n", appNS, "--sort-by", ".lastTimestamp"},
			{"get", "externalsecrets,secretstores", "-n", appNS, "-o", "yaml"},
			{"get", "pods,services", "-n", storeNS, "-o", "wide"},
			{"logs", "-n", operatorNS, "-l", "app.kubernetes.io/name=external-secrets", "--tail", "60"},
			{"logs", "-n", systemNS, "-l", "control-plane=controller-manager", "--tail", "60"},
		} {
			out, _ := utils.Run(exec.Command("kubectl", args...))
			_, _ = fmt.Fprintln(GinkgoWriter, out)
		}
	})

	It("gives the App a value of the external store", func() {
		Eventually(ready, 2*time.Minute, time.Second).Should(Equal("True SecretSynced"))
		Expect(synced(urlA)()).To(BeTrue(), "The Secret does not have the value of the store.")

		startVersion(v1)
		Eventually(currentUser(app(v1), fromEnv), time.Minute, time.Second).Should(Equal(roleA))
		_, err := psql(app(v1), fromEnv, "INSERT INTO loans (book) VALUES ('The Tide Atlas')")
		Expect(err).NotTo(HaveOccurred())

		By("starting a pod that keeps the first value in its variable")
		Expect(k8s.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: oldValue, Namespace: appNS},
			Spec: podSpec()})).To(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "wait", "-n", appNS, "pod/"+oldValue,
			"--for=condition=Ready", "--timeout=2m"))
		Expect(err).NotTo(HaveOccurred())
	})

	It("rotates the password with a new version, and the old password stops", func() {
		By("giving the second role a password, and writing the new value into the store")
		password := newSecret()
		urlB = url(roleB, password)
		sql("ALTER ROLE " + roleB + " PASSWORD '" + password + "';\n")
		put(urlB)
		sync()
		Eventually(synced(urlB), time.Minute, time.Second).Should(BeTrue(), "The Secret does not have the new value.")

		By("reading the new value from the file, and the old value from the variable, in the running pod")
		Eventually(currentUser(app(v1), fromFile), 3*time.Minute, 2*time.Second).Should(Equal(roleB))
		Expect(currentUser(app(v1), fromEnv)()).To(Equal(roleA))

		By("moving the App to a new version with the same template")
		startVersion(v2)
		Expect(currentUser(app(v2), fromEnv)()).To(Equal(roleB))
		Expect(psql(app(v2), fromEnv, "SELECT book FROM loans")).To(Equal("The Tide Atlas"))
		old := &corev1beta1.AppVersion{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: v1}, old)).To(Succeed())
		patch := client.MergeFrom(old.DeepCopy())
		old.Spec.Lifecycle = corev1beta1.AppVersionRetiring
		Expect(k8s.Patch(ctx, old, patch)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: "kd-" + v1},
				&appsv1.Deployment{}))
		}, 2*time.Minute, time.Second).Should(BeTrue(), "The pods of the old version did not stop.")

		By("removing the old password")
		Expect(currentUser("pod/"+oldValue, fromEnv)()).To(Equal(roleA), "The old value must work before the removal.")
		sql("ALTER ROLE " + roleA + " PASSWORD NULL;\n" +
			"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = '" + roleA + "';\n")
		out, err := currentUser("pod/"+oldValue, fromEnv)()
		Expect(err).To(HaveOccurred(), "The old password still works.")
		Expect(out).To(ContainSubstring(`password authentication failed for user "` + roleA + `"`))
		Expect(currentUser(app(v2), fromEnv)()).To(Equal(roleB))
	})

	It("keeps the last value while the external store does not answer", func() {
		scaleStore("0")
		sync()
		Eventually(ready, 2*time.Minute, time.Second).Should(Equal("False SecretSyncedError"))
		Expect(synced(urlB)()).To(BeTrue(), "The Secret does not have the last value.")
		Expect(currentUser(app(v2), fromEnv)()).To(Equal(roleB))

		By("starting a new pod with the last value")
		replacePod(v2)
		rollout(v2)
		Eventually(currentUser(app(v2), fromEnv), time.Minute, time.Second).Should(Equal(roleB))

		By("starting no new pod if a person deletes the Secret")
		Expect(k8s.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: dbName, Namespace: appNS}})).To(Succeed())
		Expect(currentUser(app(v2), fromEnv)()).To(Equal(roleB), "The pod that runs keeps its value.")
		replacePod(v2)
		available := func() (int32, error) {
			d := &appsv1.Deployment{}
			err := k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: "kd-" + v2}, d)
			return d.Status.AvailableReplicas, err
		}
		Eventually(available, time.Minute, time.Second).Should(BeZero())
		Consistently(available, 20*time.Second, time.Second).Should(BeZero())
		Expect(apierrors.IsNotFound(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: dbName},
			&corev1.Secret{}))).To(BeTrue())

		By("writing the Secret again after the store answers")
		scaleStore("1")
		put(urlB)
		Eventually(func() bool {
			// If the operator examined the SecretStore during the outage, it must do it again first.
			again("secretstore", "library")
			sync()
			return synced(urlB)()
		}, 3*time.Minute, 5*time.Second).Should(BeTrue(), "The operator did not write the Secret again.")
		rollout(v2)
		Eventually(currentUser(app(v2), fromEnv), time.Minute, time.Second).Should(Equal(roleB))
	})

	It("writes no secret value to a log, an event or a status", func() {
		Expect(secrets).To(HaveLen(4))
		for _, args := range [][]string{
			{"logs", "-n", operatorNS, "-l", "app.kubernetes.io/name=external-secrets", "--tail", "-1"},
			{"logs", "-n", systemNS, "-l", "control-plane=controller-manager", "--tail", "-1"},
			{"logs", "-n", storeNS, "deployment/" + store},
			{"get", "events", "-n", appNS, "-o", "yaml"},
			{"get", "apps.core.koodam.dev,appversions,deployments,pods,externalsecrets,secretstores", "-n", appNS, "-o", "yaml"},
		} {
			out, err := utils.Run(exec.Command("kubectl", args...))
			Expect(err == nil).To(BeTrue(), "The command failed: "+strings.Join(args, " "))
			for i, s := range secrets {
				Expect(strings.Contains(out, s)).To(BeFalse(), "The output of %v has the secret value %d.", args, i)
			}
		}
	})
})
