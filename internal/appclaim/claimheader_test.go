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
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	rolesClaim  = "roles"
	rolesHeader = "Koodam-Claim-Roles"
	deskHeader  = "Koodam-Claim-Desk"
	desk        = "desk"
	// forged is the value of each header that a caller cannot set.
	forged = "forged"
)

func TestParseClaimHeaders(t *testing.T) {
	list, err := ParseClaimHeaders(`[{"claim":"roles","header":"koodam-claim-roles"},
		{"claim":"https://example.com/desk","header":"Koodam-Claim-Desk-2","required":true}]`)
	if err != nil || len(list) != 2 || !list[1].Required || list[0].Required {
		t.Errorf("valid list: %+v, %v", list, err)
	}
	if list, err := ParseClaimHeaders(""); list != nil || err != nil {
		t.Errorf("empty text: %+v, %v", list, err)
	}
	entry := func(claim, header string) string { return `{"claim":"` + claim + `","header":"` + header + `"}` }
	many := make([]string, maxClaimHeaders+1)
	for i := range many {
		many[i] = entry("c"+strconv.Itoa(i), ClaimHeaderPrefix+strconv.Itoa(i))
	}
	if _, err := ParseClaimHeaders("[" + strings.Join(many[1:], ",") + "]"); err != nil {
		t.Errorf("%d entries: %v", maxClaimHeaders, err)
	}
	for name, text := range map[string]string{
		"no JSON":                "roles",
		"more text":              "[] []",
		"closing bracket":        "[]]",
		"closing brace":          "[" + entry(rolesClaim, rolesHeader) + "]}",
		"unknown field":          `[{"claim":"roles","header":"Koodam-Claim-Roles","optional":true}]`,
		"no claim name":          "[" + entry("", rolesHeader) + "]",
		"long claim":             "[" + entry(strings.Repeat("a", maxLabel+1), rolesHeader) + "]",
		"no header":              `[{"claim":"roles"}]`,
		"prefix only":            "[" + entry(rolesClaim, ClaimHeaderPrefix) + "]",
		"other prefix":           "[" + entry(rolesClaim, CallerHeader) + "]",
		"underscore":             "[" + entry(rolesClaim, "Koodam-Claim-My_Roles") + "]",
		"underscore in prefix":   "[" + entry(rolesClaim, "Koodam_Claim_Roles") + "]",
		"space":                  "[" + entry(rolesClaim, "Koodam-Claim-My Roles") + "]",
		"line break":             "[" + entry(rolesClaim, `Koodam-Claim-Roles\r\nX-Other`) + "]",
		"not ASCII":              "[" + entry(rolesClaim, "Koodam-Claim-Rôles") + "]",
		"hyphen at the end":      "[" + entry(rolesClaim, rolesHeader+"-") + "]",
		"hyphen at the start":    "[" + entry(rolesClaim, ClaimHeaderPrefix+"-Roles") + "]",
		"2 headers of 1 claim":   "[" + entry(rolesClaim, rolesHeader) + "," + entry(rolesClaim, deskHeader) + "]",
		"long header":            "[" + entry(rolesClaim, ClaimHeaderPrefix+strings.Repeat("a", maxHeaderName)) + "]",
		"2 spellings of 1 name":  "[" + entry(rolesClaim, rolesHeader) + "," + entry("groups", "KOODAM-CLAIM-ROLES") + "]",
		"more than the maximum ": "[" + strings.Join(many, ",") + "]",
	} {
		if _, err := ParseClaimHeaders(text); err == nil {
			t.Errorf("%s: the list is accepted", name)
		}
	}
}

func TestVerifyReadsTheSelectedClaims(t *testing.T) {
	f := newFixture(t)
	items := func(n int) []string { return strings.Split(strings.Repeat("a,", n-1)+"a", ",") }
	for name, tc := range map[string]struct {
		value    any
		absent   bool
		required bool
		want     string
		refusal  error
	}{
		"text":                  {value: desk, want: desk},
		"text with a space":     {value: "desk worker", want: "desk worker"},
		"list":                  {value: []string{desk, "reader"}, want: "desk,reader"},
		"most items":            {value: items(maxClaimItems), want: strings.Repeat("a,", maxClaimItems-1) + "a"},
		"largest value":         {value: strings.Repeat("a", maxClaimValue), want: strings.Repeat("a", maxClaimValue)},
		"necessary":             {value: []string{desk}, required: true, want: desk},
		"absent":                {absent: true},
		"empty list":            {value: []string{}},
		"necessary, absent":     {absent: true, required: true, refusal: RefusedClaimMissing},
		"necessary, empty list": {value: []string{}, required: true, refusal: RefusedClaimMissing},
		"empty text":            {value: "", refusal: RefusedClaimValue},
		"empty text in a list":  {value: []string{desk, ""}, refusal: RefusedClaimValue},
		"line break":            {value: "desk\r\nKoodam-Caller: admin", refusal: RefusedClaimValue},
		"line break in a list":  {value: []string{desk, "a\nb"}, refusal: RefusedClaimValue},
		"comma":                 {value: "desk,admin", refusal: RefusedClaimValue},
		"comma in a list":       {value: []string{"desk,admin"}, refusal: RefusedClaimValue},
		"space at the start":    {value: " desk", refusal: RefusedClaimValue},
		"space at the end":      {value: "desk ", refusal: RefusedClaimValue},
		"not ASCII":             {value: "désk", refusal: RefusedClaimValue},
		"too many items":        {value: items(maxClaimItems + 1), refusal: RefusedClaimValue},
		"too large":             {value: strings.Repeat("a", maxClaimValue+1), refusal: RefusedClaimValue},
		"too large list": {value: []string{strings.Repeat("a", maxClaimValue/2), strings.Repeat("b", maxClaimValue/2)},
			refusal: RefusedClaimValue},
		"number":         {value: 7, refusal: RefusedClaimValue},
		"number in list": {value: []any{desk, 7}, refusal: RefusedClaimValue},
		"null":           {value: nil, refusal: RefusedClaimValue},
		"object":         {value: map[string]any{desk: true}, refusal: RefusedClaimValue},
	} {
		cfg := testCfg
		cfg.ClaimHeaders = []ClaimHeader{{Claim: rolesClaim, Header: "koodam-claim-roles", Required: tc.required}}
		token := f.sign(t, header(algES256, "e1"), claims(func(c map[string]any) {
			if !tc.absent {
				c[rolesClaim] = tc.value
			}
		}))
		id, err := cfg.Verify(f.keys, token, now)
		if !errors.Is(err, tc.refusal) || (tc.refusal == nil && err != nil) {
			t.Errorf("%s: got the error %v, want %v", name, err, tc.refusal)
			continue
		}
		if got := id.Headers[rolesHeader]; got != tc.want || (tc.want == "" && len(id.Headers) != 0) {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

// The app gets a header with the prefix only from a valid token. The test uses the real proxy to
// the app, with a Connection header of the caller that names the header of the check.
func TestCheckGivesTheSelectedClaims(t *testing.T) {
	f := newFixture(t)
	var got http.Header
	app := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer app.Close()
	_, port, _ := net.SplitHostPort(app.Listener.Addr().String())
	n, _ := strconv.Atoi(port)
	cfg, spans := testCfg, &bytes.Buffer{}
	cfg.ClaimHeaders = []ClaimHeader{{Claim: rolesClaim, Header: rolesHeader}, {Claim: desk, Header: deskHeader}}
	keys := &Keys{}
	keys.set.Store(f.keys)
	check := &Check{Config: cfg, Keys: keys, Spans: NewSpanWriter(spans), Now: func() time.Time { return now },
		Next: Upstream("127.0.0.1", n, false)}
	call := func(value any) int {
		got = nil
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Authorization", "Bearer "+f.sign(t, header(algES256, "e1"), claims(func(c map[string]any) {
			if value != nil {
				c[rolesClaim] = value
			}
		})))
		r.Header.Set("Connection", rolesHeader)
		// Each spelling that a server can read as a header of the check.
		for _, name := range []string{rolesHeader, deskHeader, "koodam-claim-roles", "Koodam_Claim_Roles",
			"KOODAM-claim_DESK", "Koodam-Claim-Other", "Koodam_Caller", "Koodam.Tenant"} {
			r.Header[name] = []string{forged}
		}
		w := httptest.NewRecorder()
		check.ServeHTTP(w, r)
		return w.Code
	}
	for name, tc := range map[string]struct {
		value any
		want  string
	}{"list": {value: []string{"desk-role", "reader-role"}, want: "desk-role,reader-role"}, "no role": {}} {
		if status := call(tc.value); status != http.StatusOK || got.Get(rolesHeader) != tc.want {
			t.Errorf("%s: status %d, header %q, want %q", name, status, got.Get(rolesHeader), tc.want)
		}
		for header, values := range got {
			if strings.Contains(strings.Join(values, " "), forged) {
				t.Errorf("%s: the app gets the header %s of the caller", name, header)
			}
		}
	}
	if status := call("a\nb"); status != http.StatusUnauthorized || got != nil {
		t.Errorf("a value with a line break: status %d, the app got the request: %v", status, got != nil)
	}
	for _, value := range []string{"desk-role", forged, "a\\nb"} {
		if strings.Contains(spans.String(), value) {
			t.Errorf("a span has the value %q: %s", value, spans.String())
		}
	}
	if !strings.Contains(spans.String(), `"outcome":"claim-value"`) {
		t.Errorf("no span has the outcome of the refusal: %s", spans.String())
	}
}

// Some servers add the trailers of a request to its headers. Thus the app must not get a trailer of
// the caller with the name of a header of the check, with or without its declaration.
func TestCheckRemovesTheTrailersOfTheCaller(t *testing.T) {
	f := newFixture(t)
	var got *http.Request
	app := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		got = r
	}))
	defer app.Close()
	_, port, _ := net.SplitHostPort(app.Listener.Addr().String())
	n, _ := strconv.Atoi(port)
	cfg, keys := testCfg, &Keys{}
	cfg.ClaimHeaders = []ClaimHeader{{Claim: rolesClaim, Header: rolesHeader}}
	keys.set.Store(f.keys)
	front := httptest.NewServer(&Check{Config: cfg, Keys: keys, Now: func() time.Time { return now },
		Next: Upstream("127.0.0.1", n, false)})
	defer front.Close()
	token := f.sign(t, header(algES256, "e1"), claims(func(c map[string]any) { c[rolesClaim] = desk }))
	names := []string{rolesHeader, "Koodam_claim_roles", CallerHeader, TenantHeader, "Koodam-Tenant-Token"}
	for name, declared := range map[string]string{
		"declared": "Trailer: X-Sum, " + strings.Join(names, ", ") + "\r\n", "not declared": "Trailer: X-Sum\r\n"} {
		got = nil
		conn, err := net.Dial("tcp", front.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: app\r\nConnection: close\r\nAuthorization: Bearer "+token+"\r\n"+
			declared+"Transfer-Encoding: chunked\r\n\r\n1\r\nx\r\n0\r\nX-Sum: 1\r\n"+
			strings.Join(names, ": "+forged+"\r\n")+": "+forged+"\r\n\r\n")
		if err != nil {
			t.Fatal(err)
		}
		answer, err := io.ReadAll(conn)
		_ = conn.Close()
		if err != nil || !strings.HasPrefix(string(answer), "HTTP/1.1 200") || got == nil {
			t.Fatalf("%s: the app did not get the request: %q, %v", name, answer, err)
		}
		if roles := got.Header.Get(rolesHeader); roles != desk {
			t.Errorf("%s: the app gets the roles %q", name, roles)
		}
		if _, sum := got.Trailer["X-Sum"]; !sum || len(got.Trailer) != 1 {
			t.Errorf("%s: the app gets the trailers %v", name, got.Trailer)
		}
	}
}
