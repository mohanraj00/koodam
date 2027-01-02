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

// Command egress-proxy is the egress proxy and the DNS server of the Agent and Workspace pods.
// It writes one JSON line for each span to stdout. It finds the pod of a call from the source IP,
// so it needs get, list and watch on pods. It reads no credential. With --totals-listen, it serves
// the egress byte totals of the runs to one user, and it needs create on tokenreviews.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/netutil"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/mohanraj00/koodam/internal/callerkey"
	"github.com/mohanraj00/koodam/internal/egress"
	"github.com/mohanraj00/koodam/internal/protect"
)

// maxConns is the limit of the open connections on each HTTP listener of the proxy.
const maxConns = 1024

// limit applies maxConns, and the limits of the proxy for each source IP and each namespace, to ln.
// A connection over the limit of its source or its namespace does not hold a place in maxConns.
func limit(p *egress.Proxy, ln net.Listener) net.Listener {
	return netutil.LimitListener(p.Limit(ln), maxConns)
}

func main() {
	if err := run(); err != nil {
		slog.Error("the egress proxy stopped", "error", err)
		os.Exit(1)
	}
}

// syncCaches fills the pod index, the quarantines, the Profile host rules and, if they are on,
// the tenant keys. It returns when each cache is in sync. The quarantines need get, list and
// watch on holds and profiles.
func syncCaches(ctx context.Context, cfg *rest.Config, cs kubernetes.Interface, p *egress.Proxy,
	pods *egress.PodIndex, namespaces []string, tenantTokens bool) error {
	if err := pods.Watch(ctx, cs, 0, namespaces...); err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	// The quarantines are in sync before the first call, so that a restart does not open a
	// quarantined pod.
	q := egress.NewQuarantines()
	q.Sink = p.Sink
	if err := q.Watch(ctx, dyn, 0); err != nil {
		return err
	}
	p.Quarantine = q.Admit
	p.AllowsHost = q.AllowsHost
	if tenantTokens {
		// The keys are in sync before the first call. With no key, the proxy refuses a model call
		// of an App pod.
		keys := egress.NewTenantKeys()
		if err := keys.Watch(ctx, dyn, 0, namespaces...); err != nil {
			return err
		}
		p.TenantKey = keys.Key
		p.AppKeyOwner = keys.KeyOwner
	}
	return nil
}

// checkLimits refuses a limit that would switch off a limit of the proxy or refuse each call.
func checkLimits(replicas, perNamespace int, maxLife time.Duration) error {
	if replicas < 1 {
		return errors.New("--replicas must be 1 or more")
	}
	if perNamespace < 1 || perNamespace > maxConns {
		return fmt.Errorf("--max-connections-per-namespace must be from 1 to %d", maxConns)
	}
	if maxLife <= 0 {
		return errors.New("--max-life must be more than 0")
	}
	return nil
}

// checkCaller refuses to send the caller label with no check of the tenant tokens. The label comes
// from the token.
func checkCaller(sendCaller, tenantTokens bool) error {
	if sendCaller && !tenantTokens {
		return errors.New("--send-caller needs --tenant-tokens")
	}
	return nil
}

// setGateway sets the gateway, and the relay for the provider key of a caller. Each can be empty.
func setGateway(p *egress.Proxy, gateway, relay string) error {
	if gateway != "" {
		u, err := parseGateway(gateway)
		if err != nil {
			return err
		}
		p.Gateway = u
	}
	if relay != "" {
		u, err := parseGateway(relay)
		if err != nil {
			return fmt.Errorf("--caller-key-relay: %w", err)
		}
		p.SealKey = callerkey.NewSource(u.String()).Seal
	}
	return nil
}

// newSink gives back the sink of the spans and the error log of the HTTP servers. The server writes
// the address of a pod in some errors, so with a protected App, the error log writes nothing. With
// no protected App, it is nil, which is the default log.
func newSink(protectedApps string) (*egress.JSONSink, *log.Logger, error) {
	apps, err := protect.Parse(protectedApps)
	if err != nil {
		return nil, nil, fmt.Errorf("--protected-apps: %w", err)
	}
	sink := egress.NewJSONSink(os.Stdout)
	sink.Protected = apps
	if !apps.Any() {
		return sink, nil, nil
	}
	return sink, log.New(io.Discard, "", 0), nil
}

func run() error {
	listen := flag.String("listen", ":3128", "the address of the proxy")
	probe := flag.String("probe-address", ":8081", "the address of /healthz and /readyz")
	gateway := flag.String("gateway-url", "", "the target of /llm/. If it is empty, the proxy refuses /llm/")
	httpPorts := flag.String("http-ports", "80", "the permitted plain HTTP ports, separated by commas")
	connectPorts := flag.String("connect-ports", "443", "the permitted CONNECT ports, separated by commas")
	namespaces := flag.String("namespaces", "", "the pod namespaces, separated by commas. Empty is all")
	syncTimeout := flag.Duration("sync-timeout", 2*time.Minute, "the time limit of the first pod cache sync")
	policyTest := flag.String("policy-test-address", "",
		"the address that accepts and closes each connection, for the start guard of the gate pods. Empty is off")
	forbiddenTest := flag.String("forbidden-test-address", "", "the address that accepts and closes each "+
		"connection, and that the policy of each guarded pod forbids. Empty is off")
	dnsListen := flag.String("dns-listen", ":5353", "the UDP and TCP address of the DNS responder")
	answerIP := flag.String("answer-ip", "",
		"the IPv4 address in the DNS answers. If it is empty, the DNS responder is off")
	clusterDNS := flag.String("cluster-dns", "kube-dns.kube-system.svc.cluster.local:53",
		"the host:port of the cluster DNS")
	clusterDomain := flag.String("cluster-domain", "cluster.local", "the cluster domain")
	tlsListen := flag.String("tls-listen", ":8443", "the address of the transparent TLS listener")
	httpListen := flag.String("http-listen", ":8080", "the address of the transparent HTTP listener")
	tenantTokens := flag.Bool("tenant-tokens", false,
		"accept a model call of an App pod only with a tenant token of its AppVersion, and give each "+
			"model call of a different pod the reserved customer. Refuse the gateway key of an "+
			"AppVersion from a pod of a different owner. The proxy then reads the AppVersions of the "+
			"named namespaces")
	sendCaller := flag.Bool("send-caller", false,
		"give the caller label of the tenant token to the gateway. It needs --tenant-tokens and a gateway "+
			"with the caller hook")
	keyRelay := flag.String("caller-key-relay", "",
		"the URL of the relay for the provider key of a caller. Empty: the proxy refuses a call with such a key")
	idle := flag.Duration("idle-timeout", egress.DefaultIdle,
		"the time limit with no bytes on a tunnel, a request body or a response")
	maxLife := flag.Duration("max-life", egress.DefaultMaxLife,
		"the time limit of a tunnel and of a plain HTTP call, also while bytes move. It does not apply to a model call")
	perNamespace := flag.Int("max-connections-per-namespace", egress.DefaultMaxPerNamespace,
		"the limit of the open connections from the pods of one namespace on each listener, from 1 to 1024")
	zone := flag.String("zone", "", "the zone of the install, in each span. Empty: the install has no zone")
	hostZones := flag.String("host-zones", "",
		"the declared zone of egress hosts, as host=zone pairs separated by commas. A host can start with *.")
	totalsListen := flag.String("totals-listen", "",
		"the private address of the egress byte totals of the runs. If it is empty, the totals server is off")
	totalsUser := flag.String("totals-user", "",
		"the only user that can read the totals, for example system:serviceaccount:<namespace>:<name>")
	totalsAudience := flag.String("totals-audience", egress.TotalsAudience,
		"the audience that the token of a totals request must have")
	replicas := flag.Int("replicas", 1,
		"the count of the proxy replicas. For a run that divides its egress byte cap between the replicas, "+
			"each replica applies the cap divided by this count")
	protectedApps := flag.String("protected-apps", "",
		"the Apps with the protected record, as namespace/name, separated by commas. Empty is none")
	flag.Parse()
	sink, errorLog, err := newSink(*protectedApps)
	if *totalsListen != "" && (*totalsUser == "" || *totalsAudience == "") {
		return errors.New("--totals-listen needs --totals-user and --totals-audience")
	}
	if err := errors.Join(err, checkLimits(*replicas, *perNamespace, *maxLife),
		checkCaller(*sendCaller, *tenantTokens)); err != nil {
		return err
	}

	var dns *egress.Resolver
	proxyIP, _ := netip.ParseAddr(*answerIP)
	if *answerIP != "" {
		if !proxyIP.Is4() {
			return errors.New("--answer-ip must be an IPv4 address")
		}
		dns = &egress.Resolver{Answer: proxyIP, ClusterDNS: *clusterDNS, ClusterDomain: *clusterDomain}
	}

	apiIP, _ := netip.ParseAddr(os.Getenv("KUBERNETES_SERVICE_HOST"))
	p := &egress.Proxy{
		SendCaller:   *sendCaller,
		Sink:         sink,
		HTTPPorts:    list(*httpPorts),
		ConnectPorts: list(*connectPorts),
		Idle:         *idle,
		MaxLife:      *maxLife, MaxPerNamespace: *perNamespace,
		Permit: permitPublic(apiIP, proxyIP),
		Meter:  egress.NewRunMeter(),
	}
	p.Meter.Replicas = *replicas
	if err := setZone(p, *zone, *hostZones); err != nil {
		return err
	}
	if err := setGateway(p, *gateway, *keyRelay); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var ready atomic.Bool
	serveErr := make(chan error, 4)
	probes := &http.Server{Addr: *probe, Handler: probeMux(&ready), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := probes.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- fmt.Errorf("the probe server: %w", err)
			stop()
		}
	}()
	closeTests, err := servePolicyTests(ctx, *policyTest, *forbiddenTest)
	if err != nil {
		return err
	}
	defer closeTests()

	cfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("the cluster config: %w", err)
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	pods := egress.NewPodIndex()
	// The meter keeps the total of a run while the run has a pod, and for the TTL after its last pod
	// leaves. The proxy serves no call yet.
	p.Meter.Active, pods.RunGone = pods.HasRun, p.Meter.Gone
	synced := make(chan error, 1)
	go func() { synced <- syncCaches(ctx, cfg, cs, p, pods, list(*namespaces), *tenantTokens) }()
	select {
	case err := <-synced:
		if err != nil {
			return errors.Join(err, firstError(serveErr))
		}
	case <-time.After(*syncTimeout):
		// For example, the RBAC refuses the pod watch. A restart shows the problem.
		return errors.New("the pod, Hold, Profile or AppVersion caches did not sync in the time limit")
	}
	p.Identify, p.NamespaceOf = pods.Identify, pods.Namespace

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	if dns != nil {
		if err := serveDNS(ctx, dns, *dnsListen, serveErr, stop); err != nil {
			return err
		}
	}
	tlsLn, err := net.Listen("tcp", *tlsListen)
	if err != nil {
		return err
	}
	tlsDone := make(chan struct{})
	go func() {
		defer close(tlsDone)
		if err := p.ServeTLS(ctx, tlsLn); err != nil {
			serveErr <- fmt.Errorf("the TLS listener: %w", err)
			stop()
		}
	}()
	httpLn, err := net.Listen("tcp", *httpListen)
	if err != nil {
		return err
	}
	var totals *http.Server
	if *totalsListen != "" {
		reviewer := egress.TokenReviewer{Reviews: cs.AuthenticationV1().TokenReviews(), Audience: *totalsAudience,
			User: *totalsUser}
		totals = &http.Server{Addr: *totalsListen, Handler: p.Meter.Handler(reviewer.Authorize),
			ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
		totalsLn, err := net.Listen("tcp", *totalsListen)
		if err != nil {
			return err
		}
		go func() {
			if err := totals.Serve(netutil.LimitListener(totalsLn, 16)); !errors.Is(err, http.ErrServerClosed) {
				serveErr <- fmt.Errorf("the totals server: %w", err)
				stop()
			}
		}()
	}
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 90 * time.Second,
		ErrorLog: errorLog}
	transparent := &http.Server{Handler: p.Transparent(), ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout: 90 * time.Second, ErrorLog: errorLog}
	go func() {
		if err := transparent.Serve(limit(p, httpLn)); !errors.Is(err, http.ErrServerClosed) {
			serveErr <- fmt.Errorf("the HTTP listener: %w", err)
			stop()
		}
	}()
	ready.Store(true)
	slog.Info("the egress proxy is ready", "address", ln.Addr().String())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		ready.Store(false)
		shutdown(srv)
		shutdown(transparent)
		if totals != nil {
			shutdown(totals)
		}
		shutdown(probes)
	}()
	if err := srv.Serve(limit(p, ln)); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// Serve returns when the shutdown starts. Wait until the open calls end and the TLS
	// listener writes its last spans.
	<-stopped
	<-tlsDone
	return firstError(serveErr)
}

// serveDNS starts the DNS responder on UDP and TCP. If it stops before ctx ends, it sends the
// error to errs and calls stop.
func serveDNS(ctx context.Context, r *egress.Resolver, addr string, errs chan<- error, stop func()) error {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		_ = pc.Close()
		return err
	}
	for _, serve := range []func() error{
		func() error { return r.ServeUDP(ctx, pc) },
		func() error { return r.ServeTCP(ctx, ln) },
	} {
		go func() {
			if err := serve(); err != nil {
				errs <- fmt.Errorf("the DNS responder: %w", err)
				stop()
			}
		}()
	}
	return nil
}

// shutdown stops a server. It waits at most 5 seconds for the open calls.
func shutdown(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

// firstError returns the error in errs, or nil if errs is empty.
func firstError(errs <-chan error) error {
	select {
	case err := <-errs:
		return err
	default:
		return nil
	}
}

// permitPublic refuses the API service and proxy addresses, including if they are public.
func permitPublic(apiIP, proxyIP netip.Addr) func(netip.Addr) bool {
	apiIP = apiIP.Unmap().WithZone("")
	proxyIP = proxyIP.Unmap().WithZone("")
	return func(addr netip.Addr) bool {
		addr = addr.Unmap().WithZone("")
		return egress.IsPublic(addr) && addr != apiIP && addr != proxyIP
	}
}

// setZone gives the zone of the install and the declared zone of the egress hosts to the proxy.
// With a zone, each span has the zone. The declared zones need the zone of the install, because
// the proxy has no zone to compare them with.
func setZone(p *egress.Proxy, zone, hostZones string) error {
	if zone != "" {
		if errs := validation.IsDNS1123Label(zone); len(errs) > 0 {
			return fmt.Errorf("--zone is not valid: %s", strings.Join(errs, "; "))
		}
	}
	hosts, err := egress.ParseHostZones(hostZones)
	if err != nil {
		return fmt.Errorf("--host-zones: %w", err)
	}
	if hosts.Len() > 0 && zone == "" {
		return errors.New("--host-zones needs --zone")
	}
	if zone != "" {
		p.Zone, p.HostZones, p.Sink = zone, hosts, egress.ZoneSink{Sink: p.Sink, Zone: zone}
	}
	return nil
}

// parseGateway returns the /llm/ target. The URL is a flag value, so it must hold no credential.
func parseGateway(v string) (*url.URL, error) {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("--gateway-url must be an http or https URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("--gateway-url must have no user info, no query and no fragment")
	}
	return u, nil
}

// servePolicyTests opens the two test ports of the start guard. The guard starts the pod when the
// permitted port answers and the forbidden port does not. Thus the forbidden port opens first, and it
// stays open until the caller closes it, after each port that a policy permits. The permitted port
// closes when ctx ends. An empty address gives no port.
func servePolicyTests(ctx context.Context, permitted, forbidden string) (func(), error) {
	done := func() {}
	if forbidden != "" {
		ln, err := servePolicyTest(forbidden)
		if err != nil {
			return nil, err
		}
		done = func() { _ = ln.Close() }
	}
	if permitted != "" {
		ln, err := servePolicyTest(permitted)
		if err != nil {
			done()
			return nil, err
		}
		context.AfterFunc(ctx, func() { _ = ln.Close() })
	}
	return done, nil
}

// servePolicyTest listens on addr. It accepts each connection and closes it immediately, with no read
// and no answer. Thus a pod cannot hold a connection open, and it cannot use the memory of the proxy.
func servePolicyTest(addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("the policy test port: %w", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			switch {
			case err == nil:
				_ = c.Close()
			case errors.Is(err, net.ErrClosed):
				return
			default:
				// For example, no file descriptor is free.
				time.Sleep(50 * time.Millisecond)
			}
		}
	}()
	return ln, nil
}

// probeMux returns 200 on /healthz, and 200 on /readyz when ready is true.
func probeMux(ready *atomic.Bool) *http.ServeMux {
	m := http.NewServeMux()
	m.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	m.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return m
}

// list splits a value at the commas and removes the empty items.
func list(v string) []string {
	var out []string
	for s := range strings.SplitSeq(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}
