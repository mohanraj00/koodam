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
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
	"github.com/mohanraj00/koodam/test/utils"
)

// The issuer of the App claim check in the suite. The test is the issuer: it makes a key at its
// start, gives the public part to the chart, and signs the tokens of its requests.
const claimIssuer, claimAudience = "https://issuer.e2e.koodam.test", "koodam-e2e-apps"

// claimRSAKid is the key ID of claimRSA.
const claimRSAKid = "e2e-oidc"

var (
	claimOnce sync.Once
	claimKey  *ecdsa.PrivateKey
	// claimRSA is the key of the test OIDC issuer of the browser sign-in spec. The issuer runs in
	// the cluster and has the same issuer name.
	claimRSA  *rsa.PrivateKey
	claimFile string
	// claimJWKS is the public part of claimKey and of claimRSA.
	claimJWKS string
)

// claimValues gives back a Helm values file that sets the claim check of the Apps. The chart
// accepts it only with the egress proxy.
func claimValues() string {
	claimOnce.Do(func() {
		var err error
		claimKey, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		point, err := claimKey.PublicKey.Bytes()
		Expect(err).NotTo(HaveOccurred())
		claimRSA, err = rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		enc := base64.RawURLEncoding.EncodeToString
		claimJWKS = fmt.Sprintf(`{"keys":[{"kty":"EC","kid":"e2e","crv":"P-256","x":"%s","y":"%s"},`+
			`{"kty":"RSA","kid":"%s","n":"%s","e":"%s"}]}`, enc(point[1:33]), enc(point[33:]),
			claimRSAKid, enc(claimRSA.N.Bytes()), enc(big.NewInt(int64(claimRSA.E)).Bytes()))
		dir, err := os.MkdirTemp("", "koodam-e2e-claim")
		Expect(err).NotTo(HaveOccurred())
		claimFile = filepath.Join(dir, "values.yaml")
		values := fmt.Sprintf("apps:\n  claimCheck:\n    issuer: %s\n    audience: %s\n"+
			"    tenantClaim: tenant\n    jwks: '%s'\n", claimIssuer, claimAudience, claimJWKS)
		Expect(os.WriteFile(claimFile, []byte(values), 0o600)).To(Succeed())
	})
	return claimFile
}

// claimCheckOf gives back the namespace and the name of the objects of the claim check of a
// version. install is the namespace of the Koodam install.
func claimCheckOf(g Gomega, install, namespace, version string) (string, string) {
	av := &corev1beta1.AppVersion{}
	g.Expect(k8s.Get(ctx, client.ObjectKey{Namespace: namespace, Name: version}, av)).To(Succeed())
	return install + "-checks", "kd-" + string(av.UID)
}

// expectClaimCheck waits until each check pod of a version is Ready, and gives back the namespace
// and the name of its objects.
func expectClaimCheck(install, namespace, version string) (checks, name string) {
	Eventually(func(g Gomega) {
		checks, name = claimCheckOf(g, install, namespace, version)
		_, err := utils.Run(exec.Command("kubectl", "-n", checks, "rollout", "status", "deployment/"+name,
			"--timeout", "10s"))
		g.Expect(err).NotTo(HaveOccurred())
	}, 5*time.Minute, 2*time.Second).Should(Succeed(), "The claim check of "+version+" did not start.")
	return checks, name
}

// claimToken signs a token of the test issuer for one hour.
func claimToken(caller string) string { return claimTokenFor(caller, "team-e2e", "") }

// claimTokenFor signs a token of the test issuer for one hour, with the tenant label. With a
// zone, the token has the claim "zone".
func claimTokenFor(caller, tenant, zone string) string {
	zoneClaim := ""
	if zone != "" {
		zoneClaim = fmt.Sprintf(`"zone":%q,`, zone)
	}
	return claimTokenWith(caller, tenant, zoneClaim)
}

// claimTokenWith signs a token of the test issuer for one hour. more has more JSON members of the
// payload, each with a comma at its end, or it is empty.
func claimTokenWith(caller, tenant, more string) string {
	claimValues()
	enc := base64.RawURLEncoding.EncodeToString
	input := enc([]byte(`{"alg":"ES256","kid":"e2e"}`)) + "." + enc(fmt.Appendf(nil,
		`{"iss":%q,"aud":%q,"sub":%q,"tenant":%q,%s"exp":%d}`,
		claimIssuer, claimAudience, caller, tenant, more, time.Now().Add(time.Hour).Unix()))
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, claimKey, sum[:])
	Expect(err).NotTo(HaveOccurred())
	return input + "." + enc(append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...))
}
