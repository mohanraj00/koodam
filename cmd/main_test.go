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

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/mohanraj00/koodam/internal/controller"
)

// apiServerProxy is the egress proxy for the tests of the API server rules.
var apiServerProxy = controller.EgressProxy{
	IP: "10.96.0.50", Namespace: "proxy-system", PodLabels: map[string]string{"app": "proxy"},
}

func TestLoadAppAPIServerEgress(t *testing.T) {
	proxy := apiServerProxy
	const raw = `[{"to":[{"ipBlock":{"cidr":"192.0.2.1/32"}}],"ports":[{"port":6443}]}]`
	for _, value := range []string{
		raw,
		`[{"to":[{"ipBlock":{"cidr":"192.0.2.1/32"}}],"ports":[{"port":6443,"protocol":"TCP"}]}]`,
	} {
		rules, err := loadAppAPIServerEgress(value, proxy)
		if err != nil || len(rules) != 1 {
			t.Fatalf("%q gave %v rules and %v, want one rule", value, rules, err)
		}
		port := rules[0].Ports[0]
		if port.Protocol == nil || *port.Protocol != corev1.ProtocolTCP || port.Port.IntVal != 6443 {
			t.Errorf("%q gave port %+v, want TCP 6443", value, port)
		}
	}
	if _, err := loadAppAPIServerEgress(raw, controller.EgressProxy{}); err == nil {
		t.Error("the rules require the proxy settings")
	}
	for _, value := range []string{"", "[]"} {
		if got, err := loadAppAPIServerEgress(value, controller.EgressProxy{}); err != nil || len(got) != 0 {
			t.Errorf("%q gave %v rules and %v, want no rules", value, got, err)
		}
	}
	for _, value := range []string{"{}", "null", "[null]", `[{"peer":[]}]`, "[] []",
		`[{"ports":[{"port":6443}]}]`,
		`[{"to":[{"ipBlock":{"cidr":"192.0.2.1/32"}}]}]`,
		`[{"to":[{"ipBlock":{"cidr":"0.0.0.0/0"}}],"ports":[{"port":6443}]}]`,
		`[{"to":[{"ipBlock":{"cidr":"192.0.2.0/24"}}],"ports":[{"port":6443}]}]`,
		`[{"to":[{"ipBlock":{"cidr":"192.0.2.1/32","except":["192.0.2.1/32"]}}],"ports":[{"port":6443}]}]`,
		`[{"to":[{"podSelector":{}}],"ports":[{"port":6443}]}]`,
		`[{"to":[{"ipBlock":{"cidr":"192.0.2.1/32"}}],"ports":[{"protocol":"TCP"}]}]`,
		`[{"to":[{"ipBlock":{"cidr":"192.0.2.1/32"}}],"ports":[{"port":6443,"endPort":6450}]}]`,
		`[{"to":[{"ipBlock":{"cidr":"192.0.2.1/32"}}],"ports":[{"port":"https"}]}]`,
		`[{"to":[{"ipBlock":{"cidr":"192.0.2.1/32"}}],"ports":[{"port":0}]}]`,
		`[{"to":[{"ipBlock":{"cidr":"192.0.2.1/32"}}],"ports":[{"port":65536}]}]`,
		`[{"to":[{"ipBlock":{"cidr":"192.0.2.1/32"}}],"ports":[{"port":6443,"protocol":"UDP"}]}]`,
		`[{"to":[{"ipBlock":{"cidr":"192.0.2.1/32"}}],"ports":[{"port":6443,"protocol":"SCTP"}]}]`,
	} {
		if _, err := loadAppAPIServerEgress(value, proxy); err == nil {
			t.Errorf("accepted %q, want an error", value)
		}
	}
}

// TestAPIServerSpecialAddress checks that a rule to a special address fails with an error that
// names the address and its class, and that a normal endpoint address passes (#501).
func TestAPIServerSpecialAddress(t *testing.T) {
	proxy := apiServerProxy
	rule := func(cidr string) string {
		return `[{"to":[{"ipBlock":{"cidr":"` + cidr + `"}}],"ports":[{"port":6443}]}]`
	}
	for class, cidrs := range map[string][]string{
		"loopback":       {"127.0.0.1/32", "127.1.2.3/32", "::1/128", "::ffff:127.0.0.1/128"},
		"link-local":     {"169.254.169.254/32", "169.254.0.1/32", "fe80::1/128"},
		"unspecified":    {"0.0.0.0/32", "::/128"},
		"multicast":      {"224.0.0.1/32", "ff02::1/128"},
		"cloud metadata": {"fd00:ec2::254/128", "100.100.100.200/32"},
	} {
		for _, cidr := range cidrs {
			_, err := loadAppAPIServerEgress(rule(cidr), proxy)
			if err == nil || !strings.Contains(err.Error(), `"`+cidr+`"`) || !strings.Contains(err.Error(), class) {
				t.Errorf("%s: got %v, want a %s error with the address", cidr, err, class)
			}
		}
	}
	for _, cidr := range []string{"10.0.0.1/32", "172.18.0.2/32", "fd00::10/128", "2001:db8::1/128"} {
		if rules, err := loadAppAPIServerEgress(rule(cidr), proxy); err != nil || len(rules) != 1 {
			t.Errorf("%s: got %v rules and %v, want one rule", cidr, rules, err)
		}
	}
}

// TestWorkspaceImageFor checks the tag rule of the default workspace image.
func TestDigestImage(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for ref, want := range map[string]bool{
		"example.com/koodam-nookku@sha256:" + digest:        true,
		"example.com/koodam-nookku:v1@sha256:" + digest:     true,
		"example.com/koodam-nookku:v1":                      false,
		"example.com/koodam-nookku@sha256:" + digest[:63]:   false,
		"example.com/koodam-nookku@sha256:" + digest + " x": false,
		"@sha256:" + digest:                                 false,
	} {
		if digestImage.MatchString(ref) != want {
			t.Errorf("%q: got %v, want %v", ref, !want, want)
		}
	}
}

func TestSplitNamespaces(t *testing.T) {
	got, err := splitNamespaces("a,,b-1,")
	if err != nil || !slices.Equal(got, []string{"a", "b-1"}) {
		t.Errorf("got %q and %v, want [a b-1]", got, err)
	}
	if got, err := splitNamespaces(""); err != nil || got != nil {
		t.Errorf("an empty list: got %q and %v", got, err)
	}
	if _, err := splitNamespaces("a,B_c"); err == nil {
		t.Error("the split accepted a namespace that is not valid")
	}
}

func TestInstallScope(t *testing.T) {
	got, err := installScope("zone-a", "team-1,team-2")
	if err != nil || !slices.Equal(got, []string{"team-1", "team-2"}) {
		t.Errorf("got %q and %v, want [team-1 team-2]", got, err)
	}
	if got, err := installScope("", ""); err != nil || got != nil {
		t.Errorf("an install with no zone: got %q and %v", got, err)
	}
	for _, zone := range []string{"Zone_A", "zone a", "-zone", strings.Repeat("z", 64)} {
		if _, err := installScope(zone, ""); err == nil {
			t.Errorf("the zone %q is accepted", zone)
		}
	}
	if _, err := installScope("zone-a", "Team_1"); err == nil {
		t.Error("a namespace that is not valid is accepted")
	}
}

// With no namespaces, the cache has each namespace. With namespaces, it has only them.
func TestWorkspaceCacheNamespaces(t *testing.T) {
	claim := controller.AppClaimCheck{Issuer: "issuer", Namespace: "checks"}
	const team = "team-a"
	if all := workspaceCache(nil, claim); all.DefaultNamespaces != nil || len(all.ByObject) != 2 {
		t.Errorf("the cache of a full cluster: %v", all.DefaultNamespaces)
	}
	scoped := workspaceCache([]string{"team-1", "team-2"}, controller.AppClaimCheck{})
	_, ok := scoped.DefaultNamespaces["team-2"]
	if !ok || len(scoped.DefaultNamespaces) != 2 || len(scoped.ByObject) != 2 {
		t.Errorf("the cache of 2 namespaces: %v", scoped.DefaultNamespaces)
	}
	// The namespace of the claim check is in the cache for its Deployments and its Services only.
	checks := workspaceCache([]string{team}, claim)
	if len(checks.DefaultNamespaces) != 1 || len(checks.ByObject) != 4 {
		t.Errorf("the cache with a claim check: %v", checks)
	}
	for o, by := range checks.ByObject {
		_, app := by.Namespaces[team]
		_, check := by.Namespaces[claim.Namespace]
		switch o.(type) {
		case *appsv1.Deployment, *corev1.Service:
			if !app || !check || len(by.Namespaces) != 2 {
				t.Errorf("the cache of %T: %v", o, by.Namespaces)
			}
		default:
			if by.Namespaces != nil {
				t.Errorf("the cache of %T: %v", o, by.Namespaces)
			}
		}
	}
}

func TestWorkspaceImageFor(t *testing.T) {
	const repo, latest = "ghcr.io/mohanraj00/koodam-workspace:", "latest"
	for v, tag := range map[string]string{
		"v0.2.0":                               "0.2.0",
		"v0.2.0-rc.1":                          "0.2.0-rc.1",
		"v0.2.0+dirty":                         latest,
		"v0.0.0-20261021000000-abcdef123456":   latest,
		"v0.2.1-0.20261021000000-abcdef123456": latest,
		"(devel)":                              latest,
		"":                                     latest,
		"0.2.0":                                latest,
	} {
		if got := workspaceImageFor(v); got != repo+tag {
			t.Errorf("workspaceImageFor(%q) = %q, want %q", v, got, repo+tag)
		}
	}
}

// TestCheckEgress checks the egress proxy flags.
func TestCheckEgress(t *testing.T) {
	ok := controller.EgressProxy{IP: "10.96.0.53", Port: 3128, ClusterDomain: "cluster.local"}
	bad := map[string]func(*controller.EgressProxy){
		"an IPv6 IP":   func(e *controller.EgressProxy) { e.IP = "fd00::53" },
		"a name":       func(e *controller.EgressProxy) { e.IP = "proxy.koodam" },
		"port 0":       func(e *controller.EgressProxy) { e.Port = 0 },
		"a bad domain": func(e *controller.EgressProxy) { e.ClusterDomain = "Cluster Local" },
		"no domain":    func(e *controller.EgressProxy) { e.ClusterDomain = "" },
	}
	if err := checkEgress(ok); err != nil {
		t.Fatal(err)
	}
	if err := checkEgress(controller.EgressProxy{}); err != nil {
		t.Fatalf("no proxy: %v", err)
	}
	for name, change := range bad {
		e := ok
		change(&e)
		if checkEgress(e) == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestLoadClaim(t *testing.T) {
	dir := t.TempDir()
	bad, good := filepath.Join(dir, "bad.json"), filepath.Join(dir, "good.json")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	point, _ := key.PublicKey.Bytes()
	enc := base64.RawURLEncoding.EncodeToString
	jwks := fmt.Sprintf(`{"keys":[{"kty":"EC","crv":"P-256","x":%q,"y":%q}]}`, enc(point[1:33]), enc(point[33:]))
	// A document with a private parameter never gets into the pods of the Apps.
	private := filepath.Join(dir, "private.json")
	if os.WriteFile(private, []byte(strings.Replace(jwks, `"kty"`, `"d":"AA","kty"`, 1)), 0o600) != nil {
		t.Fatal("The test files are not writable.")
	}
	if os.WriteFile(bad, []byte(`{"keys":[]}`), 0o600) != nil || os.WriteFile(good, []byte(jwks), 0o600) != nil {
		t.Fatal("The test files are not writable.")
	}
	full := controller.AppClaimCheck{Issuer: "https://issuer.example.com", Audience: "shop", CallerClaim: "sub",
		Image: "img", Namespace: "koodam-checks"}
	const anonymous = `[{"app":"dev/counts","maxBodyBytes":9,"requestsPerSecond":2}]`
	off, err := loadClaim(controller.AppClaimCheck{Audience: "shop"}, "", "")
	if c := off; err != nil || !reflect.DeepEqual(c, controller.AppClaimCheck{}) {
		t.Errorf("With no issuer, the check is off: %v, %v", c, err)
	}
	if c, err := loadClaim(full, good, ""); err != nil || c.JWKS != jwks {
		t.Errorf("valid configuration: %v", err)
	}
	headers, badHeaders := full, full
	headers.Headers = `[{"claim":"roles","header":"Koodam-Claim-Roles"}]`
	badHeaders.Headers = `[{"claim":"roles","header":"Koodam-Caller"}]`
	if c, err := loadClaim(full, good, anonymous); err != nil || c.Anonymous["dev/counts"].MaxBodyBytes != 9 {
		t.Errorf("anonymous App: %v, %+v", err, c.Anonymous)
	}
	if c, err := loadClaim(headers, good, ""); err != nil || c.Headers != headers.Headers {
		t.Errorf("valid configuration with a claim header: %v", err)
	}
	noAudience, noImage, noZone, noZoneClaim, noNamespace, badNamespace := full, full, full, full, full, full
	noAudience.Audience, noImage.Image, noNamespace.Namespace, badNamespace.Namespace = "", "", "", "a.b"
	noZone.ZoneClaim, noZoneClaim.Zone, noZoneClaim.RequireZoneClaim = "zone", "zone-a", true
	withZone := noZoneClaim
	withZone.ZoneClaim = noZone.ZoneClaim
	if c, err := loadClaim(withZone, good, ""); err != nil || c.Zone != withZone.Zone || !c.RequireZoneClaim {
		t.Errorf("valid configuration with a zone: %v", err)
	}
	for name, err := range map[string]error{
		"zone claim and no zone": second(loadClaim(noZone, good, "")),
		"necessary and no claim": second(loadClaim(noZoneClaim, good, "")),
		"no audience":            second(loadClaim(noAudience, good, "")), "no image": second(loadClaim(noImage, good, "")),
		"no namespace": second(loadClaim(noNamespace, good, "")), "bad namespace": second(loadClaim(badNamespace, good, "")),
		"no file": second(loadClaim(full, "", "")), "no key": second(loadClaim(full, bad, "")),
		"bad header":                  second(loadClaim(badHeaders, good, "")),
		"private key":                 second(loadClaim(full, private, "")),
		"bad anonymous App":           second(loadClaim(full, good, `[{"app":"dev/counts"}]`)),
		"anonymous App and no issuer": second(loadClaim(controller.AppClaimCheck{}, good, anonymous)),
	} {
		if err == nil {
			t.Errorf("%s: the configuration is accepted", name)
		}
	}
}

func second(_ controller.AppClaimCheck, err error) error { return err }

// The claim check is permitted only if the controller can make the NetworkPolicy of a version.
func TestCheckClaimPolicy(t *testing.T) {
	on := controller.AppClaimCheck{Issuer: "https://issuer.example.com"}
	proxy := controller.EgressProxy{IP: "10.96.0.50", Namespace: "koodam-system", PodLabels: map[string]string{"a": "b"}}
	noIP, noNamespace, noLabels := proxy, proxy, proxy
	noIP.IP, noNamespace.Namespace, noLabels.PodLabels = "", "", nil
	for name, e := range map[string]controller.EgressProxy{
		"no IP": noIP, "no namespace": noNamespace, "no labels": noLabels,
	} {
		if checkClaimPolicy(on, e) == nil {
			t.Errorf("%s: the claim check is accepted", name)
		}
		if err := checkClaimPolicy(controller.AppClaimCheck{}, e); err != nil {
			t.Errorf("%s: with no claim check, the configuration is refused: %v", name, err)
		}
	}
	if err := checkClaimPolicy(on, proxy); err != nil {
		t.Errorf("The claim check with the egress proxy is refused: %v", err)
	}
}

// setupApps refuses a read interval of the tenant use below 1 second and a count of workers out of
// range before it uses the manager.
func TestSetupAppsInterval(t *testing.T) {
	quotas := &controller.TenantQuotaReconciler{Interval: time.Millisecond}
	err := setupApps(nil, &controller.AppVersionReconciler{}, quotas)
	if err == nil || !strings.Contains(err.Error(), "--tenant-usage-interval") {
		t.Errorf("got %v", err)
	}
	for _, n := range []int{-1, 0, 65} {
		quotas := &controller.TenantQuotaReconciler{Interval: time.Second, Workers: n}
		err := setupApps(nil, &controller.AppVersionReconciler{}, quotas)
		if err == nil || !strings.Contains(err.Error(), "--tenant-usage-workers") {
			t.Errorf("%d workers: got %v", n, err)
		}
	}
}

// The flags for a tenant label with no TenantQuota need a tenant claim, and the manager refuses
// a rate or a burst out of range.
func TestLoadTenantDefaults(t *testing.T) {
	claim := controller.AppClaimCheck{Issuer: "https://tenants.example.com", TenantClaim: "tenant"}
	got, err := loadTenantDefaults(claim, "500m", 3, true)
	want := controller.AppTenantLimits{DefaultRate: 0.5, DefaultBurst: 3, RefuseUnknown: true}
	if err != nil || got.Tenants != want {
		t.Errorf("got %+v, %v", got.Tenants, err)
	}
	// With no tenant flag, a claim check with no tenant claim is valid.
	if got, err := loadTenantDefaults(controller.AppClaimCheck{}, "", 0, false); err != nil ||
		got.Tenants != (controller.AppTenantLimits{}) {
		t.Errorf("no flag: %+v, %v", got.Tenants, err)
	}
	for name, tc := range map[string]struct {
		claim  controller.AppClaimCheck
		rate   string
		burst  int
		refuse bool
	}{
		"no issuer":          {claim: controller.AppClaimCheck{TenantClaim: "tenant"}, refuse: true},
		"no tenant claim":    {claim: controller.AppClaimCheck{Issuer: claim.Issuer}, rate: "1"},
		"rate of 0":          {claim: claim, rate: "0"},
		"rate below 0":       {claim: claim, rate: "-1"},
		"rate not a number":  {claim: claim, rate: "fast"},
		"rate too large":     {claim: claim, rate: "1000001"},
		"burst below 0":      {claim: claim, rate: "1", burst: -1},
		"burst too large":    {claim: claim, rate: "1", burst: 1000001},
		"burst with no rate": {claim: claim, burst: 2},
	} {
		if _, err := loadTenantDefaults(tc.claim, tc.rate, tc.burst, tc.refuse); err == nil {
			t.Errorf("%s is accepted", name)
		}
	}
}

func TestCallersMissing(t *testing.T) {
	claim := controller.AppClaimCheck{Issuer: "https://tenants.example.com", TenantClaim: "group", TenantToken: true,
		CallerLimits: true}
	proxy := controller.EgressProxy{IP: "10.96.0.10"}
	noTenant, noToken, noLimits := claim, claim, claim
	noTenant.TenantClaim, noToken.TenantToken, noLimits.CallerLimits = "", false, false
	for want, got := range map[string]string{
		"":                            callersMissing(claim, proxy),
		"apps.claimCheck.tenantClaim": callersMissing(noTenant, proxy),
		"apps.claimCheck.tenantToken": callersMissing(noToken, proxy),
		"egressProxy.enabled":         callersMissing(claim, controller.EgressProxy{}),
		"tenants.callerLimits":        callersMissing(noLimits, proxy),
	} {
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestEgressTotalsReader(t *testing.T) {
	ok := controller.EgressProxy{IP: "10.96.0.53", Port: 3128, ClusterDomain: "cluster.local",
		Namespace: "koodam-system", PodLabels: map[string]string{"app": "proxy"}}
	if r, err := egressTotalsReader(nil, ok, 0, ""); r != nil || err != nil {
		t.Fatalf("port 0 gives %v, %v", r, err)
	}
	r, err := egressTotalsReader(nil, ok, 8082, "/token")
	if p, isProxy := r.(controller.ProxyTotals); err != nil || !isProxy || p.Port != 8082 || p.TokenFile != "/token" ||
		p.Namespace != ok.Namespace {
		t.Fatalf("got %#v, %v", r, err)
	}
	bad := map[string]func(*controller.EgressProxy, *int, *string){
		"a port out of range": func(_ *controller.EgressProxy, p *int, _ *string) { *p = 70000 },
		"no token file":       func(_ *controller.EgressProxy, _ *int, f *string) { *f = "" },
		"no proxy IP":         func(e *controller.EgressProxy, _ *int, _ *string) { e.IP = "" },
		"no proxy pod labels": func(e *controller.EgressProxy, _ *int, _ *string) { e.PodLabels = nil },
		"a proxy that is bad": func(e *controller.EgressProxy, _ *int, _ *string) { e.IP = "fd00::53" },
		"no proxy namespace":  func(e *controller.EgressProxy, _ *int, _ *string) { e.Namespace = "" },
	}
	for name, change := range bad {
		e, port, file := ok, 8082, "/token"
		change(&e, &port, &file)
		if r, err := egressTotalsReader(nil, e, port, file); err == nil || r != nil {
			t.Errorf("%s: got %v, %v, want an error", name, r, err)
		}
	}
}

func TestLoadStartGuard(t *testing.T) {
	const image, ip = "example.com/koodam:v1", "10.96.0.50"
	got, err := loadStartGuard(true, "team-a,team-b", image, ip)
	if err != nil || got.Image != image || !slices.Equal(got.Namespaces, []string{"team-a", "team-b"}) {
		t.Errorf("got %+v and %v", got, err)
	}
	if got, err := loadStartGuard(false, "team-a", image, ip); err != nil || got.Image != "" {
		t.Errorf("off: got %+v and %v", got, err)
	}
	for _, c := range [][3]string{{"", "", ip}, {"", image, ""}, {"Not_A_Name", image, ip}} {
		if _, err := loadStartGuard(true, c[0], c[1], c[2]); err == nil {
			t.Errorf("%q: got no error", c)
		}
	}
}

// TestMain runs main in place of the tests if runMain is set. Then a test can start the
// binary with flags.
func TestMain(m *testing.M) {
	if os.Getenv(runMain) != "" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const runMain = "KOODAM_TEST_RUN_MAIN"

// A list that is not valid stops the manager. Thus a wrong list never gives an App the default
// record.
func TestBadProtectedApps(t *testing.T) {
	for _, list := range []string{"books", "dev/books,", "dev/*", "dev/shop books"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "--protected-apps="+list)
		cmd.Env = append(os.Environ(), runMain+"=1")
		out, err := cmd.CombinedOutput()
		if _, ok := errors.AsType[*exec.ExitError](err); !ok || !strings.Contains(string(out), "is not namespace/name") {
			t.Errorf("%q: the manager gives %v: %s", list, err, out)
		}
	}
}
