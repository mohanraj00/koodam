"""Expected slot evidence and refusal of an incomplete snapshot."""

from datetime import datetime, timezone
import importlib.util
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import patch
from contextlib import redirect_stderr, redirect_stdout
from io import StringIO
import subprocess

SPEC = importlib.util.spec_from_file_location(
    "batch_alerts", Path(__file__).resolve().parents[1] / "examples/batch-alerts/collect.py")
batch = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(batch)
ARGS = SimpleNamespace(namespace="library-jobs", cronjob="check-feeds",
                       first_slot=1000, period=600, slots=2, start_limit=60)


def job(slot, cronjob="check-feeds"):
    timestamp = datetime.fromtimestamp(slot, timezone.utc).isoformat()
    return {"kind": "Job", "metadata": {
        "ownerReferences": [{"kind": "CronJob", "name": cronjob, "controller": True}],
        "annotations": {batch.JOB_TIMESTAMP: timestamp}}}


def agent(slot, phase):
    return {"metadata": {"labels": {batch.SLOT_LABEL: str(slot),
                                    batch.SCHEDULE_LABEL: "check-feeds"}},
            "status": {"phase": phase}}


class BatchAlertsTest(unittest.TestCase):
    def samples(self, now, objects, agents):
        lines = batch.collect(ARGS, now, objects, agents).splitlines()
        base = 'namespace="library-jobs",cronjob="check-feeds",'
        return {line.replace(batch.PREFIX, "").replace(base, "") for line in lines
                if "slot=" in line and line.endswith(" 1")}

    def test_expected_slots(self):
        cases = [
            ("inside the time limit", 1060, [], [], set()),
            ("started before the limit", 1059, [job(1000)], [agent(1000, "Pending")], set()),
            ("no starter Job", 1061, [job(1000, "other"), {
                "kind": "CronJob", "metadata": {"name": ARGS.cronjob},
                "spec": {"suspend": True}}], [],
             {'slot_missed{slot="1000",reason="missing_job"} 1'}),
            ("starter but no Agent", 1061, [job(1000)], [],
             {'slot_missed{slot="1000",reason="missing_agent"} 1'}),
            ("failed run", 1061, [job(1000)], [agent(1000, "Failed")],
             {'slot_failed{slot="1000"} 1'}),
            ("a later slot succeeds", 1661, [job(1000), job(1600)],
             [agent(1000, "Failed"), agent(1600, "Succeeded")],
             {'slot_failed{slot="1000"} 1'}),
            ("same slot retry pending", 1661, [job(1000), job(1600)],
             [agent(1000, "Failed"), agent(1000, "Running"), agent(1600, "Succeeded")],
             {'slot_failed{slot="1000"} 1'}),
            ("same slot retry succeeds", 1661, [job(1000), job(1600)],
             [agent(1000, "Failed"), agent(1000, "Succeeded"), agent(1600, "Succeeded")], set()),
        ]
        for name, now, objects, agents, expected in cases:
            with self.subTest(name=name):
                self.assertEqual(self.samples(now, objects, agents), expected)

    def test_retention(self):
        snapshot = batch.collect(ARGS, 2200, [], [])
        self.assertNotIn('slot="1000"', snapshot)
        self.assertIn('slot="1600"', snapshot)
        self.assertIn('slot="2200"', snapshot)

    def test_missing_timestamp(self):
        obj = job(1000)
        del obj["metadata"]["annotations"]
        with self.assertRaises(KeyError):
            batch.collect(ARGS, 1061, [obj], [])

    def test_failed_list_publishes_no_snapshot(self):
        command = ["collect.py", "--namespace", ARGS.namespace, "--cronjob",
                   ARGS.cronjob, "--first-slot", str(ARGS.first_slot)]
        with patch("sys.argv", command), patch.object(batch, "get_objects", side_effect=[
                [], subprocess.CalledProcessError(1, "kubectl")]):
            with redirect_stdout(StringIO()) as out, redirect_stderr(StringIO()) as err:
                self.assertEqual(batch.main(), 1)
        self.assertEqual(out.getvalue(), "")
        self.assertEqual(err.getvalue(), "Batch observation failed.\n")
