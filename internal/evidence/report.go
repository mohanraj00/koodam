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
// Package evidence has the report parser and the check of the evidence gate
// (docs/evidence-gate.md). It reads the short report that the verify step of the gate Job writes
// to the termination message. The report comes from a pod, so the parser accepts only the known
// keys and values of a fixed form. An error of this package never holds text of the report.
package evidence

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode"

	"k8s.io/apimachinery/pkg/types"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

const (
	// ReportVersion is the version of the report of the verify step.
	ReportVersion = 1
	// ResultFormat is the version of result.json of Nookku that this parser knows (SPEC.md
	// section 7.15 of Nookku).
	ResultFormat = 1
	// maxReport is the size limit of a termination message.
	maxReport = 4096
	// maxSubject is the subject limit of Nookku.
	maxSubject = 512
	// subjectPrefix names the subject form of an AppVersion.
	subjectPrefix = "koodam.dev/appversion/v1:"
	// verdictInconclusive is the Nookku verdict for a run that could not give a result for the app.
	verdictInconclusive = "inconclusive"
)

// The errors of ParseReport. Each one gives the reason NotVerified.
var (
	ErrNotJSON   = errors.New("the report is not one JSON object of the permitted size")
	ErrKeys      = errors.New("the report does not have exactly the known keys, each one time")
	ErrVersion   = errors.New("the report has a version that the parser does not know")
	ErrExitCode  = errors.New("the report has an exit code that is not 0, 1, 2 or 3")
	ErrFormat    = errors.New("result.json has a format version that the parser does not know")
	ErrFieldForm = errors.New("a field of the report does not have the permitted form")
)

var (
	reGateID      = regexp.MustCompile(`^gate-[0-9]{8}-[0-9]{6}-[0-9a-f]{8}$`)
	reSHA256      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reVersion     = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]{0,63}$`)
	reImageDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// reportForm has the values that are different between the report of one gate result and the
// report of a release record. The controller selects the form from the spec, never from the report.
type reportForm struct {
	version, format int
	errFormat       error
	idKey           string
	reID            *regexp.Regexp
}

var gateForm = reportForm{version: ReportVersion, format: ResultFormat, errFormat: ErrFormat, idKey: "gate", reID: reGateID}

// keys gives the exact keys of a report of the form.
func (f reportForm) keys() []string {
	return []string{"v", "exit", f.idKey, "subject", "verdict", "sha256", "format", "nookku"}
}

// Report is the report of the verify step. Exit is the exit code of nookku gate verify, or of
// nookku gate release verify. The other fields come from the result that Nookku verified. They are
// empty if Exit is 2. A report of one gate result has Gate, and a report of a release has Record.
type Report struct {
	V       int    `json:"v"`
	Exit    int    `json:"exit"`
	Gate    string `json:"gate"`
	Record  string `json:"record"`
	Subject string `json:"subject"`
	Verdict string `json:"verdict"`
	SHA256  string `json:"sha256"`
	Format  int    `json:"format"`
	Nookku  string `json:"nookku"`
}

// ParseReport reads the termination message of the verify container. It refuses a message that
// is not one JSON object, an unknown key, a key that occurs 2 times, a missing key and a value
// that does not have the fixed form. With the exit code 2, Nookku gave no result that can be
// used, so the parser examines only the exit code.
func ParseReport(msg string) (Report, error) { return parseReport(msg, gateForm) }

func parseReport(msg string, form reportForm) (Report, error) {
	var r Report
	if len(msg) == 0 || len(msg) > maxReport || !json.Valid([]byte(msg)) ||
		!strings.HasPrefix(strings.TrimSpace(msg), "{") {
		return r, ErrNotJSON
	}
	if err := exactKeys(msg, form.keys()); err != nil {
		return r, err
	}
	dec := json.NewDecoder(strings.NewReader(msg))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return Report{}, ErrFieldForm
	}
	switch {
	case r.V != form.version:
		return Report{}, ErrVersion
	case r.Exit == 2:
		return Report{V: r.V, Exit: r.Exit}, nil
	case r.Exit != 0 && r.Exit != 1 && r.Exit != 3:
		return Report{}, ErrExitCode
	case r.Format != form.format:
		return Report{}, form.errFormat
	case !form.reID.MatchString(r.ID()) || !validSubject(r.Subject) || !reSHA256.MatchString(r.SHA256) ||
		!reVersion.MatchString(r.Nookku):
		return Report{}, ErrFieldForm
	case r.Exit == 3 && r.Verdict != verdictInconclusive,
		r.Exit != 3 && r.Verdict != string(corev1beta1.EvidencePass) && r.Verdict != string(corev1beta1.EvidenceFail):
		return Report{}, ErrFieldForm
	}
	return r, nil
}

// ID is the gate id of one gate result, or the record id of a release.
func (r Report) ID() string {
	if r.Record != "" {
		return r.Record
	}
	return r.Gate
}

// exactKeys gives ErrKeys if the JSON object msg does not have each known key one time, or has a
// different key. It gives ErrFieldForm for a null value: the decoder keeps the zero value of a
// field for a null, and the zero value of the exit code is the exit code of a pass.
func exactKeys(msg string, keys []string) error {
	dec := json.NewDecoder(strings.NewReader(msg))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return ErrKeys
	}
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		key, ok := t.(string)
		var value json.RawMessage
		if err != nil || !ok || seen[key] || dec.Decode(&value) != nil {
			return ErrKeys
		}
		if string(value) == "null" {
			return ErrFieldForm
		}
		seen[key] = true
	}
	for _, k := range keys {
		if !seen[k] {
			return ErrKeys
		}
	}
	if len(seen) != len(keys) {
		return ErrKeys
	}
	return nil
}

func validSubject(s string) bool {
	return len(s) > 0 && len(s) <= maxSubject && strings.IndexFunc(s, unicode.IsControl) < 0
}

// Check gives the reason of the condition Evidence for a report that parsed, and the verdict of
// an accepted record. want is the subject that the controller computes again at the time of the
// check. The verdict is empty if the controller does not accept the record.
func (r Report) Check(want string) (reason string, verdict corev1beta1.EvidenceVerdict) {
	switch {
	case r.Exit != 0 && r.Exit != 1 && r.Exit != 3,
		r.Exit == 3 && r.Verdict != verdictInconclusive:
		return corev1beta1.EvidenceNotVerified, ""
	case r.Subject != want:
		return corev1beta1.EvidenceSubjectMismatch, ""
	case r.Exit == 0 && r.Verdict == string(corev1beta1.EvidencePass):
		return corev1beta1.EvidencePassed, corev1beta1.EvidencePass
	case r.Exit == 1 && r.Verdict == string(corev1beta1.EvidenceFail):
		return corev1beta1.EvidenceFailed, corev1beta1.EvidenceFail
	case r.Exit == 3:
		return corev1beta1.EvidenceInconclusive, ""
	}
	return corev1beta1.EvidenceNotVerified, ""
}

// ImageDigest gives back the sha256 digest of an image reference, and false if the reference
// does not name the image by digest.
func ImageDigest(image string) (string, bool) {
	_, digest, found := strings.Cut(image, "@")
	return digest, found && reImageDigest.MatchString(digest)
}

// AppVersionSubject is the subject digest of an AppVersion. The UID binds the record to one
// object, and the digest binds it to the image of the app container.
func AppVersionSubject(namespace, name string, uid types.UID, digest string) string {
	return subjectPrefix + namespace + "/" + name + ":" + string(uid) + ":" + digest
}
