"""Plant each failure for examples/app-monitor, and record each alert with its times.

The processes are the real ones: one prober, one watch process and two receivers.
The record has no address, token or answer of the App.
"""

import argparse
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request

EXAMPLE = Path(__file__).resolve().parents[3] / "examples/app-monitor"
EXPECTED = {"id": "synthetic-1", "title": "Synthetic book"}
# The name, the path of the failure, and each alert that must come.
CASES = {
    "healthy": ("/lookup", []),
    "http_500_after_claim": ("/failed", ["metrics.app_errors", "probe.http_error"]),
    "wrong_result": ("/lookup-wrong", ["probe.wrong_result"]),
    "dependency_unavailable": ("/unavailable",
                               ["metrics.app_errors", "probe.dependency_unavailable"]),
    "missed_run": ("/lookup", ["batch.missed_run.1000"]),
    "stale_metrics": ("/lookup", ["metrics.metrics_stale"]),
    # The prober is the only client of the trial, so the metrics have no new sample.
    "stopped_prober": ("/lookup", ["metrics.no_samples", "probe.probe_stale"]),
    "stopped_cluster": ("/lookup", ["batch.batch_stale", "metrics.metrics_stale",
                                    "probe.unreachable"]),
    "stopped_monitor": ("/lookup", ["monitor.beat_missing"]),
    "dead_primary": ("/lookup-wrong", ["probe.wrong_result"]),
    "lost_answer": ("/lookup-wrong", ["probe.wrong_result"]),
    "no_acknowledgement": ("/lookup-wrong", ["probe.wrong_result"]),
}


def free_port():
    with socket.socket() as server:
        server.bind(("127.0.0.1", 0))
        return server.getsockname()[1]


class Trial:
    def __init__(self, args, name, folder):
        self.args, self.name, self.folder = args, name, folder
        self.period, self.processes, self.stop = args.period, {}, threading.Event()
        self.token = folder / "receiver-token"
        self.token.write_text(secrets.token_hex(16))
        self.ports = [free_port(), free_port()]
        self.batch, self.missed = True, 0
        self.environment = dict(os.environ)

    def config(self, path, url=None, namespace=None):
        config = {
            "version": 1, "app": self.args.app, "period_seconds": self.period, "confirm": 2,
            "acknowledge_seconds": 2 * self.period, "max_attempts": 4,
            "probe": {"url": (url or self.args.url.rstrip("/")) + path,
                      "token_file": self.args.token_file, "expected": EXPECTED,
                      "dependency_status": 503, "stale_seconds": 3 * self.period},
            "metrics": {"namespace": namespace or self.args.namespace,
                        "app_namespace": self.args.app_namespace, "app": self.args.app,
                        "error_share": 0.05, "window_seconds": 4 * self.period,
                        "stale_seconds": 3 * self.period},
            "batch": {"file": str(self.folder / "batch.prom"), "stale_seconds": 3 * self.period},
            "routes": [{"url": f"http://127.0.0.1:{port}", "token_file": str(self.token)}
                       for port in self.ports]}
        file = self.folder / "config.json"
        file.write_text(json.dumps(config))
        return str(file)

    def start(self, name, script, *options):
        self.end(name)
        self.processes[name] = subprocess.Popen(
            [sys.executable, "-B", str(EXAMPLE / script), *options], env=self.environment,
            stdout=subprocess.DEVNULL)

    def end(self, name):
        process = self.processes.pop(name, None)
        if process:
            process.terminate()
            process.wait()

    def monitor(self, command, config):
        self.start(command, "monitor.py", command, "--config", config,
                   "--folder", str(self.folder))

    def receiver(self, index, *options):
        self.start(f"receiver{index}", "receiver.py", "--port", str(self.ports[index]),
                   "--token-file", str(self.token), "--beat-limit", str(4 * self.period), *options)

    def observe_batch(self):
        """Stand in for examples/batch-alerts/collect.py, which has its own test."""
        while not self.stop.wait(self.period / 2):
            if self.batch:
                text = (f'koodam_example_batch_snapshot_timestamp_seconds{{a="b"}} {int(time.time())}\n'
                        f'koodam_example_batch_slot_missed{{slot="1000"}} {self.missed}\n')
                (self.folder / "next.prom").write_text(text)
                os.replace(self.folder / "next.prom", self.folder / "batch.prom")

    def state(self):
        try:
            return json.loads((self.folder / "state.json").read_text())
        except OSError:
            return {}

    def alerts(self, index):
        request = urllib.request.Request(
            f"http://127.0.0.1:{self.ports[index]}/alerts",
            headers={"Authorization": "Bearer " + self.token.read_text()})
        try:
            opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
            with opener.open(request, timeout=5) as answer:
                return json.load(answer)
        except OSError:
            return []

    def wait(self, condition, limit):
        end = time.monotonic() + limit
        while time.monotonic() < end:
            if condition():
                return True
            time.sleep(0.2)
        return False

    def plant(self, path):
        """Start the failure of the case."""
        if self.name == "stopped_prober":
            self.end("probe")
        elif self.name == "stopped_monitor":
            self.end("watch")
        elif self.name == "missed_run":
            self.missed = 1
        elif self.name == "stale_metrics":
            self.monitor("watch", self.config(path, namespace="no-such-namespace"))
        elif self.name == "stopped_cluster":
            self.batch = False
            self.environment["KUBECONFIG"] = str(self.folder / "no-cluster")
            config = self.config(path, url=f"http://127.0.0.1:{free_port()}")
            self.monitor("probe", config)
            self.monitor("watch", config)
        elif path != "/lookup":
            self.monitor("probe", self.config(path))

    def lose(self):
        """Read each request of the primary route, and close with no answer."""
        server = socket.create_server(("127.0.0.1", self.ports[0]))
        server.settimeout(0.5)
        while not self.stop.is_set():
            try:
                connection, _ = server.accept()
            except TimeoutError:
                continue
            with connection:
                connection.recv(4096)
        server.close()

    def run(self):
        path, expected = CASES[self.name]
        automatic = [] if self.name == "no_acknowledgement" else ["--acknowledge"]
        threads = [threading.Thread(target=self.observe_batch)]
        if self.name == "lost_answer":
            threads.append(threading.Thread(target=self.lose))
        elif self.name != "dead_primary":
            self.receiver(0, *automatic)
        self.receiver(1, *automatic)
        for thread in threads:
            thread.start()
        try:
            config = self.config("/lookup")
            self.monitor("probe", config)
            self.monitor("watch", config)
            # The first cycle has no earlier counters, so the healthy state needs more cycles.
            ready = self.wait(lambda: self.state().get("cycle", 0) >= 4
                              and not self.state()["pending"], 12 * self.period)
            early = [item for index in (0, 1) for item in self.alerts(index)]
            planted = time.time()
            self.plant(path)
            index = 1 if self.name in ("dead_primary", "lost_answer") else 0

            def names():
                found = [f"{item['signal']}.{item['reason']}" for item in self.alerts(index)]
                return sorted(found)
            if expected:
                self.wait(lambda: names() == expected, 10 * self.period)
                time.sleep((8 if self.name == "no_acknowledgement" else 2) * self.period)
            else:
                time.sleep(6 * self.period)
            incidents = self.state().get("incidents", {})
            return {
                "case": self.name, "ready": ready and not early, "expected": expected,
                "received": names(),
                "passed": ready and not early and names() == expected,
                "seconds_to_receipt": {
                    f"{item['signal']}.{item['reason']}": round(item["received"] - planted, 1)
                    for item in self.alerts(index)},
                "messages": [item["count"] for item in self.alerts(index)],
                "attempts": {key: [{"route": attempt["route"], "outcome": attempt["outcome"],
                                    "seconds": round(attempt["time"] - planted, 1)}
                                   for attempt in incident["attempts"]]
                             for key, incident in incidents.items()},
                "acknowledged": {key: bool(incident["acknowledged"])
                                 for key, incident in incidents.items()}}
        finally:
            self.stop.set()
            for name in list(self.processes):
                self.end(name)
            for thread in threads:
                thread.join()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True)
    parser.add_argument("--token-file", required=True)
    parser.add_argument("--namespace", required=True, help="Namespace of the claim-check pods")
    parser.add_argument("--app-namespace", required=True, help="Namespace of the App")
    parser.add_argument("--app", required=True)
    parser.add_argument("--period", type=int, default=30)
    parser.add_argument("--cases", default=",".join(CASES))
    args = parser.parse_args()
    results = []
    for name in args.cases.split(","):
        with tempfile.TemporaryDirectory() as folder:
            results.append(Trial(args, name, Path(folder)).run())
        print(json.dumps(results[-1]), file=sys.stderr, flush=True)
    print(json.dumps({"version": 1, "period_seconds": args.period, "cases": results}, indent=1))
    return 0 if all(result["passed"] for result in results) else 1


if __name__ == "__main__":
    sys.exit(main())
