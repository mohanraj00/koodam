"""Make a Prometheus textfile snapshot for one declared batch schedule."""

import argparse
from datetime import datetime
import json
import re
import subprocess
import sys
import time

SCHEDULE_LABEL = "batch.koodam.dev/schedule"
SLOT_LABEL = "batch.koodam.dev/slot"
JOB_TIMESTAMP = "batch.kubernetes.io/cronjob-scheduled-timestamp"
PREFIX = "koodam_example_batch_"


def get_objects(namespace, resources, *options):
    result = subprocess.run(
        ["kubectl", "-n", namespace, "get", resources, *options,
         "--request-timeout=15s", "-o", "json"],
        capture_output=True, check=True, timeout=20,
    )
    return json.loads(result.stdout)["items"]


def collect(args, now, objects, agents):
    """Use expected slots from the declaration and evidence from the API."""
    last = args.first_slot + (now - args.first_slot) // args.period * args.period
    slots = range(max(args.first_slot, last - (args.slots - 1) * args.period),
                  last + 1, args.period)
    jobs = set()
    cronjob = None
    for obj in objects:
        metadata = obj["metadata"]
        if obj["kind"] == "CronJob" and metadata["name"] == args.cronjob:
            cronjob = obj
        if obj["kind"] != "Job":
            continue
        if any(ref.get("controller") and ref["kind"] == "CronJob"
               and ref["name"] == args.cronjob
               for ref in metadata.get("ownerReferences", [])):
            # An old Job without the timestamp cannot be assigned to a slot.
            timestamp = datetime.fromisoformat(metadata["annotations"][JOB_TIMESTAMP])
            if timestamp.tzinfo is None:
                raise ValueError("Scheduled time has no zone.")
            jobs.add(int(timestamp.timestamp()))

    phases = {}
    for agent in agents:
        labels = agent["metadata"].get("labels", {})
        if labels.get(SCHEDULE_LABEL) == args.cronjob and SLOT_LABEL in labels:
            phases.setdefault(labels[SLOT_LABEL], set()).add(
                agent.get("status", {}).get("phase"))

    def sample(metric, value, **labels):
        labels = {"namespace": args.namespace, "cronjob": args.cronjob, **labels}
        label_text = ",".join(f"{key}={json.dumps(label)}" for key, label in labels.items())
        return f"{PREFIX}{metric}{{{label_text}}} {value}"

    series = {
        "snapshot_timestamp_seconds": [sample("snapshot_timestamp_seconds", now)],
        "cronjob_present": [sample("cronjob_present", int(cronjob is not None))],
        "cronjob_suspended": [sample("cronjob_suspended", int(bool(cronjob and cronjob["spec"].get("suspend"))))],
        "slot_missed": [],
        "slot_failed": [],
    }
    for slot in slots:
        attempts = phases.get(str(slot), set())
        late = now > slot + args.start_limit and not attempts
        series["slot_missed"] += [
            sample("slot_missed", int(late and slot not in jobs),
                   slot=str(slot), reason="missing_job"),
            sample("slot_missed", int(late and slot in jobs),
                   slot=str(slot), reason="missing_agent"),
        ]
        series["slot_failed"].append(
            sample("slot_failed", int("Failed" in attempts and "Succeeded" not in attempts),
                   slot=str(slot)))
    lines = []
    for metric, values in series.items():
        lines += [f"# TYPE {PREFIX}{metric} gauge", *values]
    return "\n".join(lines) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--namespace", required=True)
    parser.add_argument("--cronjob", required=True)
    parser.add_argument("--first-slot", required=True, type=int, help="First expected UTC epoch time")
    parser.add_argument("--period", default=86400, type=int, help="Seconds between slots")
    parser.add_argument("--slots", default=8, type=int, help="Number of recent expected slots")
    parser.add_argument("--start-limit", default=300, type=int, help="Seconds to start an Agent")
    args = parser.parse_args()
    for name in (args.namespace, args.cronjob):
        if not re.fullmatch(r"[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?", name):
            parser.error("Use DNS labels for namespace and CronJob name.")
    if not (args.first_slot > 0 and args.period >= 60 and 1 <= args.slots <= 8
            and 0 < args.start_limit < args.period):
        parser.error("Use a positive first slot, a period of at least 60s, "
                     "1 to 8 slots and a start limit shorter than the period.")
    try:
        now = int(time.time())
        objects = get_objects(args.namespace, "cronjobs,jobs")
        agents = get_objects(args.namespace, "agents.core.koodam.dev",
                             "-l", f"{SCHEDULE_LABEL}={args.cronjob}")
        # Publish only a complete snapshot. Never print raw API errors or objects.
        print(collect(args, now, objects, agents), end="")
    except (subprocess.SubprocessError, OSError, ValueError, KeyError, TypeError):
        print("Batch observation failed.", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
