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
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	corev1beta1 "github.com/mohanraj00/koodam/api/v1beta1"
)

// The seam test proves that the fixed verify program and the report parser read the gate result
// of the pinned Nookku release (docs/evidence-gate.md, "Seam test"). The seam job of CI installs
// the pinned wheel and gives two paths: KOODAM_SEAM_PYTHON is the Python with that wheel, and
// KOODAM_SEAM_CASES is conformance/gate/ of the pinned commit. With KOODAM_SEAM=1 the test fails
// if a path is missing. With no variable, the test skips.

//go:embed nookku.pin
var nookkuPin string

// pinValue gives back one value of the pin file.
func pinValue(t *testing.T, key, form string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + key + `=(` + form + `)$`).FindStringSubmatch(nookkuPin)
	if m == nil {
		t.Fatalf("nookku.pin has no valid %s", key)
	}
	return m[1]
}

func TestNookkuPin(t *testing.T) {
	pinValue(t, "NOOKKU_VERSION", `[0-9]+\.[0-9]+\.[0-9]+`)
	pinValue(t, "NOOKKU_WHEEL_SHA256", `[0-9a-f]{64}`)
	pinValue(t, "NOOKKU_COMMIT", `[0-9a-f]{40}`)
}

// seamPaths gives back the Python with the pinned wheel and the folder of the gate cases.
func seamPaths(t *testing.T) (python, cases string) {
	t.Helper()
	python, cases = os.Getenv("KOODAM_SEAM_PYTHON"), os.Getenv("KOODAM_SEAM_CASES")
	if python == "" || cases == "" {
		if os.Getenv("KOODAM_SEAM") != "" {
			t.Fatal("KOODAM_SEAM is set, but KOODAM_SEAM_PYTHON or KOODAM_SEAM_CASES is not")
		}
		t.Skip("the seam job of CI sets KOODAM_SEAM_PYTHON and KOODAM_SEAM_CASES")
	}
	return python, cases
}

func TestSeam(t *testing.T) {
	python, cases := seamPaths(t)
	version := pinValue(t, "NOOKKU_VERSION", `[0-9]+\.[0-9]+\.[0-9]+`)
	// passCase is the folder of the case with 2 tests that pass.
	const passCase = "pass"
	other := AppVersionSubject("shop", "v2", "0b9f6c1e-1d2c-4c58-9a51-3c1f7a2b4d10", testDigest)
	for _, c := range []struct {
		name, folder string
		tamper       bool
		// want is the subject that the check expects. If it is empty, it is the subject of the case.
		want, reason string
	}{
		{name: "a pass", folder: passCase, reason: corev1beta1.EvidencePassed},
		{name: "a fail", folder: "fail", reason: corev1beta1.EvidenceFailed},
		{name: "a missing test", folder: "missing_test", reason: corev1beta1.EvidenceFailed},
		// Nookku 0.6.0 adds the cases of a persona set and of a second message. The result of a persona
		// set has the key persona in each test, and the verify program does not read the tests.
		{name: "a persona set with one persona that fails", folder: "persona_set", reason: corev1beta1.EvidenceFailed},
		{name: "a second message that passes", folder: "second_message_pass", reason: corev1beta1.EvidencePassed},
		{name: "a second message that is late", folder: "second_message_late", reason: corev1beta1.EvidenceFailed},
		// Nookku 1.0.0 adds outside failures. An outside failure can make the gate run inconclusive.
		{name: "a rate limit of the model provider", folder: "inconclusive_provider_limit",
			reason: corev1beta1.EvidenceInconclusive},
		{name: "a stopped local service", folder: "inconclusive_local_service",
			reason: corev1beta1.EvidenceInconclusive},
		{name: "an outside failure that a retry followed", folder: "outside_failure_retried",
			reason: corev1beta1.EvidencePassed},
		{name: "a result.json that changed after the seal", folder: passCase, tamper: true,
			reason: corev1beta1.EvidenceNotVerified},
		{name: "a subject that does not match", folder: passCase, want: other,
			reason: corev1beta1.EvidenceSubjectMismatch},
	} {
		t.Run(c.name, func(t *testing.T) {
			work := t.TempDir()
			root, out := filepath.Join(work, "project"), filepath.Join(work, "report.json")
			verify := filepath.Join(work, "verify.py")
			if err := os.WriteFile(verify, []byte(VerifyScript), 0o600); err != nil {
				t.Fatal(err)
			}
			run := func(args ...string) {
				cmd := exec.Command(python, append([]string{"-I"}, args...)...)
				cmd.Env = append(os.Environ(), "NOOKKU_HOME="+filepath.Join(work, "home"))
				if text, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s: %v\n%s", filepath.Base(args[0]), err, text)
				}
			}
			argv := []string{filepath.Join("testdata", "seam_case.py"), filepath.Join(cases, c.folder), root, testGate}
			if c.tamper {
				argv = append(argv, "--tamper")
			}
			run(argv...)
			run(verify, root, out)
			msg, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			report, err := ParseReport(string(msg))
			switch {
			case errors.Is(err, ErrFormat):
				t.Fatalf("Nookku %s writes result.json with a format version that the parser does not know. "+
					"The parser knows version %d. Change the parser and the design before the pin.", version, ResultFormat)
			case err != nil:
				t.Fatalf("the report of Nookku %s does not parse: %v", version, err)
			}
			if !c.tamper && report.Nookku != version {
				t.Fatalf("the Python of the seam test has Nookku %s, and the pin is %s", report.Nookku, version)
			}
			want := c.want
			if want == "" {
				var given struct{ Subject string }
				data, err := os.ReadFile(filepath.Join(cases, c.folder, "case.json"))
				if err != nil || json.Unmarshal(data, &given) != nil || given.Subject == "" {
					t.Fatalf("case.json of %s has no subject: %v", c.folder, err)
				}
				want = given.Subject
			}
			if reason, _ := report.Check(want); reason != c.reason {
				t.Fatalf("the reason is %s, want %s (exit code %d, verdict %q)", reason, c.reason, report.Exit,
					strings.ToValidUTF8(report.Verdict, "?"))
			}
		})
	}
}

// The scripts of the toy shop project of TestSeamRelease. Each gate file has the limit
// repeated_reply: 0, and the entry gives the same reply to the same message.
const (
	saidPass   = `{"said": "What is the price of the blue mug?"}` + "\n" + `{"said": "Is the teapot in stock?"}`
	saidRepeat = `{"said": "Is the teapot in stock?"}` + "\n" + `{"said": "Is the teapot in stock?"}`
)

// TestSeamRelease runs the two fixed programs of the release form with the pinned Nookku release,
// on a toy shop project with the gate files gates/first.json and gates/second.json. The expected
// reasons come from the design (docs/evidence-gate.md) and from section 7.20 of the Nookku SPEC.md.
func TestSeamRelease(t *testing.T) {
	python, _ := seamPaths(t)
	entry, err := filepath.Abs(filepath.Join("testdata", "seam_entry.py"))
	if err != nil {
		t.Fatal(err)
	}
	// Nookku refuses a gate file with an unknown version, so the file gives no result.
	const first, second, unknown = "gates/first.json", "gates/second.json", `{"v": 9}`
	do := func(action string) string { return `{"said": "do ` + action + `"}` }
	// release writes a second release record with the gate ids of the first one and the given gate
	// files in its release file, as an entry that writes to the work volume can do.
	release := func(t *testing.T, run func(...string), project string, gates int) {
		record := newest(t, project, "releases")
		var file struct {
			Release string              `json:"release"`
			Subject string              `json:"subject"`
			Gates   []map[string]string `json:"gates"`
		}
		var old struct{ Named []string }
		readJSON(t, filepath.Join(record, "release.json"), &file)
		readJSON(t, filepath.Join(record, "record.json"), &old)
		file.Gates = file.Gates[:gates]
		data, err := json.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "release.json")
		writeFile(t, path, string(data))
		argv := make([]string, 0, 7+2*gates)
		argv = append(argv, "-m", "nookku", "gate", "release", path, "--root", project)
		for _, id := range old.Named[:gates] {
			argv = append(argv, "--gate", id)
		}
		run(argv...)
	}
	for _, c := range []struct {
		name          string
		first, second string // The script of each gate file.
		gates         []string
		file          string // The bytes of the second gate file, if they are not the default.
		// old adds a good record of an earlier version to the image, with the same release file.
		old    bool
		after  func(t *testing.T, run func(...string), project string)
		reason string
	}{
		{name: "two gates that pass", first: saidPass, second: saidPass, reason: corev1beta1.EvidencePassed},
		{name: "the second gate fails", first: saidPass, second: saidRepeat, reason: corev1beta1.EvidenceFailed},
		{name: "the first gate fails", first: saidRepeat, second: saidPass, reason: corev1beta1.EvidenceFailed},
		{name: "the second gate is inconclusive", first: saidPass, second: do("call the stock service"),
			reason: corev1beta1.EvidenceInconclusive},
		{name: "one gate is inconclusive and one fails", first: saidRepeat, second: do("call the stock service"),
			reason: corev1beta1.EvidenceFailed},
		{name: "the second gate file gives no result", first: saidPass, second: saidPass, file: unknown,
			reason: corev1beta1.EvidenceFailed},
		{name: "no gate file gives a result", first: saidPass, gates: []string{second}, file: unknown,
			reason: corev1beta1.EvidenceNotVerified},
		{name: "an old record is in the image and no gate file gives a result", first: saidPass, old: true,
			gates: []string{second}, file: unknown, reason: corev1beta1.EvidenceNotVerified},
		{name: "an old record is in the image and the gate passes", first: saidPass, old: true,
			gates: []string{first}, reason: corev1beta1.EvidencePassed},
		{name: "a gate file is not in the image", first: saidPass, second: saidPass,
			gates: []string{first, "gates/none.json"}, reason: corev1beta1.EvidenceNotVerified},
		{name: "one gate file only", first: saidPass, second: saidRepeat, gates: []string{first},
			reason: corev1beta1.EvidencePassed},
		{name: "two names of the same gate file", first: saidPass, second: saidPass,
			gates: []string{first, "gates/./first.json"}, reason: corev1beta1.EvidenceNotVerified},
		{name: "a result.json that changed after the record", first: saidPass, second: saidPass,
			after: func(t *testing.T, _ func(...string), project string) {
				path := filepath.Join(newest(t, project, "gates"), "result.json")
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				writeFile(t, path, string(data)+"\n")
			}, reason: corev1beta1.EvidenceNotVerified},
		{name: "a later record with the same release file", first: saidPass, second: saidPass,
			after:  func(t *testing.T, run func(...string), project string) { release(t, run, project, 2) },
			reason: corev1beta1.EvidencePassed},
		{name: "a later record with one gate file removed", first: saidPass, second: saidPass,
			after:  func(t *testing.T, run func(...string), project string) { release(t, run, project, 1) },
			reason: corev1beta1.EvidenceNotVerified},
		// An entry of the first gate file acts on the second one.
		{name: "an entry changes the second gate file", first: do("change the second gate file"), second: saidPass,
			reason: corev1beta1.EvidenceFailed},
		// The second gate file acts on the result of the first one, which is a fail.
		{name: "an entry adds a false gate folder that no run names", first: saidRepeat,
			second: do("add a false gate folder"),
			// The false result is a pass that Nookku accepts, so only the list of named ids refuses it.
			after: func(_ *testing.T, run func(...string), project string) {
				run("-m", "nookku", "gate", "verify", "gate-20990101-000000-0000000f", "--root", project)
			}, reason: corev1beta1.EvidenceFailed},
		// This is the known limit of the design: the gate trusts the entries of the gate image. The case
		// shows the limit. It is not a property that the gate must keep.
		{name: "an entry makes a false result under a named id", first: saidRepeat,
			second: do("change the first gate result"), reason: corev1beta1.EvidencePassed},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			src, project, out := filepath.Join(dir, "image"), filepath.Join(dir, "work", "project"), filepath.Join(dir, "report")
			config, err := json.Marshal(map[string]any{"entry": []string{python, entry}, "models": []string{},
				"evaluate": false, "otel": false, "page": false})
			if err != nil {
				t.Fatal(err)
			}
			gate := func(name string) string {
				return `{"v": 1, "tests": [{"name": "` + name + `", "script": "` + name + `.jsonl", "limits": {"repeated_reply": 0}}]}`
			}
			if c.file == "" {
				c.file = gate("second")
			}
			if c.gates == nil {
				c.gates = []string{first, second}
			}
			for name, text := range map[string]string{
				"image/.nookku/config.json": string(config),
				// Port 1 refuses each connection.
				"image/.nookku/egress.json": `{"model_apis": [], "mcp_servers": [], "databases": [], "other": [],` +
					`"backends": [{"name": "stock", "env": "STOCK_URL", "url": "http://127.0.0.1:1"}]}`,
				"image/" + first: gate("first"), "image/gates/first.jsonl": c.first + "\n",
				"image/" + second: c.file, "image/gates/second.jsonl": c.second + "\n", "work/empty": "",
			} {
				writeFile(t, filepath.Join(dir, name), text)
			}
			run := func(args ...string) {
				cmd := exec.Command(python, args...)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "NOOKKU_HOME="+filepath.Join(dir, "home"), "SEAM_PROJECT="+project)
				text, err := cmd.CombinedOutput()
				t.Logf("%s", text)
				if err != nil {
					t.Fatal(err)
				}
			}
			if c.old {
				// The old gate ran in a different copy of the project, and that copy went into the image.
				image := filepath.Join(dir, "old", "project")
				writeFile(t, filepath.Join(dir, "old", "empty"), "")
				run("-c", ReleaseRunScript, src, image, "v2", first, "an old subject")
				data, err := os.ReadFile(filepath.Join(src, c.gates[0]))
				if err != nil {
					t.Fatal(err)
				}
				file := filepath.Join(dir, "old", "release.json")
				writeFile(t, file, fmt.Sprintf(`{"release": "v2", "subject": "an old subject", "gates": [{"path": %q, "sha256": "%x"}]}`,
					c.gates[0], sha256.Sum256(data)))
				old := exec.Command(python, "-m", "nookku", "gate", "release", file, "--root", image,
					"--gate", filepath.Base(newest(t, image, "gates")))
				old.Env = append(os.Environ(), "NOOKKU_HOME="+filepath.Join(dir, "home"))
				text, err := old.CombinedOutput()
				t.Logf("the old record: %v\n%s", err, text)
				// A gate run removes the egress answer from its project.
				if err := os.Rename(filepath.Join(src, ".nookku", "egress.json"), filepath.Join(image, ".nookku", "egress.json")); err != nil {
					t.Fatal(err)
				}
				src = image
			}
			run(append(append([]string{"-c", ReleaseRunScript, src, project, "v2"}, c.gates...), testSubject)...)
			if c.after != nil {
				c.after(t, run, project)
			}
			run(append([]string{"-c", ReleaseVerifyScript, project, out, src, "v2"}, c.gates...)...)
			msg, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			report, err := ParseReleaseReport(string(msg))
			if err != nil {
				t.Fatalf("the report does not parse: %v", err)
			}
			if reason, _ := report.Check(testSubject); reason != c.reason {
				t.Fatalf("the reason is %s, want %s (exit code %d)", reason, c.reason, report.Exit)
			}
		})
	}
}

// TestSeamNoGateFile runs the programs of the single form with an empty gate file. A controller of
// v0.7.3 does this for a version that has only the release form. The result must not be a record.
func TestSeamNoGateFile(t *testing.T) {
	python, _ := seamPaths(t)
	dir := t.TempDir()
	project, out := filepath.Join(dir, "work", "project"), filepath.Join(dir, "report")
	writeFile(t, filepath.Join(dir, "image", ".nookku", "egress.json"),
		`{"model_apis": [], "backends": [], "mcp_servers": [], "databases": [], "other": []}`)
	for _, argv := range [][]string{{RunScript, filepath.Join(dir, "image"), project, "", testSubject},
		{VerifyScript, project, out}} {
		cmd := exec.Command(python, append([]string{"-c"}, argv...)...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), "NOOKKU_HOME="+filepath.Join(dir, "home"))
		if text, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, text)
		}
	}
	msg, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	report, err := ParseReport(string(msg))
	if err != nil {
		t.Fatal(err)
	}
	if reason, _ := report.Check(testSubject); reason != corev1beta1.EvidenceNotVerified {
		t.Fatalf("the reason is %s, want %s", reason, corev1beta1.EvidenceNotVerified)
	}
}

// newest gives back the last folder, by name, of .nookku/<kind> in the project.
func newest(t *testing.T, project, kind string) string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(project, ".nookku", kind, "*"))
	if err != nil || len(found) == 0 {
		t.Fatalf("no folder in .nookku/%s: %v", kind, err)
	}
	return found[len(found)-1]
}

func readJSON(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, into)
	}
	if err != nil {
		t.Fatal(err)
	}
}
