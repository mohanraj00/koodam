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
	"errors"
	"regexp"

	"k8s.io/apimachinery/pkg/types"
)

// The release form of the evidence gate (docs/evidence-gate.md). The gate Job runs each gate file
// of the version and binds the results into one Nookku release record (SPEC.md section 7.20 of
// Nookku). The report of the release form has its own version and its own id key, so a report of
// one form never parses as a report of the other form.

const (
	// ReleaseReportVersion is the version of the report of the release form.
	ReleaseReportVersion = 2
	// ReleaseFormat is the version of record.json of Nookku that this parser knows.
	ReleaseFormat = 1
	// contentSubjectPrefix names the subject form of an AppVersion with a content digest.
	contentSubjectPrefix = "koodam.dev/appversion/v2:"
)

// ErrReleaseFormat is the error of ParseReleaseReport for an unknown version of record.json.
var ErrReleaseFormat = errors.New("record.json has a format version that the parser does not know")

var releaseForm = reportForm{version: ReleaseReportVersion, format: ReleaseFormat, errFormat: ErrReleaseFormat,
	idKey: "record", reID: regexp.MustCompile(`^release-[0-9]{8}-[0-9]{6}-[0-9a-f]{8}$`)}

// ParseReleaseReport reads the termination message of the verify container of the release form.
// It has the rules of ParseReport.
func ParseReleaseReport(msg string) (Report, error) { return parseReport(msg, releaseForm) }

// AppVersionContentSubject is the subject digest of an AppVersion that can have a content digest.
// With no content digest, it is AppVersionSubject. The two forms have different prefixes of the
// same length, so no string is a subject of the two forms.
func AppVersionContentSubject(namespace, name string, uid types.UID, digest, content string) string {
	if content == "" {
		return AppVersionSubject(namespace, name, uid, digest)
	}
	return contentSubjectPrefix + namespace + "/" + name + ":" + string(uid) + ":" + digest + ":" + content
}

// ReleaseRunScript is the fixed program of the gate container in the release form. Its arguments
// are the project root in the image, the folder for the copy, the release ID, each gate file and
// the subject.
const ReleaseRunScript = `"""The fixed run step of the release form of the Koodam gate Job (docs/evidence-gate.md).

Arguments: the project root in the image, the folder for the copy, the release ID, each gate file
and the subject. The step computes the SHA-256 of each gate file in the image before an entry of
the project starts. Then it runs each gate file in the copy of the project, writes the release
file next to the copy, and binds the gate results into one release record. It names only the gate
ids that its own runs printed. The step does not use the exit codes: the verify step decides.
"""

import hashlib
import json
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile

NOOKKU = [sys.executable, "-m", "nookku"]
LIMIT = 16 * 1024 * 1024


def run_gate(work: pathlib.Path, path: str, subject: str) -> str:
    """Run one gate file and give back its gate id, or an empty text if it has no result."""
    argv = [*NOOKKU, "gate", "run", str(work / path), "--subject", subject, "--root", str(work), "--json"]
    with tempfile.TemporaryFile(dir=work.parent) as out:
        subprocess.run(argv, stdout=out, check=False)
        out.seek(0)
        text = out.read(LIMIT + 1)
    found, why = "", "The output is too large."
    if len(text) <= LIMIT:
        try:
            data = json.loads(text)
            why = str(data.get("error", ""))
            found = pathlib.Path(data.get("gate", "")).name
        except (ValueError, TypeError, AttributeError, RecursionError):
            why = "The output is not a gate result."
    if not re.fullmatch("gate-[0-9]{8}-[0-9]{6}-[0-9a-f]{8}", found):
        found = ""
    cause = f" Cause: {why[:1000]!r}" if why else ""
    print(f"Gate file {path}: {found or 'no gate id'}.{cause}", flush=True)
    return found


def main(src: str, copy: str, release: str, *rest: str) -> int:
    *paths, subject = rest
    work = pathlib.Path(copy)
    try:
        digests = [hashlib.sha256(pathlib.Path(src, p).read_bytes()).hexdigest() for p in paths]
    except OSError as e:
        print(f"No gate runs, because a gate file of the image cannot be read: {e}")
        return 0
    if len(set(digests)) != len(digests):
        print("No gate runs, because 2 gate files of the image have the same bytes.")
        return 0
    shutil.copytree(src, work, symlinks=True)
    # A gate run removes the answer from the copy, so each registration reads the image.
    answer = pathlib.Path(src, ".nookku", "egress.json")
    ids = []
    for path in paths:
        if answer.is_file():
            argv = [*NOOKKU, "register", "--file", str(answer), "--root", str(work)]
            subprocess.run(argv, stdout=subprocess.DEVNULL, check=False)
        ids.append(run_gate(work, path, subject))
    # The verify step reads the newest record, so an earlier record must not stay.
    shutil.rmtree(work / ".nookku" / "releases", ignore_errors=True)
    named = [arg for found in ids if found for arg in ("--gate", found)]
    if not named:
        print("No gate file has a result, so the step writes no release record.")
        return 0
    gates = [{"path": p, "sha256": d} for p, d in zip(paths, digests)]
    file = work.parent / "release.json"
    file.write_text(json.dumps({"release": release, "subject": subject, "gates": gates}), encoding="utf-8")
    subprocess.run([*NOOKKU, "gate", "release", str(file), "--root", str(work), *named], check=False)
    return 0


if __name__ == "__main__":
    sys.exit(main(*sys.argv[1:]))
`

// ReleaseVerifyScript is the fixed program of the verify container in the release form. Its
// arguments are the folder of the project copy, the file for the report, the project root in the
// image, the release ID and each gate file.
const ReleaseVerifyScript = `"""The fixed verify step of the release form of the Koodam gate Job (docs/evidence-gate.md).

Arguments: the folder of the project copy, the file for the report, the project root in the image,
the release ID and each gate file. The step runs nookku gate release verify --json on the newest
release record and prints its output. An entry of the project can write to the work volume, so the
step makes the expected release file again from its own arguments and the gate files of its own
image. A record with a different release file cannot be used, and the report has the exit code 2.
"""

import hashlib
import json
import pathlib
import subprocess
import sys
from importlib import metadata


def main(root: str, out: str, src: str, release: str, *paths: str) -> int:
    argv = [sys.executable, "-m", "nookku", "gate", "release", "verify", "--root", root, "--json"]
    done = subprocess.run(argv, capture_output=True, text=True, check=False)
    sys.stdout.write(done.stdout)
    sys.stderr.write(done.stderr)
    report = {"v": 2, "exit": done.returncode, "record": "", "subject": "", "verdict": ""}
    report.update(sha256="", format=0, nookku="")
    try:
        report["nookku"] = metadata.version("nookku")
        data = json.loads(done.stdout)
        folder, record = pathlib.Path(data["gate"]), data["result"]
        gates = [{"path": p, "sha256": hashlib.sha256(pathlib.Path(src, p).read_bytes()).hexdigest()} for p in paths]
        want = {"release": release, "subject": record["subject"], "gates": gates}
        if json.loads((folder / "release.json").read_bytes()) != want:
            raise ValueError("the release file of the record is not the declaration of the version")
        report.update(record=folder.name, subject=record["subject"], verdict=record["verdict"])
        report.update(format=record["v"])
        report["sha256"] = hashlib.sha256((folder / "record.json").read_bytes()).hexdigest()
    except (ValueError, KeyError, TypeError, OSError, metadata.PackageNotFoundError) as e:
        print(f"The release record cannot be used: {e!r}", file=sys.stderr)
        report["exit"] = 2
    pathlib.Path(out).write_text(json.dumps(report), encoding="utf-8")
    return 0


if __name__ == "__main__":
    sys.exit(main(*sys.argv[1:]))
`
