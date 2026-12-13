"""A secret store for the e2e test. It gives the content of one file of /data for each name.

Each request needs the token of the environment variable TOKEN. The server writes no log, so a
value or the token cannot get into the log of the pod.
"""

import hmac
import json
import os
import pathlib
import re
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

DATA = pathlib.Path("/data")
AUTHORIZATION = ("Bearer " + os.environ["TOKEN"]).encode()


class Store(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            return self.reply(200, {})
        if not hmac.compare_digest(self.headers.get("Authorization", "").encode(), AUTHORIZATION):
            return self.reply(401, {})
        name = re.fullmatch(r"/v1/([a-z][a-z-]*)", self.path)
        if name is None or not (DATA / name[1]).is_file():
            return self.reply(404, {})
        return self.reply(200, {"value": (DATA / name[1]).read_text()})

    def reply(self, status, body):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass


ThreadingHTTPServer(("", 8080), Store).serve_forever()
