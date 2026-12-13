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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/mohanraj00/koodam/internal/tenanttoken"
)

const (
	// ClaimHeaderPrefix is the start of each header with a selected claim. The check removes each
	// header of the caller with this prefix.
	ClaimHeaderPrefix = "Koodam-Claim-"
	// maxClaimHeaders is the largest number of selected claims.
	maxClaimHeaders = 8
	// maxHeaderName is the largest name of a header with a selected claim, with its prefix.
	maxHeaderName = 64
	// maxClaimItems is the largest number of texts in the list of a selected claim.
	maxClaimItems = 64
	// maxClaimValue is the largest header value of a selected claim, in bytes.
	maxClaimValue = 2 << 10
	// claimSeparator is between two texts of a list. Thus a text cannot have it.
	claimSeparator = ","
)

// ClaimHeader selects a claim of the token for the app container.
type ClaimHeader struct {
	// Claim is the name of the claim at the top level of the token.
	Claim string `json:"claim"`
	// Header is the name of the request header. It starts with ClaimHeaderPrefix.
	Header string `json:"header"`
	// Required refuses a token with no such claim.
	Required bool `json:"required,omitempty"`
}

// ParseClaimHeaders reads a JSON list of ClaimHeader. An empty text is an empty list.
func ParseClaimHeaders(s string) ([]ClaimHeader, error) {
	if s == "" {
		return nil, nil
	}
	var list []ClaimHeader
	d := json.NewDecoder(strings.NewReader(s))
	d.DisallowUnknownFields()
	err := d.Decode(&list)
	if _, end := d.Token(); err != nil || !errors.Is(end, io.EOF) {
		return nil, errors.New("the claim headers are a JSON list of objects with claim, header and required")
	}
	return list, validClaimHeaders(list)
}

// validClaimHeaders gives back an error if a name or the number of the selected claims is not
// valid, or if two entries have the same claim or the same header.
func validClaimHeaders(list []ClaimHeader) error {
	if len(list) > maxClaimHeaders {
		return fmt.Errorf("the claim headers have a maximum of %d entries", maxClaimHeaders)
	}
	seen, claims := map[string]bool{}, map[string]bool{}
	for _, h := range list {
		if h.Claim == "" || len(h.Claim) > maxLabel {
			return fmt.Errorf("the claim of a claim header has 1 to %d bytes", maxLabel)
		}
		if claims[h.Claim] {
			return fmt.Errorf("the claim %q is in 2 claim headers", h.Claim)
		}
		claims[h.Claim] = true
		name := http.CanonicalHeaderKey(h.Header)
		rest, ok := strings.CutPrefix(name, ClaimHeaderPrefix)
		if !ok || rest == "" || len(name) > maxHeaderName || plainHeader(name) != strings.ToLower(name) ||
			strings.HasPrefix(rest, "-") || strings.HasSuffix(rest, "-") {
			return fmt.Errorf("the header %q must be %s and a name of letters, digits and hyphens, with no hyphen at its start or its end and a maximum of %d bytes",
				h.Header, ClaimHeaderPrefix, maxHeaderName)
		}
		if seen[name] {
			return fmt.Errorf("the header %s is in 2 claim headers", name)
		}
		seen[name] = true
	}
	return nil
}

// plainHeader gives back the name of a header in small letters, with a hyphen for each character
// that is not a letter or a digit. Some servers give the app one variable for all the spellings
// of a name, for example HTTP_KOODAM_CALLER for Koodam-Caller and Koodam_Caller.
func plainHeader(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			return r
		}
		return '-'
	}, name)
}

// checkHeaders are the headers that only the check sets, in the form of plainHeader.
var checkHeaders = []string{plainHeader(CallerHeader), plainHeader(TenantHeader), plainHeader(tenanttoken.Header)}

// isCheckHeader tells if only the check can set a header of the app, in each spelling.
func isCheckHeader(name string) bool {
	plain := plainHeader(name)
	return strings.HasPrefix(plain, strings.ToLower(ClaimHeaderPrefix)) || slices.Contains(checkHeaders, plain)
}

// claimHeaders reads the selected claims of a token. An optional claim that is absent gives no
// header.
func (c Config) claimHeaders(set map[string]json.RawMessage) (map[string]string, error) {
	if len(c.ClaimHeaders) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(c.ClaimHeaders))
	for _, h := range c.ClaimHeaders {
		raw, has := set[h.Claim]
		value, ok := "", true
		if has {
			value, ok = claimValue(raw)
		}
		switch {
		case !ok:
			return nil, RefusedClaimValue
		case value != "":
			out[http.CanonicalHeaderKey(h.Header)] = value
		case h.Required:
			return nil, RefusedClaimMissing
		}
	}
	return out, nil
}

// claimValue gives back the header value of a claim: one text, or the texts of a list with a
// comma between them. An empty list gives an empty value. ok is false if the claim breaks a rule
// of docs/apps.md. The check never cuts or changes a value.
func claimValue(raw json.RawMessage) (value string, ok bool) {
	var items []string
	if one, isText := text(raw); isText {
		items = []string{one}
	} else if json.Unmarshal(raw, &items) != nil {
		return "", false
	}
	if len(items) > maxClaimItems {
		return "", false
	}
	for _, item := range items {
		if item == "" || item[0] == ' ' || item[len(item)-1] == ' ' || strings.Contains(item, claimSeparator) {
			return "", false
		}
		for _, b := range []byte(item) {
			if b < ' ' || b > '~' {
				return "", false
			}
		}
	}
	value = strings.Join(items, claimSeparator)
	return value, len(value) <= maxClaimValue
}
