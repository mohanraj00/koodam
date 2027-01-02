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

// Package egress is the egress proxy core. It forwards the calls of the Agent and Workspace pods
// and writes one span for each call. It reads the SNI of a TLS call and does not decrypt it.
package egress

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mohanraj00/koodam/internal/gateway"
	"github.com/mohanraj00/koodam/internal/protect"
	"github.com/mohanraj00/koodam/internal/tenanttoken"
)

// The kinds of a span.
const (
	KindConnect = "connect"
	KindHTTP    = "http"
	KindLLM     = "llm"
	KindTLS     = "tls"
)

// The results of a span.
const (
	ResultOK     = "ok"
	ResultDenied = "denied"
	ResultError  = "error"
)

// The reasons of a denied span.
const (
	reasonPort     = "port"
	reasonAddress  = "address"
	reasonIdentity = "identity"
	reasonNoProxy  = "not a proxy request"
	reasonNoTLS    = "no TLS ClientHello"
	reasonSNI      = "the SNI is not the CONNECT host"
	reasonNoSNI    = "no SNI"
	reasonLimit    = "connection limit"
	// reasonNamespaceLimit tells that the namespace of the source has too many open connections.
	reasonNamespaceLimit = "namespace connection limit"
	reasonIdle           = "idle"
	reasonLife           = "maximum life"
	reasonUpstream       = "upstream"
)

// The typed reasons of a model call that the proxy refuses because of the tenant token. They
// are the reason of the span, and the header ReasonHeader of the answer has them.
const (
	// ReasonTenantTokenNoKey tells that the proxy has no token key for the AppVersion of the pod.
	ReasonTenantTokenNoKey = "TenantTokenNoKey"
	// ReasonTenantTokenMissing tells that the model call of an App pod has no tenant token.
	ReasonTenantTokenMissing = "TenantTokenMissing"
	// ReasonTenantTokenInvalid tells that the token is not a token of the pod.
	ReasonTenantTokenInvalid = "TenantTokenInvalid"
	// ReasonTenantTokenExpired tells that the token is at its end time or after it.
	ReasonTenantTokenExpired = "TenantTokenExpired"
	// ReasonTenantLabelNotASCII tells that the tenant label cannot be the value of a header.
	ReasonTenantLabelNotASCII = "TenantLabelNotASCII"
)

// ReasonHeader gives the typed reason of a tenant token refusal, or of an App key refusal, to
// the caller.
const ReasonHeader = "Koodam-Reason"

// NoTenantCustomer is the customer of a model call of a pod that is not an App pod, when the
// proxy examines tenant tokens. It is a reserved label: no tenant can have it. Thus the code in
// an Agent pod or a Workspace pod cannot make the gateway count its call for a tenant.
const NoTenantCustomer = tenanttoken.NoTenant

// customerHeaders are the headers from which the gateway reads the customer of a model call.
// The gateway reads them before each field of the body. The proxy sets the first one.
var customerHeaders = []string{"X-Litellm-Customer-Id", "X-Litellm-End-User-Id"}

// callerHeader is the header with the caller label of a model call. The hook of the gateway
// reads it and removes it.
const callerHeader = "Koodam-Caller"

// SpanVersion is the version of the span contract in docs/egress-spans.md. An added field keeps
// the version. A removed field, a renamed field or a new meaning of a field changes it.
const SpanVersion = 2

// DefaultIdle is the default of Proxy.Idle. A model stream sends bytes more frequently.
const DefaultIdle = 10 * time.Minute

// DefaultMaxLife is the default of Proxy.MaxLife.
const DefaultMaxLife = 24 * time.Hour

// schemeHTTP is the URL scheme of plain HTTP.
const schemeHTTP = "http"

// LLMPrefix is the path prefix of the reverse route to the gateway.
const LLMPrefix = "/llm/"

// Span is the record of one call. It has no header, no query string and no body. Only an llm span
// has a path, because a plain HTTP path can hold a token (#170). The host and the SNI are text
// from the pod. BytesIn go to the pod, and BytesOut come from the pod.
type Span struct {
	V          int       `json:"v"`
	Time       time.Time `json:"time"`
	DurationMS float64   `json:"durationMs"`
	Source     string    `json:"source"`
	Kind       string    `json:"kind"`
	Method     string    `json:"method,omitempty"`
	Host       string    `json:"host,omitempty"`
	SNI        string    `json:"sni,omitempty"`
	Port       string    `json:"port,omitempty"`
	Path       string    `json:"path,omitempty"`
	Status     int       `json:"status,omitempty"`
	BytesIn    int64     `json:"bytesIn"`
	BytesOut   int64     `json:"bytesOut"`
	Result     string    `json:"result"`
	Reason     string    `json:"reason,omitempty"`

	// The identity of the source pod. Identify fills these fields.
	Namespace string `json:"namespace,omitempty"`
	Pod       string `json:"pod,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Run       string `json:"run,omitempty"`
	User      string `json:"user,omitempty"`
	// App and AppVersion are the pod label values of an App pod. They are not a session.
	App        string `json:"app,omitempty"`
	AppVersion string `json:"appVersion,omitempty"`
	// KeySource is caller for a model call with the provider key of a caller. The name of the
	// provider is the only data about the key.
	KeySource   string `json:"keySource,omitempty"`
	KeyProvider string `json:"keyProvider,omitempty"`
	// Claimed is true if the pod sent a claim header. The span does not hold the value.
	Claimed bool `json:"claimed,omitempty"`
	// Zone is the zone of the install. It is not the zone of the host.
	Zone string `json:"zone,omitempty"`
	// By is the user that started or released a quarantine. Only a control span has it.
	By string `json:"by,omitempty"`
	// RunID is the run ID of an Agent pod, from the env of its agent container. RunBytes is the
	// egress byte total of the run on this proxy after the call. A model call does not count.
	RunID    string `json:"runID,omitempty"`
	RunBytes int64  `json:"runBytes,omitempty"`

	// runCap is the egress byte cap of the run, if capped is true. closeAtCap is true if the proxy
	// closes the open connections of the run at the cap. splitCap is true if each proxy replica
	// applies only its part of the cap. Identify sets them.
	runCap     int64
	capped     bool
	closeAtCap bool
	splitCap   bool
	// conn is the count of the call in the meter. Meter.Open sets it.
	conn *runConn
}

// count adds n bytes of the call to the total of its run, during the copy.
func (sp *Span) count(n int) { sp.conn.count(n) }

// Sink receives each span. Write must be safe for concurrent use.
type Sink interface{ Write(Span) }

// JSONSink writes one JSON line for each span.
type JSONSink struct {
	mu  sync.Mutex
	enc *json.Encoder
	// Protected has the Apps with the record of protected.go. Set it before the first Write.
	Protected protect.Apps
}

// NewJSONSink returns a sink that writes to w, for example os.Stdout.
func NewJSONSink(w io.Writer) *JSONSink { return &JSONSink{enc: json.NewEncoder(w)} }

func (s *JSONSink) Write(sp Span) {
	var record any = sp
	if protects(s.Protected, &sp) {
		record = protectedSpan(&sp)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.enc.Encode(record)
}

var errDenied = errors.New("the address is not permitted")

// Proxy is an http.Handler for CONNECT, for plain HTTP with an absolute URI, and for /llm/.
type Proxy struct {
	// Sink is required.
	Sink Sink
	// Gateway is the target of /llm/. If it is nil, the proxy refuses /llm/.
	Gateway *url.URL
	// HTTPPorts are the permitted plain HTTP ports. The default is 80.
	HTTPPorts []string
	// ConnectPorts are the permitted CONNECT ports. The default is 443.
	ConnectPorts []string
	// HelloTimeout is the time to read the TLS ClientHello. The default is 10 seconds.
	HelloTimeout time.Duration
	// TLSPort is the upstream port of the transparent TLS listener. The default is 443.
	TLSPort string
	// Idle is the time limit with no bytes on a tunnel, a request body or a response. When it
	// ends, the proxy closes the connection. The default is DefaultIdle.
	Idle time.Duration
	// MaxLife is the time limit of a tunnel and of a plain HTTP call, also while bytes move. When
	// it ends, the proxy closes the connection. It does not apply to a model call. The default is
	// DefaultMaxLife.
	MaxLife time.Duration
	// MaxPerNamespace is the limit of the open connections from the pods of one namespace, on each
	// listener. The default is DefaultMaxPerNamespace. NamespaceOf gives the namespace of the pod
	// with a source IP. If it is nil, there is no limit for a namespace.
	MaxPerNamespace int
	NamespaceOf     func(ip string) string
	// Permit returns true for an address that the proxy can dial. The default is IsPublic.
	Permit func(netip.Addr) bool
	// Resolve finds the addresses of a host name. The default is the system resolver.
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	// Identify fills the identity fields of the span before the call. If it returns an error,
	// the proxy refuses the call.
	Identify func(r *http.Request, sp *Span) error
	// TenantKey gives the public key of the tenant token of an AppVersion. If it is not nil, the
	// proxy accepts a model call of an App pod only with a valid tenant token, and each model call
	// of a different pod gets the customer NoTenantCustomer. The key must come from a source that
	// the pod and the users of its namespace cannot write. If it is nil, the proxy examines no
	// tenant token.
	TenantKey func(namespace, appVersion string) (ed25519.PublicKey, bool)
	// SendCaller gives the caller label of the tenant token to the gateway. Set it only if the
	// gateway has the hook that removes the label before the gateway makes its records.
	SendCaller bool
	// AppKeyOwner gives the AppVersion that has the gateway key with this hash. If it is not
	// nil, the proxy refuses a model call with the key of an AppVersion from a pod that is not a
	// pod of that AppVersion. The hash must come from the same source as the key of TenantKey.
	AppKeyOwner func(keyHash string) (namespace, appVersion string, ok bool)
	// SealKey seals the provider key of a caller for the relay after the gateway. If it is nil, the
	// proxy refuses a model call with such a key.
	SealKey func(ctx context.Context, provider, key string) (string, error)
	// Zone is the zone of the install. HostZones has the declared zone of egress hosts. The
	// proxy refuses a host with a declared zone that is not Zone. With no Zone, there is no check.
	Zone      string
	HostZones *HostZones
	// AllowsHost checks the host and port of a call from a bound namespace. If it is nil, the
	// proxy applies no Profile host rules.
	AllowsHost func(namespace, host, port string) bool
	// Quarantine is asked for each identified call. If ok is false, the proxy refuses the call
	// with the reason quarantined. Otherwise the proxy ends the call when stop is called, and it
	// calls done when the call ends. If done gives true, the span of the call gets the result
	// denied and the reason quarantined. If Quarantine is nil, there is no quarantine. See
	// Quarantines.Admit.
	Quarantine func(sp *Span, stop func()) (done func() bool, ok bool)
	// Meter counts the egress bytes of each Agent run during the copy, and refuses a new connection
	// of a run at its cap. For a run that closes at the cap, it also ends the open connections. A
	// model call to the gateway does not count. If Meter is nil, there is no count.
	Meter *RunMeter

	// refusals has a key for each refused source with a span in the last refusalPause.
	refusals sync.Map

	once      sync.Once
	direct    http.RoundTripper
	toGateway http.RoundTripper
}

func (p *Proxy) init() {
	p.once.Do(func() {
		// An upstream that does not answer cannot hold a call without a limit.
		d := newTransport(time.Minute)
		d.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			// The transport can convert an international name to ASCII before it dials.
			if p.outOfZone(host) {
				return nil, errOutOfZone
			}
			return p.dial(ctx, host, port)
		}
		p.direct = d
		// A model can take minutes before the first byte of a long answer.
		p.toGateway = newTransport(10 * time.Minute)
	})
}

// newTransport returns a transport with the values of http.DefaultTransport and no proxy.
func newTransport(header time.Duration) *http.Transport {
	return &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		ResponseHeaderTimeout: header,
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.init()
	start := time.Now()
	sp := Span{V: SpanVersion, Time: start.UTC(), Source: sourceIP(r.RemoteAddr), Method: spanMethod(r.Method), Kind: KindHTTP,
		Host: r.Host}
	switch {
	case r.Method == http.MethodConnect:
		sp.Kind = KindConnect
	case !r.URL.IsAbs() && strings.HasPrefix(r.URL.Path, LLMPrefix):
		sp.Kind, sp.Path = KindLLM, llmPath(r.URL.Path)
	}
	if p.Identify != nil {
		if err := p.Identify(r, &sp); err != nil {
			p.deny(w, &sp, reasonIdentity)
		}
	}
	// A deferred write, so that a call that ReverseProxy stops with a panic also has a span.
	defer func() {
		sp.DurationMS = float64(time.Since(start).Microseconds()) / 1000
		p.Sink.Write(sp)
	}()
	if sp.Result == "" {
		ctx, end, ok := p.admit(r.Context(), &sp)
		defer end()
		if !ok {
			p.deny(w, &sp, ReasonQuarantined)
		}
		r = r.WithContext(ctx)
	}
	if sp.Result == "" && sp.Kind != KindLLM {
		// The context ends when the meter closes the connections of the run at the cap, and at the
		// end of the life of the call.
		ctx, cancel, endLife := p.callContext(r.Context(), &sp)
		defer endLife()
		end, ok := p.Meter.Open(&sp, cancel)
		// This deferred call runs before the span write, so that the span has the run total.
		defer end()
		if !ok {
			p.deny(w, &sp, ReasonEgressBytesCap)
		}
		r = r.WithContext(ctx)
	}
	if sp.Result == "" {
		switch {
		case sp.Kind == KindConnect:
			p.connect(w, r, &sp)
		case sp.Kind == KindLLM && p.Gateway != nil:
			p.llm(w, r, &sp)
		case sp.Kind == KindHTTP && r.URL.IsAbs() && r.URL.Host != "":
			p.forward(w, r, &sp)
		default:
			p.deny(w, &sp, reasonNoProxy)
		}
	}
}

// admit asks Quarantine about the call of sp. The context ends when a quarantine of the pod
// starts. The caller must call end when the call ends, before the span is written. If ok is false,
// the caller must refuse the call.
func (p *Proxy) admit(ctx context.Context, sp *Span) (_ context.Context, end func(), ok bool) {
	if p.Quarantine == nil {
		return ctx, func() {}, true
	}
	ctx, cancel := context.WithCancel(ctx)
	done, ok := p.Quarantine(sp, cancel)
	if !ok {
		cancel()
		return ctx, func() {}, false
	}
	return ctx, func() {
		cancel()
		if done() {
			sp.Result, sp.Reason = ResultDenied, ReasonQuarantined
		}
	}, true
}

// errMaxLife ends the context of a call at its maximum life.
var errMaxLife = errors.New("the call is at its maximum life")

// callContext gives a context for a call that is not a model call. It ends at the maximum life of
// the call, and when cancel is called. The caller must call end before the span is written: it
// records the end of the life in sp.
func (p *Proxy) callContext(ctx context.Context, sp *Span) (_ context.Context, cancel, end func()) {
	life := p.MaxLife
	if life <= 0 {
		life = DefaultMaxLife
	}
	ctx, cancel = context.WithTimeoutCause(ctx, life, errMaxLife)
	return ctx, cancel, func() {
		if errors.Is(context.Cause(ctx), errMaxLife) {
			sp.Result, sp.Reason = ResultError, reasonLife
		}
		cancel()
	}
}

// deny refuses a call. The server closes the connection after the answer, so a refused caller does
// not hold a place of the listener.
func (p *Proxy) deny(w http.ResponseWriter, sp *Span, reason string) {
	w.Header().Set("Connection", "close")
	sp.Result, sp.Reason, sp.Status = ResultDenied, reason, http.StatusForbidden
	http.Error(w, "egress denied: "+reason, http.StatusForbidden)
}

// connect checks the port and the address, then reads the TLS ClientHello and refuses a
// ClientHello with a different SNI. Then it copies the bytes in the 2 directions.
func (p *Proxy) connect(w http.ResponseWriter, r *http.Request, sp *Span) {
	// The request target is the authority of a CONNECT, not the Host header.
	sp.Host = r.URL.Host
	host, port, err := net.SplitHostPort(r.URL.Host)
	sp.Port = port
	if err != nil || !slices.Contains(orDefault(p.ConnectPorts, "443"), port) {
		p.deny(w, sp, reasonPort)
		return
	}
	if reason := p.hostRefusal(sp.Namespace, host, port); reason != "" {
		p.deny(w, sp, reason)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		sp.Result, sp.Reason, sp.Status = ResultError, "no hijack", http.StatusInternalServerError
		http.Error(w, "egress error", http.StatusInternalServerError)
		return
	}
	upstream, err := p.dial(r.Context(), host, port)
	if err != nil {
		p.dialFailed(w, sp, err)
		return
	}
	defer func() { _ = upstream.Close() }()
	client, buf, err := hj.Hijack()
	if err != nil {
		sp.Result, sp.Reason = ResultError, "hijack"
		return
	}
	defer func() { _ = client.Close() }()
	// A hijacked connection does not end with the context. A quarantine ends the context.
	defer context.AfterFunc(r.Context(), func() { _ = client.Close(); _ = upstream.Close() })()
	sp.Status = http.StatusOK
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		sp.Result, sp.Reason = ResultError, "client write"
		return
	}
	hello, ok := p.clientHello(client, buf.Reader, sp)
	if !ok {
		return
	}
	// A client sends no SNI for an IP address. For a name, the SNI must be that name, so that the
	// TLS name is the name that the proxy checked.
	want := strings.TrimSuffix(host, ".")
	if _, err := netip.ParseAddr(host); err == nil {
		want = ""
	}
	if !strings.EqualFold(strings.TrimSuffix(sp.SNI, "."), want) {
		sp.Result, sp.Reason = ResultDenied, reasonSNI
		return
	}
	if _, err := upstream.Write(hello); err != nil {
		sp.Result, sp.Reason = ResultError, "upstream write"
		return
	}
	sp.count(len(hello))
	sp.BytesIn, sp.BytesOut = pipe(client, buf.Reader, upstream, p.idle(), sp.conn)
	sp.BytesOut += int64(len(hello))
	sp.Result = ResultOK
}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, sp *Span) {
	sp.Host = r.URL.Host
	port := r.URL.Port()
	if port == "" {
		port = "80"
	}
	sp.Port = port
	if r.URL.Scheme != schemeHTTP || !slices.Contains(orDefault(p.HTTPPorts, "80"), port) {
		p.deny(w, sp, reasonPort)
		return
	}
	// The transport can reuse an upstream connection for a call from a different namespace.
	if reason := p.hostRefusal(sp.Namespace, r.URL.Hostname(), port); reason != "" {
		p.deny(w, sp, reason)
		return
	}
	// The Rewrite keeps the absolute URL, and the Host header is the URL host. ReverseProxy removes
	// the hop-by-hop headers, for example Proxy-Authorization, and adds no X-Forwarded-For.
	p.reverse(w, r, sp, p.direct, func(pr *httputil.ProxyRequest) { pr.Out.Host = "" })
}

func (p *Proxy) llm(w http.ResponseWriter, r *http.Request, sp *Span) {
	sp.Host = p.Gateway.Host
	sp.Port = p.Gateway.Port()
	if sp.Port == "" {
		sp.Port = map[string]string{schemeHTTP: "80", "https": "443"}[p.Gateway.Scheme]
	}
	if reason := p.appKeyReason(r, sp); reason != "" {
		w.Header().Set(ReasonHeader, reason)
		p.deny(w, sp, reason)
		return
	}
	customer, caller, ok := p.customerOf(w, r, sp)
	if !ok {
		return
	}
	sealed, provider, ok := p.callerKey(w, r, sp)
	if !ok {
		return
	}
	// The gateway key header passes through. The span has no header.
	p.reverse(w, r, sp, p.toGateway, func(pr *httputil.ProxyRequest) {
		root := strings.TrimSuffix(LLMPrefix, "/")
		pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, root)
		pr.Out.URL.RawPath = strings.TrimPrefix(pr.In.URL.RawPath, root)
		pr.SetURL(p.Gateway)
		// The gateway never gets the token.
		pr.Out.Header.Del(tenanttoken.Header)
		// The pod cannot select the caller.
		pr.Out.Header.Del(callerHeader)
		if caller != "" {
			pr.Out.Header.Set(callerHeader, caller)
		}
		setCallerKey(pr.Out.Header, sealed, provider)
		// A Connection header of the pod can name the customer header, and ReverseProxy removes
		// such a header before this function. Thus the header of the proxy is set here, after
		// that removal, and the pod cannot remove it.
		if customer != "" {
			for _, h := range customerHeaders {
				pr.Out.Header.Del(h)
			}
			pr.Out.Header.Set(customerHeaders[0], customer)
		}
	})
}

// customerOf returns the customer ID from the namespace of the App pod and the tenant label of
// the verified token, and the caller label for the gateway. A refusal returns false. Other pods
// get NoTenantCustomer. When token checks are off, the empty ID lets the customer headers pass
// through.
func (p *Proxy) customerOf(w http.ResponseWriter, r *http.Request, sp *Span) (customer, caller string, ok bool) {
	if p.TenantKey == nil {
		return "", "", true
	}
	if sp.App == "" {
		return NoTenantCustomer, "", true
	}
	token := r.Header.Get(tenanttoken.Header)
	var tenant string
	reason := ""
	if key, found := p.TenantKey(sp.Namespace, sp.AppVersion); !found {
		reason = ReasonTenantTokenNoKey
	} else if token == "" {
		reason = ReasonTenantTokenMissing
	} else {
		var err error
		tenant, caller, err = tenanttoken.Verify(key, token, time.Now())
		switch {
		case errors.Is(err, tenanttoken.ErrExpired):
			reason = ReasonTenantTokenExpired
		case err != nil:
			reason = ReasonTenantTokenInvalid
		case !headerText(tenant):
			reason = ReasonTenantLabelNotASCII
		case tenant == NoTenantCustomer:
			// No claim can give the reserved label to a tenant.
			reason = ReasonTenantTokenInvalid
		}
	}
	if reason != "" {
		w.Header().Set(ReasonHeader, reason)
		p.deny(w, sp, reason)
		return "", "", false
	}
	// The gateway gets no label that a header would change. Then the hook refuses the call if the
	// tenant has limits for its callers.
	if !p.SendCaller || !headerText(caller) {
		caller = ""
	}
	return gateway.TenantCustomerID(sp.Namespace, tenant), caller, true
}

// headerText is true for a label that a header can hold with no change: visible ASCII
// characters, with spaces only between them. The gateway removes a space at the start and at
// the end of the value, and a different character can change on the way to the gateway.
func headerText(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < ' ' || s[i] > '~' {
			return false
		}
	}
	return s != "" && s == strings.TrimSpace(s)
}

func (p *Proxy) reverse(w http.ResponseWriter, r *http.Request, sp *Span, rt http.RoundTripper,
	rewrite func(*httputil.ProxyRequest)) {
	// The request body, the response body and the response writes each record the activity. If
	// no byte moves for p.idle(), or at the maximum life, the call ends: the context stops the
	// upstream, and the past deadlines stop a blocked read or write on the pod connection.
	var (
		a     activity
		fired atomic.Bool
	)
	call := r.Context()
	ctx, cancel := context.WithCancel(call)
	defer cancel()
	rc := http.NewResponseController(w)
	idle := p.idle()
	stop := a.watch(call, idle, func() {
		fired.Store(true)
		cancel()
		now := time.Now()
		_ = rc.SetReadDeadline(now)
		_ = rc.SetWriteDeadline(now)
	})
	defer stop()
	r = r.WithContext(ctx)
	// A model call has no count in the meter. Then sp.conn is nil, and count does nothing.
	cw := &countWriter{ResponseWriter: w, a: &a, conn: sp.conn}
	body := &countReader{ReadCloser: r.Body, a: &a, conn: sp.conn}
	r.Body = body
	var upgrade *upgradeBody
	rp := &httputil.ReverseProxy{
		Rewrite: rewrite, Transport: rt,
		ModifyResponse: func(resp *http.Response) error {
			resp.Body = activeBody(resp.Body, &a)
			// After a 101 answer, ReverseProxy copies between the pod connection and this body.
			// These bytes do not go through cw and body.
			if rw, ok := resp.Body.(io.ReadWriteCloser); ok && resp.StatusCode == http.StatusSwitchingProtocols {
				upgrade = &upgradeBody{ReadWriteCloser: rw, conn: sp.conn}
				resp.Body = upgrade
			}
			return nil
		},
		// The gateway streams the tokens. Each write goes to the pod at once.
		FlushInterval: -1,
		// The error text can hold the URL with its query string. Thus the proxy does not log it.
		ErrorLog: log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			p.dialFailed(w, sp, err)
		},
	}
	defer func() {
		// After the stop, fire cannot change the deadlines of a later call on this connection.
		stop()
		if !fired.Load() {
			// After the handler, the server can drain the rest of the body and flush the
			// response. These deadlines put a limit on that work. After the response, the server
			// removes the write deadline and sets a new read deadline for the next request.
			d := time.Now().Add(idle)
			if end, ok := call.Deadline(); ok && end.Before(d) {
				d = end
			}
			_ = rc.SetReadDeadline(d)
			_ = rc.SetWriteDeadline(d)
		}
		// If fire ran, the past deadlines stay, and the server closes the connection.
		sp.BytesIn, sp.BytesOut = cw.n, body.n.Load()
		if upgrade != nil {
			sp.BytesIn += upgrade.in.Load()
			sp.BytesOut += upgrade.out.Load()
		}
		v := recover()
		switch {
		case fired.Load() && sp.Result != ResultDenied:
			sp.Result, sp.Reason, sp.Status = ResultError, reasonIdle, cw.status
		case v != nil:
			// ReverseProxy stops the response with a panic if the body copy fails after the
			// headers.
			sp.Result, sp.Reason, sp.Status = ResultError, reasonUpstream, cw.status
		case sp.Result == "":
			sp.Result, sp.Status = ResultOK, cw.status
		}
		if v != nil {
			panic(v)
		}
	}()
	rp.ServeHTTP(cw, r)
}

func (p *Proxy) dialFailed(w http.ResponseWriter, sp *Span, err error) {
	if errors.Is(err, errDenied) {
		p.deny(w, sp, reasonAddress)
		return
	}
	if errors.Is(err, errOutOfZone) {
		p.deny(w, sp, ReasonOutOfZone)
		return
	}
	// The reason is fixed text. The error text can hold a URL.
	sp.Result, sp.Reason, sp.Status = ResultError, reasonUpstream, http.StatusBadGateway
	http.Error(w, "egress error", http.StatusBadGateway)
}

// dial resolves host and dials the first address. It refuses the call if one address is not
// permitted. It dials the checked address, thus a second name lookup cannot change it.
func (p *Proxy) dial(ctx context.Context, host, port string) (net.Conn, error) {
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else if p.Resolve != nil {
		addrs, err = p.Resolve(ctx, host)
		if err != nil {
			return nil, err
		}
	} else if addrs, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host); err != nil {
		return nil, err
	}
	permit := p.Permit
	if permit == nil {
		permit = IsPublic
	}
	if len(addrs) == 0 {
		return nil, errors.New("no address")
	}
	for _, a := range addrs {
		if !permit(a.Unmap()) {
			return nil, errDenied
		}
	}
	// One limit for all the addresses of the name.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	d := net.Dialer{Timeout: 10 * time.Second}
	var err error
	for _, a := range addrs {
		var c net.Conn
		if c, err = d.DialContext(ctx, "tcp", net.JoinHostPort(a.Unmap().String(), port)); err == nil {
			return c, nil
		}
	}
	return nil, err
}

var (
	sharedAddress = netip.MustParsePrefix("100.64.0.0/10")
	// A dial to 0.0.0.0/8 can go to the local host.
	thisNetwork = netip.MustParsePrefix("0.0.0.0/8")
)

// IsPublic is false for a loopback, private, link-local, multicast, unspecified, shared
// (100.64.0.0/10) or 0.0.0.0/8 address.
func IsPublic(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsGlobalUnicast() && !a.IsPrivate() && !a.IsLinkLocalUnicast() &&
		!sharedAddress.Contains(a) && !thisNetwork.Contains(a)
}

// clientHello reads the TLS ClientHello from r in the HelloTimeout and sets sp.SNI. If it cannot
// read a ClientHello, it sets the result of sp and returns false.
func (p *Proxy) clientHello(c net.Conn, r io.Reader, sp *Span) ([]byte, bool) {
	timeout := p.HelloTimeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	_ = c.SetReadDeadline(time.Now().Add(timeout))
	hello, sni, isTLS, readErr := readHello(c, r)
	_ = c.SetReadDeadline(time.Time{})
	sp.SNI = sni
	var ne net.Error
	switch {
	case !isTLS && errors.As(readErr, &ne) && ne.Timeout():
		sp.Result, sp.Reason = ResultError, "hello timeout"
		return nil, false
	case !isTLS:
		sp.Result, sp.Reason = ResultDenied, reasonNoTLS
		return nil, false
	}
	return hello, true
}

// readHello reads the TLS ClientHello from r and returns its bytes and its SNI. It does not
// decrypt. isTLS is false if the bytes are not a ClientHello. err is the last read error.
func readHello(c net.Conn, r io.Reader) (hello []byte, sni string, isTLS bool, err error) {
	rc := &recordConn{Conn: c, r: r}
	_ = tls.Server(rc, &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		sni, isTLS = h.ServerName, true
		return nil, errDenied
	}}).Handshake()
	return rc.buf, sni, isTLS, rc.err
}

// recordConn keeps a copy of the bytes that it reads, and it cannot write.
type recordConn struct {
	net.Conn
	r   io.Reader
	buf []byte
	err error
}

func (c *recordConn) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.buf = append(c.buf, b[:n]...)
	if err != nil {
		c.err = err
	}
	return n, err
}

func (c *recordConn) Write([]byte) (int, error) { return 0, net.ErrClosed }

// pipe copies in the 2 directions. When one direction ends, it closes the 2 connections, so
// that an idle peer cannot keep the other copy and its goroutine.
// The meter counts the bytes of each write in conn. If conn is nil, there is no count.
func pipe(client net.Conn, fromClient io.Reader, upstream net.Conn, idle time.Duration, conn *runConn) (in, out int64) {
	// If no byte moves in the 2 directions for idle, close the 2 connections.
	var a activity
	defer a.watch(context.Background(), idle, func() {
		_ = upstream.Close()
		_ = client.Close()
	})()
	done := make(chan int64, 1)
	go func() {
		n, _ := io.Copy(meteredWriter{upstream, conn}, &activeReader{Reader: fromClient, a: &a})
		_ = upstream.Close()
		_ = client.Close()
		done <- n
	}()
	in, _ = io.Copy(meteredWriter{client, conn}, &activeReader{Reader: upstream, a: &a})
	_ = upstream.Close()
	_ = client.Close()
	return in, <-done
}

// meteredWriter counts the bytes of each write in conn, and writes nothing after the meter stopped
// conn. It has no ReadFrom, so io.Copy writes at most copyChunk bytes at one time.
type meteredWriter struct {
	io.Writer
	conn *runConn
}

func (w meteredWriter) Write(b []byte) (int, error) {
	if w.conn.stopped() {
		return 0, errEgressCap
	}
	n, err := w.Writer.Write(b)
	w.conn.count(n)
	return n, err
}

func (p *Proxy) idle() time.Duration {
	if p.Idle > 0 {
		return p.Idle
	}
	return DefaultIdle
}

// llmRoutes are the gateway routes that the model clients call. A span holds one of these routes,
// or LLMPrefix for a different path, because the pod chooses the path and it can hold a key (#170).
var llmRoutes = map[string]bool{
	"/llm/v1/messages":              true,
	"/llm/v1/messages/count_tokens": true,
	"/llm/v1/chat/completions":      true,
	"/llm/v1/completions":           true,
	"/llm/v1/responses":             true,
	"/llm/v1/embeddings":            true,
	"/llm/v1/models":                true,
}

// llmPath returns the path for an llm span.
func llmPath(path string) string {
	if llmRoutes[path] {
		return path
	}
	return LLMPrefix
}

// MethodOther is the span method for a method that is not standard.
const MethodOther = "OTHER"

// spanMethod returns the method for a span. The pod chooses the method, thus a method that is not
// a standard method becomes MethodOther, because it can be a key (#170).
func spanMethod(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace:
		return m
	}
	return MethodOther
}

func sourceIP(remote string) string {
	if ap, err := netip.ParseAddrPort(remote); err == nil {
		return ap.Addr().Unmap().String()
	}
	return remote
}

func orDefault(s []string, def string) []string {
	if len(s) == 0 {
		return []string{def}
	}
	return s
}

type countWriter struct {
	http.ResponseWriter
	status int
	n      int64
	a      *activity
	// conn is the count of the call in the meter. It is nil for a call with no count.
	conn *runConn
}

func (w *countWriter) WriteHeader(code int) {
	// A 1xx status is not the final status.
	if w.status == 0 && code >= http.StatusOK {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *countWriter) Write(b []byte) (int, error) {
	if w.conn.stopped() {
		return 0, errEgressCap
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.n += int64(n)
	if n > 0 {
		w.a.touch()
		w.conn.count(n)
	}
	return n, err
}

func (w *countWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush keeps a streamed answer of the gateway streamed.
func (w *countWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// countReader counts the request body. The transport can read the body in a different goroutine,
// thus n is atomic.
type countReader struct {
	io.ReadCloser
	n atomic.Int64
	a *activity
	// conn is the count of the call in the meter. It is nil for a call with no count.
	conn *runConn
}

func (r *countReader) Read(b []byte) (int, error) {
	if r.conn.stopped() {
		return 0, errEgressCap
	}
	n, err := r.ReadCloser.Read(b[:min(len(b), copyChunk)])
	r.n.Add(int64(n))
	if n > 0 {
		r.a.touch()
		r.conn.count(n)
	}
	return n, err
}

// upgradeBody is the upstream connection after a 101 answer. It counts the bytes in the 2
// directions: in go to the pod, and out come from the pod.
type upgradeBody struct {
	io.ReadWriteCloser
	in, out atomic.Int64
	conn    *runConn
}

func (u *upgradeBody) Read(b []byte) (int, error) {
	if u.conn.stopped() {
		return 0, errEgressCap
	}
	n, err := u.ReadWriteCloser.Read(b[:min(len(b), copyChunk)])
	u.in.Add(int64(n))
	u.conn.count(n)
	return n, err
}

func (u *upgradeBody) Write(b []byte) (int, error) {
	if u.conn.stopped() {
		return 0, errEgressCap
	}
	n, err := u.ReadWriteCloser.Write(b)
	u.out.Add(int64(n))
	u.conn.count(n)
	return n, err
}
