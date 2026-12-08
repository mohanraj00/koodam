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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/test/utils"
)

// The App database spec does the steps of docs/app-database.md with the manifests in
// testdata/app-database. A library App connects to PostgreSQL in the cluster, and then to
// PostgreSQL in a container on the Docker network of kind, which is outside the pod network.
// Each refusal of the App has a connection from a control pod that works. kindnet enforces
// NetworkPolicy.
var _ = Describe("App database", Ordered, Label("database"), func() {
	const (
		appNS, dbNS, appName = "library", "library-db", "library"
		v1, v2               = "library-v1", "library-v2"
		// dbImage is the PostgreSQL pin of the chart (PostgreSQL License). The App uses its psql.
		dbImage = "docker.io/library/postgres:16-alpine@sha256:721873c34ceb9f8d8fc265984940dc982404c105f19ad51be9fdc5970a6080ea"
		control = "control"
		// extDB and extOther are the containers outside the cluster.
		extDB, extOther = "koodam-e2e-library-db", "koodam-e2e-library-other"
		clusterName     = "library-db.library-db.svc.cluster.local"
		externalName    = "library-db-external.library.svc.cluster.local"
		// certName is a second name in the certificate of the external database. No DNS has it.
		certName = "db.library.example"
		schema   = "CREATE TABLE loans (id serial PRIMARY KEY, book text NOT NULL, reader text NOT NULL)"
		// externalStart writes the TLS files and starts PostgreSQL, with a second listener on 5433.
		externalStart = `umask 077; echo "$TLS_CERT" | base64 -d > /tmp/tls.crt; echo "$TLS_KEY" | base64 -d > /tmp/tls.key
chown postgres /tmp/tls.crt /tmp/tls.key; nc -lk -p 5433 -e /bin/cat &
exec docker-entrypoint.sh postgres -c ssl=on -c ssl_cert_file=/tmp/tls.crt -c ssl_key_file=/tmp/tls.key`
	)
	// The addresses of the targets, as "host port".
	var clusterDB, clusterPort, clusterPeer, extAddr, externalDB, externalPort, externalPeer string

	// sh runs a shell command in a pod or a Deployment of the App namespace.
	sh := func(target, command string) (string, error) {
		out, err := utils.Run(exec.Command("kubectl", "exec", "-n", appNS, target, "--", "sh", "-c", command))
		return strings.TrimSpace(out), err
	}
	app := func(version string) string { return "deployment/kd-" + version }
	// reach gives back "open" or "closed" for a TCP connection from target to addr. A failed
	// kubectl command gives a different text, so it does not look like a refusal.
	reach := func(target, addr string) string {
		out, err := sh(target, "if timeout 8 nc -z -w 5 "+addr+"; then echo open; else echo closed; fi")
		if err != nil {
			return err.Error()
		}
		return out
	}
	// psql runs one SQL command with the connection string of the Secret of the version.
	psql := func(version, sql string) (string, error) {
		return sh(app(version), `psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -qAtc "`+sql+`"`)
	}
	// refused checks that only the policy stops the App: the name resolves in the pod of the version,
	// and PostgreSQL accepts the control pod at the same name, but it does not answer the App.
	refused := func(version, name string) {
		GinkgoHelper()
		Eventually(func() error {
			_, err := sh(app(version), "getent ahostsv4 "+name)
			return err
		}, time.Minute, time.Second).Should(Succeed(), name+" does not resolve in the pod of "+version)
		ready := "pg_isready -h " + name + " -p 5432 || true"
		Eventually(func() (string, error) { return sh(control, ready) }, time.Minute, time.Second).Should(
			HaveSuffix("accepting connections"), "The control pod cannot use the database "+name)
		Eventually(func() (string, error) { return sh(app(version), ready) }, time.Minute, time.Second).Should(
			HaveSuffix("no response"), version+" connects to "+name+" with no added policy.")
	}
	// useRow writes a row and reads the table on a second connection. The result has only the row of
	// the version, because each version has its own database.
	useRow := func(version string) {
		GinkgoHelper()
		Eventually(func() (string, error) { return psql(version, "SELECT count(*) FROM loans") },
			2*time.Minute, 2*time.Second).Should(Equal("0"), version+" cannot connect to its database.")
		_, err := psql(version, "INSERT INTO loans (book, reader) VALUES ('The Tide Atlas', '"+version+"')")
		Expect(err).NotTo(HaveOccurred())
		Expect(psql(version, "SELECT book, reader FROM loans")).To(Equal("The Tide Atlas|" + version))
	}
	// apply applies a manifest of testdata/app-database, with the address of the external database.
	apply := func(name string) {
		GinkgoHelper()
		dir, err := utils.GetProjectDir()
		Expect(err).NotTo(HaveOccurred())
		src, err := os.ReadFile(filepath.Join(dir, "test/e2e/testdata/app-database", name))
		Expect(err).NotTo(HaveOccurred())
		file := filepath.Join(GinkgoT().TempDir(), name)
		Expect(os.WriteFile(file, []byte(strings.ReplaceAll(string(src), "203.0.113.10", extAddr)), 0o600)).To(Succeed())
		_, err = utils.Run(exec.Command("kubectl", "apply", "-f", file))
		Expect(err).NotTo(HaveOccurred())
	}
	// traced checks the condition TracedEgress. An added NetworkPolicy does not change it.
	traced := func(version string) {
		GinkgoHelper()
		av := &corev1beta1.AppVersion{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: appNS, Name: version}, av)).To(Succeed())
		c := meta.FindStatusCondition(av.Status.Conditions, "TracedEgress")
		Expect(c).NotTo(BeNil())
		Expect(string(c.Status)+" "+c.Reason).To(Equal("True Proxy"), c.Message)
	}
	// startVersion makes a version that reads its connection string from secret, and waits for its pod.
	startVersion := func(name, secret string) {
		GinkgoHelper()
		Expect(k8s.Create(ctx, &corev1beta1.AppVersion{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: appNS},
			Spec: corev1beta1.AppVersionSpec{AppRef: corev1beta1.AppReference{Name: appName},
				Template: corev1beta1.AppVersionTemplate{PodTemplate: corev1beta1.PodTemplate{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: corev1beta1.AppContainerName, Image: dbImage,
						Command: []string{"nc", "-lk", "-p", "8080", "-e", "/bin/cat"},
						Ports:   []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}},
						ReadinessProbe: &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{
							TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString("http")}}},
						Env: []corev1.EnvVar{{Name: "PGCONNECT_TIMEOUT", Value: "5"},
							{Name: "DATABASE_URL", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: "url"}}}},
						VolumeMounts: []corev1.VolumeMount{{Name: "db", MountPath: "/etc/library-db", ReadOnly: true}},
					}},
					Volumes: []corev1.Volume{{Name: "db", VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{SecretName: secret}}}},
				}}}}})).To(Succeed())
		Eventually(func() error {
			_, err := utils.Run(exec.Command("kubectl", "-n", appNS, "rollout", "status", app(name), "--timeout", "10s"))
			return err
		}, 3*time.Minute, 2*time.Second).Should(Succeed(), "The pod of "+name+" did not start.")
	}

	BeforeAll(func() {
		By("making the namespaces and adding the egress proxy to the chart")
		DeferCleanup(func() {
			By("installing the chart of the suite again")
			installChart()
		})
		DeferCleanup(func() {
			_, _ = utils.Run(exec.Command("docker", "rm", "-f", "-v", extDB, extOther))
			_ = k8s.DeleteAllOf(ctx, &corev1beta1.AppVersion{}, client.InNamespace(appNS))
			Eventually(func(g Gomega) {
				l := &corev1beta1.AppVersionList{}
				g.Expect(k8s.List(ctx, l, client.InNamespace(appNS))).To(Succeed())
				g.Expect(l.Items).To(BeEmpty())
			}, 2*time.Minute, time.Second).Should(Succeed(), "The finalizer kept an AppVersion.")
			for _, ns := range []string{appNS, dbNS} {
				_ = k8s.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
			}
		})
		for _, ns := range []string{appNS, dbNS} {
			Expect(k8s.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		}
		values := filepath.Join(GinkgoT().TempDir(), "values-database.yaml")
		Expect(os.WriteFile(values, []byte(egressProxyValues()+
			"workspace:\n  networkPolicy:\n    namespaces: ["+appNS+"]\n"), 0o600)).To(Succeed())
		installChart("-f", values)

		By("starting the databases and the other listeners")
		b := make([]byte, 24)
		_, err := rand.Read(b)
		Expect(err).NotTo(HaveOccurred())
		password := hex.EncodeToString(b)
		cert, key := databaseCert(externalName, certName)
		url := "postgresql://librarian:" + password + "@%s:5432/library"
		secret := func(ns, name string, data map[string]string) *corev1.Secret {
			return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, StringData: data}
		}
		listener := func(name, port string) corev1.Container {
			return corev1.Container{Name: name, Image: dbImage, Command: []string{"nc", "-lk", "-p", port, "-e", "/bin/cat"}}
		}
		pod := func(ns, name string, containers ...corev1.Container) *corev1.Pod {
			return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns,
				Labels: map[string]string{"app": name}}, Spec: corev1.PodSpec{Containers: containers}}
		}
		// pg_isready uses TCP, because the server of the first start listens only on a socket file.
		ready := []string{"pg_isready", "-h", "127.0.0.1", "-U", "librarian", "-d", "library"}
		for _, o := range []client.Object{
			secret(dbNS, "library-db", map[string]string{"password": password}),
			secret(appNS, "library-db", map[string]string{
				"url": fmt.Sprintf(url, clusterName)}),
			secret(appNS, "library-db-external", map[string]string{"ca.crt": string(cert),
				"url": fmt.Sprintf(url, externalName) + "?sslmode=verify-full&sslrootcert=/etc/library-db/ca.crt"}),
			pod(dbNS, "library-db", corev1.Container{Name: "postgres", Image: dbImage,
				Env: []corev1.EnvVar{{Name: "POSTGRES_USER", Value: "librarian"}, {Name: "POSTGRES_DB", Value: "library"},
					{Name: "POSTGRES_PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "library-db"}, Key: "password"}}}},
				ReadinessProbe: &corev1.Probe{PeriodSeconds: 1, ProbeHandler: corev1.ProbeHandler{
					Exec: &corev1.ExecAction{Command: ready}}},
			}, listener("other-port", "5433")),
			pod(dbNS, "other-db", listener("other-db", "5432")),
			&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "library-db", Namespace: dbNS},
				Spec: corev1.ServiceSpec{Selector: map[string]string{"app": "library-db"},
					Ports: []corev1.ServicePort{{Name: "postgres", Port: 5432, TargetPort: intstr.FromInt32(5432)}}}},
			pod(appNS, control, listener(control, "9000")),
			&corev1beta1.App{ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: appNS}},
		} {
			Expect(k8s.Create(ctx, o)).To(Succeed())
		}
		// The file keeps the password and the TLS key out of the command line and the test log.
		env := filepath.Join(GinkgoT().TempDir(), "database.env")
		Expect(os.WriteFile(env, fmt.Appendf(nil,
			"POSTGRES_USER=librarian\nPOSTGRES_DB=library\nPOSTGRES_PASSWORD=%s\nTLS_CERT=%s\nTLS_KEY=%s\n", password,
			base64.StdEncoding.EncodeToString(cert), base64.StdEncoding.EncodeToString(key)), 0o600)).To(Succeed())
		container := func(name string, args ...string) string {
			run := append([]string{"run", "-d", "--network", "kind", "--name", name}, args...)
			_, err := utils.Run(exec.Command("docker", run...))
			Expect(err).NotTo(HaveOccurred())
			out, err := utils.Run(exec.Command("docker", "inspect", "-f", "{{.NetworkSettings.Networks.kind.IPAddress}}", name))
			Expect(err).NotTo(HaveOccurred())
			return strings.TrimSpace(out)
		}
		extAddr = container(extDB, "--env-file", env, dbImage, "sh", "-c", externalStart)
		externalDB, externalPort = extAddr+" 5432", extAddr+" 5433"
		externalPeer = container(extOther, dbImage, "nc", "-lk", "-p", "5432", "-e", "/bin/cat") + " 5432"

		By("making the library schema in the 2 databases")
		Eventually(func() error {
			_, err := utils.Run(exec.Command("docker", append([]string{"exec", extDB}, ready...)...))
			return err
		}, 2*time.Minute, time.Second).Should(Succeed(), "The external database did not start.")
		for _, p := range [][2]string{{dbNS, "library-db"}, {dbNS, "other-db"}, {appNS, control}} {
			_, err := utils.Run(exec.Command("kubectl", "wait", "-n", p[0], "pod/"+p[1],
				"--for=condition=Ready", "--timeout=3m"))
			Expect(err).NotTo(HaveOccurred())
		}
		create := []string{"psql", "-U", "librarian", "-d", "library", "-v", "ON_ERROR_STOP=1", "-c", schema}
		_, err = utils.Run(exec.Command("docker", append([]string{"exec", extDB}, create...)...))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command("kubectl", append([]string{"exec", "-n", dbNS, "library-db", "-c", "postgres", "--"},
			create...)...))
		Expect(err).NotTo(HaveOccurred())
		podIP := func(name string) string {
			p := &corev1.Pod{}
			Expect(k8s.Get(ctx, client.ObjectKey{Namespace: dbNS, Name: name}, p)).To(Succeed())
			return p.Status.PodIP
		}
		clusterDB, clusterPort = podIP("library-db")+" 5432", podIP("library-db")+" 5433"
		clusterPeer = podIP("other-db") + " 5432"

		By("starting the version that uses the database in the cluster")
		startVersion(v1, "library-db")
	})

	AfterEach(func() {
		if !CurrentSpecReport().Failed() {
			return
		}
		for _, args := range [][]string{
			{"get", "appversions,deployments,pods,services,endpointslices,networkpolicies", "-n", appNS, "-o", "wide"},
			{"get", "appversions,networkpolicies", "-n", appNS, "-o", "yaml"},
			{"get", "pods,services,networkpolicies", "-n", dbNS, "-o", "wide"},
			{"logs", "-n", systemNS, "-l", "control-plane=controller-manager", "--tail", "100"},
		} {
			out, _ := utils.Run(exec.Command("kubectl", args...))
			_, _ = fmt.Fprintln(GinkgoWriter, out)
		}
	})

	It("refuses a connection to a database with no added policy", func() {
		for _, a := range []string{clusterDB, clusterPort, clusterPeer, externalDB, externalPort, externalPeer} {
			Expect(reach(control, a)).To(Equal("open"), "The control pod cannot connect to "+a)
		}
		refused(v1, clusterName)
		for _, a := range []string{clusterDB, externalDB} {
			Expect(reach(app(v1), a)).To(Equal("closed"), "The App connects to "+a+" with no added policy.")
		}
		traced(v1)

		By("giving the address of the proxy for an external database name")
		Expect(sh(app(v1), "getent ahostsv4 "+certName)).To(HavePrefix(proxyIP + " "))
		Expect(reach(app(v1), certName+" 5432")).To(Equal("closed"))
	})

	It("reads and writes a row in a database in the cluster", func() {
		apply("egress-cluster.yaml")
		useRow(v1)
		traced(v1)

		By("opening no other port and no other peer")
		for _, a := range []string{clusterPort, clusterPeer, externalDB} {
			Expect(reach(control, a)).To(Equal("open"), "The control pod cannot connect to "+a)
			Expect(reach(app(v1), a)).To(Equal("closed"), "The added policy opens "+a)
		}

		By("permitting only the pods of the App on the database")
		Expect(reach(control, clusterDB)).To(Equal("open"))
		apply("ingress-cluster.yaml")
		Eventually(func() string { return reach(control, clusterDB) }, time.Minute, time.Second).Should(Equal("closed"),
			"A pod that is not from the App connects to the database.")
		Expect(reach(app(v1), clusterDB)).To(Equal("open"))
	})

	It("reads and writes a row in a database outside the pod network, with the same image", func() {
		apply("service-external.yaml")
		startVersion(v2, "library-db-external")
		Eventually(func() (string, error) { return sh(app(v2), "getent ahostsv4 "+externalName) },
			time.Minute, time.Second).Should(HavePrefix(extAddr+" "), "The cluster name does not give the fixed address.")
		refused(v2, externalName)

		apply("egress-external.yaml")
		useRow(v2)
		traced(v2)

		By("closing the path to the database in the cluster after the move")
		deletePolicy := func(ns, name string) {
			_, err := utils.Run(exec.Command("kubectl", "delete", "networkpolicy", "-n", ns, name))
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(reach(app(v1), clusterDB)).To(Equal("open"))
		deletePolicy(appNS, "library-to-db")
		Eventually(func() string { return reach(app(v1), clusterDB) }, time.Minute, time.Second).Should(Equal("closed"))

		// Without the ingress policy of the database, the control pod connects to each target again.
		// Then only the egress policies of the App can cause a refusal.
		By("opening no other port and no other peer")
		deletePolicy(dbNS, "library-db")
		Eventually(func() string { return reach(control, clusterDB) }, time.Minute, time.Second).Should(Equal("open"))
		for _, a := range []string{externalPort, externalPeer, clusterDB, clusterPort, clusterPeer} {
			Expect(reach(control, a)).To(Equal("open"), "The control pod cannot connect to "+a)
			Expect(reach(app(v2), a)).To(Equal("closed"), "The added policy opens "+a)
		}
		Expect(reach(app(v2), externalDB)).To(Equal("open"))

		By("checking the name of the certificate with the address in hostaddr")
		withName := func(name string) (string, error) {
			return sh(app(v2), `psql "$(echo "$DATABASE_URL" | sed 's/@[^:]*:/@`+name+`:/')&hostaddr=`+extAddr+`" -qAtc "SELECT 1"`)
		}
		Expect(withName(certName)).To(Equal("1"))
		out, err := withName("other.library.example")
		Expect(err).To(HaveOccurred())
		Expect(out).To(ContainSubstring("does not match host name"))
	})
})

// databaseCert makes a self-signed server certificate for names, and its key, in PEM.
func databaseCert(names ...string) (cert, key []byte) {
	GinkgoHelper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	t := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "library e2e"}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &k.PublicKey, k)
	Expect(err).NotTo(HaveOccurred())
	keyDER, err := x509.MarshalPKCS8PrivateKey(k)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}
