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

package evidence

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

const (
	testRecord  = "release-20261208-030000-0a1b2c3d"
	testContent = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
)

// releaseReport makes the JSON text of a report of the release form.
func releaseReport(exit, verdict string, changes ...string) string {
	text := report(exit, verdict, append([]string{"v", "2"}, changes...)...)
	return strings.Replace(text, `"gate":"`+testGate+`"`, `"record":"`+testRecord+`"`, 1)
}

func TestParseReleaseReportAndCheck(t *testing.T) {
	pass := releaseReport("0", "pass")
	for _, c := range []struct {
		name, msg, reason string
		err               error
		verdict           corev1beta1.EvidenceVerdict
	}{
		{name: "a release that passes", msg: pass, reason: corev1beta1.EvidencePassed, verdict: corev1beta1.EvidencePass},
		{name: "a release that fails", msg: releaseReport("1", "fail"), reason: corev1beta1.EvidenceFailed,
			verdict: corev1beta1.EvidenceFail},
		{name: "an inconclusive release", msg: releaseReport("3", "inconclusive"),
			reason: corev1beta1.EvidenceInconclusive},
		{name: "exit code 2", msg: releaseReport("2", ""), reason: corev1beta1.EvidenceNotVerified},
		{name: "a pass with exit code 1", msg: releaseReport("1", "pass"), reason: corev1beta1.EvidenceNotVerified},
		{name: "a wrong subject", msg: releaseReport("0", "pass", "subject", `"other"`),
			reason: corev1beta1.EvidenceSubjectMismatch},
		{name: "a report of one gate result", msg: report("0", "pass"), err: ErrKeys},
		{name: "a report with the two id keys", msg: strings.Replace(pass, "{", `{"gate":"`+testGate+`",`, 1), err: ErrKeys},
		{name: "the report version of one gate result", msg: releaseReport("0", "pass", "v", "1"), err: ErrVersion},
		{name: "a gate id in the record key", msg: strings.Replace(pass, testRecord, testGate, 1), err: ErrFieldForm},
		{name: "a record format that is not known", msg: releaseReport("0", "pass", "format", "2"), err: ErrReleaseFormat},
		{name: "exit code 4", msg: releaseReport("4", "pass"), err: ErrExitCode},
		{name: "a null value", msg: releaseReport("null", "pass"), err: ErrFieldForm},
		{name: "an empty message", msg: "", err: ErrNotJSON},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := ParseReleaseReport(c.msg)
			if !errors.Is(err, c.err) {
				t.Fatalf("ParseReleaseReport error = %v, want %v", err, c.err)
			}
			if err != nil {
				return
			}
			if reason, verdict := r.Check(testSubject); reason != c.reason || verdict != c.verdict {
				t.Fatalf("Check = %q, %q, want %q, %q", reason, verdict, c.reason, c.verdict)
			}
			if r.Exit != 2 && r.ID() != testRecord {
				t.Fatalf("ID = %q, want %q", r.ID(), testRecord)
			}
		})
	}
	// The parser of one gate result refuses a release report, and it accepts its own form.
	if _, err := ParseReport(pass); !errors.Is(err, ErrKeys) {
		t.Errorf("ParseReport of a release report = %v, want %v", err, ErrKeys)
	}
	if r, err := ParseReport(report("0", "pass")); err != nil || r.ID() != testGate {
		t.Errorf("ParseReport = %q, %v, want %q", r.ID(), err, testGate)
	}
}

func TestContentSubject(t *testing.T) {
	const uid = "0b9f6c1e-1d2c-4c58-9a51-3c1f7a2b4d10"
	if got := AppVersionContentSubject("shop", "v2", uid, testDigest, ""); got != testSubject {
		t.Errorf("the subject with no content digest = %q, want %q", got, testSubject)
	}
	want := "koodam.dev/appversion/v2:shop/v2:" + uid + ":" + testDigest + ":" + testContent
	if got := AppVersionContentSubject("shop", "v2", uid, testDigest, testContent); got != want {
		t.Errorf("the subject with a content digest = %q, want %q", got, want)
	}
	// The same image with a different content digest has a different subject, so the record of one
	// does not satisfy the other.
	other := AppVersionContentSubject("shop", "v2", uid, testDigest, testDigest)
	r, err := ParseReleaseReport(releaseReport("0", "pass", "subject", `"`+want+`"`))
	if err != nil {
		t.Fatal(err)
	}
	for subject, reason := range map[string]string{want: corev1beta1.EvidencePassed,
		other: corev1beta1.EvidenceSubjectMismatch, testSubject: corev1beta1.EvidenceSubjectMismatch} {
		if got, _ := r.Check(subject); got != reason {
			t.Errorf("Check(%q) = %s, want %s", subject, got, reason)
		}
	}
	// The longest names: a namespace of 63 characters and a version name of 60 characters.
	longest := AppVersionContentSubject(strings.Repeat("n", 63), strings.Repeat("v", 60), uid, testDigest, testContent)
	if !validSubject(longest) || len(longest) != 330 {
		t.Errorf("the longest subject has %d characters, want 330", len(longest))
	}
}

// TestSingleFormPrograms pins the bytes of the two programs of the single form. The controller
// compares the argv of a gate pod with its own program text. If a byte changes, each gate Job that
// runs during an upgrade gets NotVerified. The values are from the release v0.7.3.
func TestSingleFormPrograms(t *testing.T) {
	for src, want := range map[string]string{
		RunScript:    "954bd612d1692f761bd147c40217171963f5374ae274cd3f8f8aff9c3603a1e9",
		VerifyScript: "55a1855578a99ac92e4c2753d402a167c7041e4c826172139f98b3ed4d98a2bd",
	} {
		if sum := sha256.Sum256([]byte(src)); hex.EncodeToString(sum[:]) != want {
			t.Errorf("a program of the single form has the SHA-256 %x, want %s", sum, want)
		}
	}
}

// stubNookku is a nookku package with no gate release, as Nookku 1.0.0. The run of the gate file
// large.json prints a valid result after 16 MiB of white space.
const stubNookku = `import json, sys
if sys.argv[1:3] == ["gate", "run"]:
    large = sys.argv[3].endswith("large.json")
    found = "gate-20261208-030000-" + ("0000000b" if large else "0000000a")
    print((" " * (16 << 20) if large else "") + json.dumps({"gate": found, "result": {}}))
elif sys.argv[1:3] == ["gate", "release"]:
    print("stub:", *sys.argv[4:], file=sys.stderr)
    sys.exit(2)
`

// TestReleaseProgramsWithStub runs the programs with a stub of Nookku: an output above the limit
// gives no gate id, and a Nookku with no release record gives the exit code 2.
func TestReleaseProgramsWithStub(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	dir := t.TempDir()
	src, work, out := filepath.Join(dir, "image"), filepath.Join(dir, "work", "project"), filepath.Join(dir, "report")
	for name, text := range map[string]string{"lib/nookku/__init__.py": "", "lib/nookku/__main__.py": stubNookku,
		"lib/nookku-1.0.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: nookku\nVersion: 1.0.0\n",
		"image/small.json":                    "1", "image/large.json": "2", "work/empty": "",
		"image/.nookku/releases/old/record.json": "{}"} {
		writeFile(t, filepath.Join(dir, name), text)
	}
	run := func(args ...string) string {
		cmd := exec.Command(python, append([]string{"-c"}, args...)...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "PYTHONPATH="+filepath.Join(dir, "lib"), "PYTHONDONTWRITEBYTECODE=1")
		text, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, text)
		}
		return string(text)
	}
	log := run(ReleaseRunScript, src, work, "v2", "small.json", "large.json", testSubject)
	if !strings.Contains(log, "--gate gate-20261208-030000-0000000a\n") || strings.Contains(log, "0000000b") {
		t.Errorf("the run must name only the gate id of small.json:\n%s", log)
	}
	if _, err := os.Stat(filepath.Join(work, ".nookku", "releases")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an earlier release record stays in the copy: %v", err)
	}
	run(ReleaseVerifyScript, work, out, src, "v2", "small.json", "large.json")
	msg, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	r, err := ParseReleaseReport(string(msg))
	if err != nil || r.Exit != 2 {
		t.Fatalf("the report of a Nookku with no release record = %+v, %v, want the exit code 2", r, err)
	}
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
