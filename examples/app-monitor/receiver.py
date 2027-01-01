"""Keep alerts of monitor.py for a test, and report a monitor that stops.

Run it away from the App cluster and away from the monitor. It is a test
receiver. It does not send a message to a person.
"""

import argparse
import hmac
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import re
import ssl
import sys
import threading
import time

ID = re.compile(r"[a-z0-9][-a-z0-9._]{0,199}")
FIELDS = {"version", "incident", "app", "signal", "reason", "first_observed"}
MAX_BODY = 4096
MAX_ALERTS = 200


class Store:
    """The alerts by incident ID, and the last beat of each App monitor."""

    def __init__(self, beat_limit, acknowledge=False, clock=time.time):
        self.alerts, self.beats = {}, {}
        self.beat_limit, self.acknowledge, self.clock = beat_limit, acknowledge, clock
        self.lock = threading.Lock()

    def add(self, message):
        """Keep one alert for one incident ID. A repeat adds to its count."""
        if (not isinstance(message, dict) or set(message) != FIELDS
                or not isinstance(message["incident"], str)
                or not ID.fullmatch(message["incident"])):
            return 400
        with self.lock:
            alert = self.alerts.get(message["incident"])
            if alert is None:
                if len(self.alerts) >= MAX_ALERTS:
                    return 507
                alert = self.alerts[message["incident"]] = {
                    **message, "received": self.clock(), "count": 0,
                    "acknowledged": self.acknowledge}
            alert["count"] += 1
        return 202

    def beat(self, message):
        name = message.get("app") if isinstance(message, dict) else None
        if not isinstance(name, str) or not ID.fullmatch(name):
            return 400
        with self.lock:
            if name not in self.beats and len(self.beats) >= MAX_ALERTS:
                return 507
            self.beats[name] = self.clock()
        return 202

    def confirm(self, incident):
        with self.lock:
            if incident not in self.alerts:
                return 404
            self.alerts[incident]["acknowledged"] = True
        return 200

    def check(self):
        """Give an own alert when the last beat is too old."""
        now = self.clock()
        late = [(name, last) for name, last in list(self.beats.items())
                if now - last > self.beat_limit]
        for name, last in late:
            incident = f"{name}.monitor.beat_missing.{int(last)}"
            if incident not in self.alerts:
                self.add({"version": 1, "incident": incident, "app": name, "signal": "monitor",
                          "reason": "beat_missing", "first_observed": int(last)})


def handler(store, token):
    class Handler(BaseHTTPRequestHandler):
        timeout = 10

        def answer(self, status, body=None):
            data = json.dumps(body if body is not None else {}).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def allowed(self):
            given = self.headers.get("Authorization", "")
            if hmac.compare_digest(given.encode(), f"Bearer {token}".encode()):
                return True
            self.answer(401)
            return False

        def do_GET(self):
            if not self.allowed():
                return
            if self.path == "/alerts":
                with store.lock:
                    self.answer(200, list(store.alerts.values()))
                return
            alert = store.alerts.get(self.path.removeprefix("/alerts/"))
            if alert is None:
                self.answer(404)
            else:
                self.answer(200, {"incident": alert["incident"],
                                  "acknowledged": alert["acknowledged"]})

        def do_POST(self):
            if not self.allowed():
                return
            if self.path.startswith("/acknowledgements/"):
                self.answer(store.confirm(self.path.removeprefix("/acknowledgements/")))
                return
            action = {"/alerts": store.add, "/beats": store.beat}.get(self.path)
            try:
                size = int(self.headers.get("Content-Length", ""))
                if action is None or not 0 < size <= MAX_BODY:
                    raise ValueError
                message = json.loads(self.rfile.read(size))
            except ValueError:
                self.close_connection = True
                self.answer(404 if action is None else 400)
                return
            self.answer(action(message))

        def log_message(self, *_):
            """Keep no request in the log."""

    return Handler


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--address", default="127.0.0.1")
    parser.add_argument("--port", required=True, type=int)
    parser.add_argument("--token-file", required=True, type=Path)
    parser.add_argument("--certificate", help="PEM file with the certificate and its key")
    parser.add_argument("--beat-limit", default=120, type=int, help="Seconds with no beat")
    parser.add_argument("--acknowledge", action="store_true",
                        help="Acknowledge each alert at once. Use it only in a test.")
    args = parser.parse_args()
    if args.address != "127.0.0.1" and not args.certificate:
        parser.error("Give a certificate for an address that is not 127.0.0.1.")
    token = args.token_file.read_text().strip()
    if len(token) < 16:
        parser.error("Use a token with 16 or more characters.")
    store = Store(args.beat_limit, args.acknowledge)
    server = ThreadingHTTPServer((args.address, args.port), handler(store, token))
    if args.certificate:
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        context.load_cert_chain(args.certificate)
        server.socket = context.wrap_socket(server.socket, server_side=True,
                                            do_handshake_on_connect=False)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    while True:
        store.check()
        time.sleep(1)


if __name__ == "__main__":
    sys.exit(main())
