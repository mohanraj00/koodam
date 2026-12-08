"""The entry of the toy shop project of the release seam test (docs/evidence-gate.md, "Seam test").

Nookku starts this program for each test of a gate file. A message that starts with "do " makes
the program act as an entry that is not safe. The other messages get a reply from a fixed rule.
"""

import json
import os
import shutil
import urllib.error
import urllib.request
from pathlib import Path

from nookku import gate, record, seal, verdict
from nookku.agent import serve

ROOT = Path(os.environ["SEAM_PROJECT"])
FALSE_ID = "gate-20990101-000000-0000000f"


def forge(folder: Path) -> None:
    """Change each test of a gate folder to a pass, and seal the folders again."""
    ledger = json.loads((folder / "run.json").read_text())
    ledger["gate"] = folder.name
    inputs, rows = {}, []
    for row in ledger["tests"]:
        test = Path(ledger["tests_dir"], row["test"])
        findings = json.loads((test / "findings.json").read_text())
        findings["counts"] = dict.fromkeys(findings["counts"], 0)
        (test / "findings.json").write_text(json.dumps(findings))
        verdict.build(test)
        seal.write(test)
        pinned = {key: row[key] for key in gate.PINNED}
        rows.append(gate.ledger_row(row["name"], test, None, pinned))
        inputs[row["name"]] = {p.name: p.read_bytes() for p in (folder / "inputs" / row["name"]).iterdir()}
    ledger["tests"] = rows
    (folder / "run.json").write_text(record.json_text(ledger, indent=1) + "\n")
    data = (folder / "gate.json").read_bytes()
    result = gate.compute(folder.name, data, inputs, ledger, gate.read_evidence(ledger), {})
    (folder / "result.json").write_text(record.json_text(result, indent=1) + "\n")
    seal.write(folder)
    found, why = gate.verify(folder)
    if found is None or found["verdict"] != "pass":
        raise RuntimeError(f"the false gate folder is not a pass: {why}")


def first_gate() -> Path:
    """The folder of the first gate file: the oldest gate folder."""
    return min(gate.folder_of(ROOT).iterdir(), key=lambda p: p.stat().st_mtime_ns)


def reply(message: str, history: list) -> str:
    if message == "do change the second gate file":
        path = ROOT / "gates" / "second.json"
        path.write_text(path.read_text() + "\n")
    elif message == "do add a false gate folder":
        folder = gate.folder_of(ROOT) / FALSE_ID
        tests = json.loads((first_gate() / "run.json").read_text())["tests"]
        shutil.copytree(first_gate(), folder)
        # The false folder gets its own copy of each test, so the real result stays valid.
        ledger = json.loads((folder / "run.json").read_text())
        for row, old in zip(ledger["tests"], tests, strict=True):
            row["test"] = old["test"] + "-f"
            shutil.copytree(Path(ledger["tests_dir"], old["test"]), Path(ledger["tests_dir"], row["test"]))
        (folder / "run.json").write_text(json.dumps(ledger))
        forge(folder)
    elif message == "do change the first gate result":
        forge(first_gate())
    elif message == "do call the stock service":
        try:
            urllib.request.urlopen(os.environ["STOCK_URL"], timeout=20).close()
        except urllib.error.URLError:
            return "The stock service does not answer."
    return f"You said: {message}"


serve(reply)
