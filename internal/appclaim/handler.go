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

package appclaim

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mohanraj00/koodam/internal/protect"
	"github.com/mohanraj00/koodam/internal/tenanttoken"
)

const (
	// CallerHeader gives the caller label of the claim to the app container.
	CallerHeader = "Koodam-Caller"
	// TenantHeader gives the tenant label of the claim to the app container.
	TenantHeader = "Koodam-Tenant"
	// ReasonHeader gives the typed reason of a zone refusal or a tenant refusal to the caller.
	ReasonHeader = "Koodam-Reason"
	// ReasonZoneMismatch tells that the zone of the claim is not the zone of the install.
	ReasonZoneMismatch = "ZoneMismatch"
	// outcomeOK is the outcome of a request with a valid claim.
	outcomeOK = "ok"
	// KindIngress is the kind of each span of the check.
	KindIngress = "app-ingress"
	// SpanVersion is the version of the span contract in docs/app-ingress-spans.md. An added
	// field keeps the version. A removed field, a renamed field or a new meaning of a field
	// changes it.
	SpanVersion = 1
)

// Span is the record of one request at the ingress of an App. It has no token, no path, no
// header and no body.
type Span struct {
	V          int       `json:"v"`
	Time       time.Time `json:"time"`
	Kind       string    `json:"kind"`
	App        string    `json:"app,omitempty"`
	Version    string    `json:"version,omitempty"`
	Method     string    `json:"method"`
	Status     int       `json:"status"`
	Outcome    string    `json:"outcome"`
	Caller     string    `json:"caller,omitempty"`
	Tenant     string    `json:"tenant,omitempty"`
	Zone       string    `json:"zone,omitempty"`
	DurationMs float64   `json:"durationMs"`
	// Profile is protect.Profile if the check never puts the caller and the tenant in the span.
	Profile string `json:"profile,omitempty"`
}

// SpanWriter writes each span as one JSON line.
type SpanWriter struct {
	mu  sync.Mutex
	out io.Writer
}

// NewSpanWriter gives back a writer of span lines.
func NewSpanWriter(out io.Writer) *SpanWriter { return &SpanWriter{out: out} }

// Write writes one span. A write error has no effect on the request.
func (w *SpanWriter) Write(s Span) {
	line, err := json.Marshal(s)
	if err != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	_, _ = w.out.Write(append(line, '\n'))
}

// Keys has the current key set. A reload changes the set with no restart.
type Keys struct{ set atomic.Pointer[KeySet] }

// Load reads the JWKS file. If the file is not valid, the last valid set stays.
func (k *Keys) Load(path string) error {
	data, err := os.ReadFile(path) //nolint:gosec // The operator configures the path.
	if err != nil {
		return errors.New("the JWKS file is not readable")
	}
	set, err := ParseKeySet(data)
	if err != nil {
		return err
	}
	k.set.Store(set)
	return nil
}

// Check is the handler of the check container. It sends a request with a valid claim to Next,
// and it refuses each other request with the status 401.
type Check struct {
	Config Config
	Keys   *Keys
	// Tenants has the limits of the tenants. If it is nil, a tenant has no limit.
	Tenants *Tenants
	// TokenKey signs the tenant token of each request with a tenant label. If it is nil, the app
	// gets no token.
	TokenKey ed25519.PrivateKey
	// TokenLife is the time from the start of a request to the end time of its tenant token.
	TokenLife time.Duration
	// SignCaller puts the caller label in the tenant token. An egress proxy of a version before
	// this label refuses such a token. Thus it is off if no tenant has limits for its callers.
	SignCaller bool
	// Anonymous permits requests with no claim (docs/anonymous-apps.md). The check then reads no
	// token, and it uses the limit of the App in Tenants and MaxBody.
	Anonymous bool
	// MaxBody is the largest request body of an anonymous App in bytes.
	MaxBody int64
	// active is the number of open requests to the anonymous App. maxTime and maxActive replace
	// anonymousTime and anonymousActive in a test.
	active    atomic.Int64
	maxTime   time.Duration
	maxActive int64
	// Next gets the request after the check. The request has no Authorization header.
	Next http.Handler
	// Spans gets one span for each request.
	Spans *SpanWriter
	// Metrics observes the HTTP status and claim decision.
	Metrics *Metrics
	// Protected keeps the labels of the claim out of each span (docs/protected-records.md).
	Protected bool
	// App and Version are the names in each span.
	App, Version string
	// Now gives the time. It is time.Now if it is nil.
	Now func() time.Time
}

// methods are the method names that a span can have. Each other method has the name OTHER.
var methods = map[string]bool{
	http.MethodGet: true, http.MethodHead: true, http.MethodPost: true, http.MethodPut: true,
	http.MethodPatch: true, http.MethodDelete: true, http.MethodOptions: true,
}

func (c *Check) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	start := now()
	span := Span{V: SpanVersion, Time: start.UTC(), Kind: KindIngress, App: c.App, Version: c.Version, Method: "OTHER",
		Zone: c.Config.Zone}
	if methods[r.Method] {
		span.Method = r.Method
	}
	if c.Protected {
		span.Profile = protect.Profile
	}
	// A defer writes the span, because the proxy stops an aborted answer with a panic.
	var rec *statusWriter
	completed := false
	defer func() {
		if rec != nil {
			span.Status = rec.status
		}
		span.DurationMs = float64(now().Sub(start).Microseconds()) / 1000
		if c.Metrics != nil {
			c.Metrics.Observe(span, completed)
		}
		if c.Spans != nil {
			c.Spans.Write(span)
		}
	}()
	if c.Anonymous {
		rec = &statusWriter{ResponseWriter: w, status: http.StatusOK}
		c.serveAnonymous(rec, r, &span, start)
		completed = true
		return
	}
	id, err := c.Config.Verify(c.Keys.set.Load(), bearer(r), start)
	// The app gets the labels and the selected values of the claim only. A caller cannot set
	// them, and the app does not get the token.
	r.Header.Del("Authorization")
	fromCheck := func(name string, _ []string) bool { return isCheckHeader(name) }
	maps.DeleteFunc(r.Header, fromCheck)
	// The proxy sends only the trailers that are here now. It drops a trailer that comes after the
	// body with no declaration.
	maps.DeleteFunc(r.Trailer, fromCheck)
	if err != nil {
		span.Outcome = string(RefusedSyntax)
		if refusal, ok := errors.AsType[Refusal](err); ok {
			span.Outcome = string(refusal)
		}
		span.Status = http.StatusUnauthorized
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "A valid signed claim is necessary.", http.StatusUnauthorized)
		completed = true
		return
	}
	// The claim is valid, so a zone refusal or a tenant refusal has the labels of the claim in
	// its span.
	if !c.Protected {
		span.Caller, span.Tenant = id.Caller, id.Tenant
	}
	if reason, status, wait := c.refusal(id, start); reason != "" {
		span.Outcome, span.Status = reason, status
		if wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		}
		w.Header().Set(ReasonHeader, reason)
		http.Error(w, reason, span.Status)
	} else {
		span.Outcome = outcomeOK
		r.Header.Set(CallerHeader, id.Caller)
		for name, value := range id.Headers {
			r.Header.Set(name, value)
		}
		if id.Tenant != "" {
			r.Header.Set(TenantHeader, id.Tenant)
			// The egress proxy accepts a model call of the pod only with this token. Thus the
			// app cannot make a model call for a tenant that sent no request to it.
			if c.TokenKey != nil {
				caller := ""
				if c.SignCaller {
					caller = id.Caller
				}
				r.Header.Set(tenanttoken.Header, tenanttoken.Sign(c.TokenKey, id.Tenant, caller, start.Add(c.TokenLife)))
			}
		}
		rec = &statusWriter{ResponseWriter: w, status: http.StatusOK}
		c.Next.ServeHTTP(rec, r)
	}
	completed = true
}

// refusal gives back the typed reason and the status of the refusal of a valid claim. An empty
// reason is no refusal. The zone check is first. Thus a request of a different zone uses no
// token of the tenant.
func (c *Check) refusal(id Identity, now time.Time) (reason string, status int, wait time.Duration) {
	if id.ZoneMismatch {
		return ReasonZoneMismatch, http.StatusForbidden, 0
	}
	reason, wait = c.tenantRefusal(id, now)
	switch reason {
	case "":
		return "", 0, 0
	case ReasonUnknownTenant, ReasonReservedTenant:
		return reason, http.StatusForbidden, wait
	}
	return reason, http.StatusTooManyRequests, wait
}

// tenantRefusal gives back the typed reason if the limits refuse the request of the caller or
// of the tenant. A
// request with no tenant label has no tenant limit. It always refuses the reserved label, also
// with no limits: a request of an App must not share the customer of the calls with no tenant.
func (c *Check) tenantRefusal(id Identity, now time.Time) (string, time.Duration) {
	if id.Tenant == tenanttoken.NoTenant {
		return ReasonReservedTenant, 0
	}
	if c.Tenants == nil || id.Tenant == "" {
		return "", 0
	}
	if reason, wait := c.Tenants.AllowCaller(id.Tenant, id.Caller, now); reason != "" {
		return reason, wait
	}
	return c.Tenants.Allow(id.Tenant, now)
}

const (
	// upstreamIdleConns is the number of idle connections that the check keeps to the app. The
	// default of Go is 2, and then most requests of a load with more callers start a connection.
	upstreamIdleConns = 64
	// upstreamDialTimeout is the limit for the start of a connection to the app.
	upstreamDialTimeout = 5 * time.Second
)

// ValidUpstreamHost gives back an error if host is not an IP address or a host name with no port.
func ValidUpstreamHost(host string) error {
	if net.ParseIP(host) == nil && (host == "" || strings.ContainsAny(host, "/:@?#%[] \t\r\n")) {
		return errors.New("the upstream host is an IP address or a host name, with no port")
	}
	return nil
}

// Upstream gives back a handler that sends each request to a port of host. In the pod of the
// app, host is the loopback address. In a separate check pod, it is the Service of the app. The
// app container gets the host name of the request and the address of the client. The handler
// writes no proxy error to a log, because an error can have a header value of the request. With
// anonymous, the app does not get the address of the client.
func Upstream(host string, port int, anonymous bool) http.Handler {
	target := &url.URL{Scheme: "http", Host: net.JoinHostPort(host, strconv.Itoa(port))}
	// The transport has no proxy: a proxy variable of the environment must not get a request.
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: upstreamDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConnsPerHost: upstreamIdleConns, IdleConnTimeout: 90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
			pr.SetXForwarded()
			if anonymous {
				pr.Out.Header.Del("X-Forwarded-For")
			}
			// A Connection header of the caller can name a header of the check, and the proxy then
			// removes it. Set these headers again from the request that Check made.
			for name, values := range pr.In.Header {
				if isCheckHeader(name) {
					pr.Out.Header[name] = values
				}
			}
		},
		ErrorLog: log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "The app did not answer.", http.StatusBadGateway)
		},
	}
}

// bearer gives back the token of the Authorization header, or an empty string.
func bearer(r *http.Request) string {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return ""
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return token
}

// statusWriter keeps the status of the answer for the span.
type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(status int) {
	if !w.wrote && status >= 200 {
		w.status, w.wrote = status, true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController flush and hijack the connection for a stream.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
