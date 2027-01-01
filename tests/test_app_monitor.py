"""The example App monitor: classification, incidents, delivery and its receiver."""

import copy
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import importlib.util
import json
from pathlib import Path
import socket
import tempfile
import threading
import traceback
import unittest
from unittest import mock

FOLDER = Path(__file__).resolve().parents[1] / "examples/app-monitor"


def load(name):
    spec = importlib.util.spec_from_file_location(f"app_monitor_{name}", FOLDER / f"{name}.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


monitor, receiver = load("monitor"), load("receiver")
TOKEN = "test-token-0123456789"
SECRET = "private-answer-text"
EXPECTED = {"id": "synthetic-1", "title": "Synthetic book"}


class Clock:
    def __init__(self):
        self.now = 10000

    def __call__(self):
        return self.now


class AppMonitorTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder, self.clock = Path(folder.name), Clock()
        (self.folder / "token").write_text(TOKEN + "\n")
        self.answer = (200, json.dumps(EXPECTED))
        self.totals = {"requests": 0, "errors": 0, "accepted": 0}
        self.replica = "pod-1/0"
        self.stores = [receiver.Store(120, True, self.clock) for _ in range(2)]
        test = self

        class App(BaseHTTPRequestHandler):
            def do_GET(self):
                test.seen = self.headers.get("Authorization")
                status, body = test.answer
                self.send_response(status)
                if status == 302:
                    self.send_header("Location", "/other")
                self.end_headers()
                self.wfile.write(body.encode())

            def log_message(self, *_):
                pass

        self.app = self.serve(App)
        self.config = {
            "version": 1, "app": "catalogue", "period_seconds": 30, "confirm": 2,
            "acknowledge_seconds": 60, "max_attempts": 6,
            "probe": {"url": self.app, "token_file": str(self.folder / "token"),
                      "expected": EXPECTED, "dependency_status": 503, "stale_seconds": 90,
                      "timeout_seconds": 1},
            "metrics": {"namespace": "checks", "app_namespace": "dev", "app": "catalogue", "error_share": 0.05,
                        "window_seconds": 120, "stale_seconds": 90},
            "batch": {"file": str(self.folder / "batch.prom"), "stale_seconds": 180},
            "routes": [self.route(self.serve(receiver.handler(store, TOKEN)))
                       for store in self.stores]}
        self.missed, self.batch_runs, self.probe_runs, self.scrape_runs = [], True, True, True

    def serve(self, handler):
        server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
        threading.Thread(target=server.serve_forever, args=(0.01,), daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return f"http://127.0.0.1:{server.server_port}"

    def route(self, url):
        return {"url": url, "token_file": str(self.folder / "token"), "timeout_seconds": 1}

    def closed_port(self):
        with socket.socket() as free:
            free.bind(("127.0.0.1", 0))
            return f"http://127.0.0.1:{free.getsockname()[1]}"

    def scrape(self, _):
        if not self.scrape_runs:
            raise OSError
        return {self.replica: dict(self.totals)}

    def cycles(self, count=1, traffic=True):
        for _ in range(count):
            self.clock.now += 30
            if self.probe_runs:
                reason = monitor.probe(self.config)
                (self.folder / "probe.json").write_text(
                    json.dumps({"time": self.clock.now, "reason": reason}))
            if traffic:
                self.totals["requests"] += 1
                self.totals["accepted"] += 1
                self.totals["errors"] += self.answer[0] >= 500
            if self.batch_runs:
                lines = [f'koodam_example_batch_snapshot_timestamp_seconds{{a="b"}} {self.clock.now}']
                lines += [f'koodam_example_batch_slot_{metric}{{slot="{slot}"}} 1'
                          for metric, slot in self.missed]
                (self.folder / "batch.prom").write_text("\n".join(lines))
            signals = monitor.cycle(self.config, self.folder, self.clock, self.scrape)
        return signals

    def alerts(self, store=0):
        return sorted(f"{item['signal']}.{item['reason']}"
                      for item in self.stores[store].alerts.values())

    def state(self):
        return json.loads((self.folder / "state.json").read_text())

    def test_healthy(self):
        self.assertEqual(self.cycles(5), {"probe": [], "metrics": [], "batch": []})
        self.assertEqual(self.alerts(), [])
        self.assertEqual(self.seen, f"Bearer {TOKEN}")

    def test_each_failure_has_its_alert(self):
        def set_answer(status, body=""):
            self.answer = (status, body or SECRET)

        cases = [
            ("HTTP 500 after an accepted claim", lambda: set_answer(500),
             ["metrics.app_errors", "probe.http_error"]),
            ("HTTP 200 with a wrong value", lambda: set_answer(200, '{"id": "%s"}' % SECRET),
             ["probe.wrong_result"]),
            ("HTTP 200 with no JSON", lambda: set_answer(200), ["probe.wrong_result"]),
            ("dependency not available", lambda: set_answer(503),
             ["metrics.app_errors", "probe.dependency_unavailable"]),
            ("credential refused", lambda: set_answer(401), ["probe.credential_refused"]),
            ("redirect", lambda: set_answer(302), ["probe.http_error"]),
            ("missed run", lambda: self.missed.append(("missed", 9000)),
             ["batch.missed_run.9000"]),
            ("failed run", lambda: self.missed.append(("failed", 9000)),
             ["batch.failed_run.9000"]),
            ("stale metrics", lambda: setattr(self, "scrape_runs", False),
             ["metrics.metrics_stale"]),
            ("stopped prober", lambda: setattr(self, "probe_runs", False), ["probe.probe_stale"]),
            ("stopped observer", lambda: setattr(self, "batch_runs", False),
             ["batch.batch_stale"]),
        ]
        for name, fail, expected in cases:
            with self.subTest(name):
                self.setUp()
                self.cycles(3)
                start = self.clock.now
                fail()
                self.cycles(10)
                self.assertEqual(self.alerts(), expected)
                text = json.dumps(list(self.stores[0].alerts.values()))
                for store in self.stores[0].alerts.values():
                    self.assertEqual(store["count"], 1)
                    self.assertLessEqual(store["received"] - start, 300)
                for path in self.folder.glob("*.*"):
                    text += path.read_text()
                self.assertNotIn(SECRET, text)
                self.assertNotIn(TOKEN, text)

    def test_a_bad_token_is_not_in_the_error(self):
        for text in (f"{TOKEN}\n{SECRET}", f"{TOKEN}\r\nX-Other: 1", f"{TOKEN}\u2028", "", "a b"):
            with self.subTest(text=text):
                (self.folder / "token").write_text(text)
                self.seen = None
                with self.assertRaises(OSError) as caught:
                    monitor.request(self.config["probe"], "GET")
                shown = "".join(traceback.format_exception(caught.exception))
                self.assertNotIn(TOKEN, shown)
                self.assertNotIn(SECRET, shown)
                self.assertIsNone(self.seen)
                self.assertEqual(monitor.probe(self.config), "unreachable")

    def test_the_path_has_one_slash(self):
        lines = []

        class Adapter(BaseHTTPRequestHandler):
            def do_GET(self):
                lines.append(self.requestline.split()[1])
                self.send_response(200)
                self.end_headers()

            def log_message(self, *_):
                pass

        base = self.serve(Adapter)
        for end, suffix in (("", ""), ("", "/alerts"), ("/", "/alerts"), ("/v1", "/alerts"),
                            ("/v1/", "/alerts"), ("/v1/", ""), ("/v1?a=b", "/alerts")):
            monitor.request({"url": base + end}, "GET", suffix)
        self.assertEqual(lines, ["/", "/alerts", "/alerts", "/v1/alerts", "/v1/alerts", "/v1/",
                                 "/v1/alerts?a=b"])

    def test_stopped_cluster(self):
        self.cycles(3)
        self.config["probe"]["url"] = self.closed_port()
        self.scrape_runs = self.batch_runs = False
        self.cycles(10, traffic=False)
        self.assertEqual(self.alerts(),
                         ["batch.batch_stale", "metrics.metrics_stale", "probe.unreachable"])

    def test_zero_samples_are_unknown(self):
        self.cycles(3)
        self.assertEqual(self.cycles(6, traffic=False)["metrics"], ["no_samples"])
        self.assertEqual(self.alerts(), ["metrics.no_samples"])

    def test_counter_reset_and_gap(self):
        self.totals = {"requests": 500, "errors": 400, "accepted": 500}
        self.assertEqual(self.cycles(3)["metrics"], [])
        self.replica, self.totals = "pod-1/1", {"requests": 0, "errors": 0, "accepted": 0}
        self.assertEqual(self.cycles()["metrics"], [])
        self.scrape_runs = False
        self.cycles(5)
        self.scrape_runs, self.totals["errors"] = True, self.totals["errors"] + 50
        self.assertEqual(self.cycles(2)["metrics"], [])

    def test_one_bad_cycle_gives_no_alert(self):
        self.cycles(3)
        self.answer = (200, "{}")
        self.cycles()
        self.answer = (200, json.dumps(EXPECTED))
        self.cycles(3)
        self.assertEqual(self.alerts(), [])

    def test_recovery_and_a_new_incident(self):
        self.cycles(3)
        for _ in range(2):
            self.answer = (200, "{}")
            self.cycles(3)
            # A stopped prober is unknown. It does not close the incident.
            self.probe_runs = False
            self.cycles(6)
            self.assertIn("probe.wrong_result", self.state()["incidents"])
            self.probe_runs, self.answer = True, (200, json.dumps(EXPECTED))
            self.cycles(3)
            self.assertEqual(self.state()["incidents"], {})
        self.assertEqual(self.alerts().count("probe.wrong_result"), 2)

    def test_unknown_starts_the_recovery_count_again(self):
        self.cycles(3)
        self.answer = (200, "{}")
        self.cycles(3)
        self.answer = (200, json.dumps(EXPECTED))
        self.cycles()
        self.probe_runs = False
        (self.folder / "probe.json").unlink()
        self.assertEqual(self.cycles()["probe"], ["probe_stale"])
        self.probe_runs = True
        self.cycles()
        self.assertIn("probe.wrong_result", self.state()["incidents"])
        self.cycles()
        self.assertNotIn("probe.wrong_result", self.state()["incidents"])

    def test_stop_during_delivery_keeps_the_attempt(self):
        self.cycles(3)
        self.answer = (200, "{}")
        self.cycles()

        # The route gets the message, and the monitor stops before the answer.
        def stop(*args):
            real(*args)
            raise KeyboardInterrupt

        real = monitor.send
        with mock.patch.object(monitor, "send", stop), self.assertRaises(KeyboardInterrupt):
            self.cycles()
        incident = self.state()["incidents"]["probe.wrong_result"]
        self.assertEqual([item["outcome"] for item in incident["attempts"]], ["unknown"])
        self.stores[0].acknowledge = False
        self.stores[0].alerts[incident["id"]]["acknowledged"] = False
        self.cycles()
        incident = self.state()["incidents"]["probe.wrong_result"]
        self.assertEqual([item["route"] for item in incident["attempts"]], [0, 1])
        self.assertEqual(incident["acknowledged"]["route"], 1)
        self.assertEqual([item["count"] for item in self.stores[0].alerts.values()], [1])

    def test_bad_batch_slot_is_unknown(self):
        self.missed = [("missed", "x")]
        self.assertEqual(self.cycles()["batch"], ["batch_stale"])

    def test_dead_primary_uses_the_alternate_in_the_same_cycle(self):
        self.config["routes"][0]["url"] = self.closed_port()
        self.cycles(3)
        self.answer = (200, "{}")
        self.cycles(2)
        incident = self.state()["incidents"]["probe.wrong_result"]
        self.assertEqual([item["outcome"] for item in incident["attempts"]],
                         ["not_sent", "accepted"])
        self.assertEqual(incident["acknowledged"]["route"], 1)
        self.assertEqual(self.alerts(1), ["probe.wrong_result"])

    def test_lost_answer_is_unknown(self):
        store = self.stores[0]

        class Silent(receiver.handler(store, TOKEN)):
            def answer(self, status, body=None):
                self.close_connection = True

        self.config["routes"][0] = self.route(self.serve(Silent))
        self.cycles(3)
        self.answer = (200, "{}")
        self.cycles(2)
        incident = self.state()["incidents"]["probe.wrong_result"]
        self.assertEqual([item["outcome"] for item in incident["attempts"]],
                         ["unknown", "accepted"])
        self.assertEqual(incident["acknowledged"]["route"], 1)
        self.assertEqual(set(store.alerts), set(self.stores[1].alerts))

    def test_no_acknowledgement(self):
        for store in self.stores:
            store.acknowledge = False
        self.cycles(3)
        self.answer = (200, "{}")
        self.cycles(20)
        incident = self.state()["incidents"]["probe.wrong_result"]
        self.assertEqual([item["route"] for item in incident["attempts"]], [0, 1] * 3)
        self.assertIsNone(incident["acknowledged"])
        for store in self.stores:
            self.assertEqual([item["count"] for item in store.alerts.values()], [3])
        # A late acknowledgement counts, and it needs no new message.
        self.assertEqual(self.stores[1].confirm(incident["id"]), 200)
        self.cycles()
        incident = self.state()["incidents"]["probe.wrong_result"]
        self.assertEqual(incident["acknowledged"]["route"], 1)
        self.assertEqual(len(incident["attempts"]), 6)

    def test_receiver_reports_a_stopped_monitor_one_time(self):
        self.cycles(2)
        last = self.clock.now
        for step in (120, 1, 60):
            self.clock.now += step
            for store in self.stores:
                store.check()
        for store in self.stores:
            self.assertEqual(list(store.alerts), [f"catalogue.monitor.beat_missing.{last}"])

    def test_receiver_refuses_a_bad_request(self):
        route = self.config["routes"][0]
        good = {"version": 1, "incident": "a.b.1", "app": "a", "signal": "b", "reason": "b",
                "first_observed": 1}
        post = lambda body, target=route: monitor.request(target, "POST", "/alerts", body)[0]
        self.assertEqual(post(json.dumps(good)), 202)
        for body in ("{", "[]", json.dumps({**good, "text": "x"}),
                     json.dumps({**good, "incident": "<b>"}), json.dumps({**good, "incident": 1}),
                     "x" * 5000):
            self.assertEqual(post(body), 400)
        self.assertEqual(post(json.dumps(good), {"url": route["url"]}), 401)
        self.assertEqual(len(self.stores[0].alerts), 1)

    def test_configuration(self):
        path = self.folder / "config.json"
        example = json.loads((FOLDER / "config.example.json").read_text())
        path.write_text(json.dumps(example))
        self.assertEqual(monitor.load(path), example)
        for change in (lambda c: c["probe"].update(url="http://catalogue.example.com/"),
                       lambda c: c["probe"].update(url="https://user:word@example.com/"),
                       lambda c: c["routes"].pop(), lambda c: c.update(app="<b>"),
                       lambda c: c.update(confirm=0), lambda c: c["metrics"].update(error_share=0),
                       lambda c: c["metrics"].update(window_seconds=90),
                       lambda c: c["metrics"].update(app_namespace="dev,a=b")):
            config = copy.deepcopy(example)
            change(config)
            path.write_text(json.dumps(config))
            with self.assertRaises(ValueError):
                monitor.load(path)

    def test_scrape_selects_the_app_namespace(self):
        # The check pods of 2 Apps with the same name are in one namespace.
        listed = mock.Mock(stdout=b'{"items": []}')
        with mock.patch.object(monitor.subprocess, "run", return_value=listed) as run, self.assertRaises(ValueError):
            monitor.scrape({"namespace": "checks", "app_namespace": "dev", "app": "catalogue"})
        command = run.call_args.args[0]
        self.assertEqual(command[command.index("-l") + 1],
                         "koodam.dev/claim-namespace=dev,koodam.dev/claim-app=catalogue")

    def test_counters(self):
        text = ('# TYPE koodam_app_requests_total counter\n'
                'koodam_app_requests_total{app="a",status_class="2xx"} 3\n'
                'koodam_app_requests_total{app="a",status_class="5xx"} 1\n'
                'koodam_app_claim_decisions_total{app="a",reason="ok"} 4\n'
                'koodam_app_claim_decisions_total{app="a",reason="time"} 2\n')
        self.assertEqual(monitor.counters(text), {"requests": 4, "errors": 1, "accepted": 4})
        with self.assertRaises(ValueError):
            monitor.counters("up 1\n")


if __name__ == "__main__":
    unittest.main()
