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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/mohanraj00/koodam/internal/protect"
)

const (
	// OutcomeAnonymous is the outcome of a request to an anonymous App that is in its limits.
	OutcomeAnonymous = "anonymous"
	// ReasonAppRateLimited tells that an anonymous App got more requests than its rate limit.
	ReasonAppRateLimited = "AppRateLimited"
	// ReasonBodyTooLarge tells that the body of a request to an anonymous App is too large.
	ReasonBodyTooLarge = "BodyTooLarge"
	// ReasonAppBusy tells that an anonymous App has too many requests that did not end.
	ReasonAppBusy = "AppBusy"

	// anonymousTime is the longest time of a request to an anonymous App, with its answer. The
	// rate limit counts only the start of a request. Thus a slow sender must not keep it open.
	anonymousTime = time.Minute
	// anonymousActive is the largest number of open requests to an anonymous App for each Check.
	anonymousActive = 200
	// anonymousDrain is the longest time that the server reads the rest of a body after the answer.
	anonymousDrain = time.Second
)

// AnonymousApp is an App that gets requests with no claim (docs/anonymous-apps.md). Only the
// operator selects it.
type AnonymousApp struct {
	// App is namespace/name.
	App string `json:"app"`
	// MaxBodyBytes is the largest request body.
	MaxBodyBytes int64 `json:"maxBodyBytes"`
	// RequestsPerSecond is the rate limit of the full App.
	RequestsPerSecond float64 `json:"requestsPerSecond"`
	// Burst is the burst of the full App. With no value, it is the rate, with a minimum of 1.
	Burst *int32 `json:"burst,omitempty"`
}

// ParseAnonymousApps reads the JSON list of the anonymous Apps, by namespace/name. An empty text
// has no App. Each App must have its limits: there is no value for "no limit".
func ParseAnonymousApps(s string) (map[string]AnonymousApp, error) {
	if s == "" {
		return nil, nil
	}
	var list []AnonymousApp
	d := json.NewDecoder(strings.NewReader(s))
	d.DisallowUnknownFields()
	err := d.Decode(&list)
	if _, end := d.Token(); err != nil || !errors.Is(end, io.EOF) {
		return nil, errors.New("the anonymous Apps are a JSON list of objects with app, maxBodyBytes, requestsPerSecond and burst")
	}
	out := make(map[string]AnonymousApp, len(list))
	for _, a := range list {
		namespace, name, ok := strings.Cut(a.App, "/")
		if !ok || len(validation.IsDNS1123Label(namespace)) > 0 || !protect.ValidAppName(name) {
			return nil, fmt.Errorf("the anonymous App %q is not namespace/name", a.App)
		}
		if _, twice := out[a.App]; twice {
			return nil, fmt.Errorf("the anonymous App %s is in the list 2 times", a.App)
		}
		if a.MaxBodyBytes < 1 || a.RequestsPerSecond <= 0 || a.RequestsPerSecond > maxTenantRate ||
			(a.Burst != nil && (*a.Burst < 1 || *a.Burst > maxTenantRate)) {
			return nil, fmt.Errorf("the anonymous App %s needs maxBodyBytes of 1 or more, requestsPerSecond above 0 and a burst of 1 or more, with a maximum of %d for the rate and the burst",
				a.App, maxTenantRate)
		}
		out[a.App] = a
	}
	return out, nil
}

// addressHeaders and addressSuffixes find the headers that can have the address of the sender, in
// the form of plainHeader.
var (
	addressHeaders  = []string{"forwarded", "via"}
	addressSuffixes = []string{"forwarded-for", "-ip", "-ipv4", "-ipv6", "-clientip", "-socketip", "-address"}
)

// isAddressHeader tells if a header can have the address of the sender, in each spelling.
func isAddressHeader(name string) bool {
	plain := plainHeader(name)
	return slices.Contains(addressHeaders, plain) ||
		slices.ContainsFunc(addressSuffixes, func(s string) bool { return strings.HasSuffix(plain, s) })
}

// serveAnonymous sends a request with no claim to Next if it is in the limits of the App. It
// reads no token. rec keeps the status for the span, also if Next stops with a panic.
func (c *Check) serveAnonymous(rec *statusWriter, r *http.Request, span *Span, now time.Time) {
	// The body of a changed protocol has no limit, so the App gets no Upgrade header.
	drop := func(name string, _ []string) bool {
		return isCheckHeader(name) || isAddressHeader(name) || plainHeader(name) == "authorization" || name == "Upgrade"
	}
	maps.DeleteFunc(r.Header, drop)
	maps.DeleteFunc(r.Trailer, drop)
	conn := http.NewResponseController(rec)
	// After this function, the server reads the rest of the body before it uses or closes the
	// connection. A sender that does not end its body must not keep the connection open.
	defer func() { _ = conn.SetReadDeadline(time.Now().Add(anonymousDrain)) }()
	refuse := func(reason string, status int) {
		span.Outcome = reason
		rec.Header().Set(ReasonHeader, reason)
		http.Error(rec, reason, status)
	}
	end := time.Now().Add(cmp.Or(c.maxTime, anonymousTime))
	ctx, cancel := context.WithDeadline(r.Context(), end)
	defer cancel()
	r = r.WithContext(ctx)
	// The context stops the App. The deadlines stop a sender that does not write or read. The
	// write deadline is later, so that the sender can get the status.
	if conn.SetReadDeadline(end) != nil || conn.SetWriteDeadline(end.Add(time.Second)) != nil {
		refuse(ReasonAppBusy, http.StatusServiceUnavailable)
		return
	}
	if ok, wait := c.Tenants.AllowApp(now); !ok {
		rec.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		refuse(ReasonAppRateLimited, http.StatusTooManyRequests)
		return
	}
	if r.ContentLength > c.MaxBody {
		refuse(ReasonBodyTooLarge, http.StatusRequestEntityTooLarge)
		return
	}
	defer c.active.Add(-1)
	if c.active.Add(1) > cmp.Or(c.maxActive, anonymousActive) {
		refuse(ReasonAppBusy, http.StatusServiceUnavailable)
		return
	}
	span.Outcome = OutcomeAnonymous
	body := &limitedBody{ReadCloser: r.Body, left: c.MaxBody}
	r.Body = body
	defer func() {
		if body.exceeded.Load() {
			span.Outcome = ReasonBodyTooLarge
		}
	}()
	c.Next.ServeHTTP(&limitWriter{ResponseWriter: rec, body: body}, r)
}

// limitedBody gives an error after the limit. The transport reads it in its own goroutine.
type limitedBody struct {
	io.ReadCloser
	left     int64
	exceeded atomic.Bool
}

func (b *limitedBody) Read(p []byte) (int, error) {
	if b.exceeded.Load() {
		return 0, errors.New(ReasonBodyTooLarge)
	}
	// One more byte than the limit shows that the body is too large.
	if int64(len(p))-1 > b.left {
		p = p[:b.left+1]
	}
	n, err := b.ReadCloser.Read(p)
	if int64(n) > b.left {
		n = int(b.left)
		b.exceeded.Store(true)
		err = errors.New(ReasonBodyTooLarge)
	}
	b.left -= int64(n)
	return n, err
}

// limitWriter changes the answer to a request with a too large body to the status 413, if the
// answer did not start before.
type limitWriter struct {
	http.ResponseWriter
	body           *limitedBody
	wrote, refused bool
}

func (w *limitWriter) WriteHeader(status int) {
	if w.refused {
		return
	}
	if !w.wrote && status >= 200 {
		w.wrote = true
		if w.body.exceeded.Load() {
			w.refused = true
			clear(w.Header())
			w.Header().Set(ReasonHeader, ReasonBodyTooLarge)
			http.Error(w.ResponseWriter, ReasonBodyTooLarge, http.StatusRequestEntityTooLarge)
			return
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *limitWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	if w.refused {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController flush an answer.
func (w *limitWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
