"""A synthetic OIDC issuer for the browser sign-in test of docs/app-signin.md. It is a fixture only.

The issuer signs RS256 tokens with the test key in the folder KEYS, by default /keys. It has a
sign-in page, the authorization endpoint with PKCE, the token endpoint with refresh, and the end
session endpoint. It writes no token, no code and no secret to its log. It writes each value that
it gives out to the file ISSUED, by default /tmp/issued, one "kind value" pair on each line. Thus
the test can look for each value in the logs, the events and the status of the cluster.
"""

import base64
import hashlib
import hmac
import http.server
import json
import os
import secrets
import threading
import time
import urllib.parse

KEYS = os.environ.get("KEYS", "/keys")
with open(os.path.join(KEYS, "key.json")) as f:
    KEY = json.load(f)
with open(os.path.join(KEYS, "client-secret")) as f:
    CLIENT_SECRET = f.read().strip()
ISSUER, AUDIENCE = os.environ["ISSUER"], os.environ["AUDIENCE"]
CLIENT_ID, KID = os.environ["CLIENT_ID"], os.environ["KID"]
ISSUED = os.environ.get("ISSUED", "/tmp/issued")
# The users of the sign-in page: the life of their tokens in seconds, and a refresh token or not.
USERS = {"e2e-reader": (600, True), "e2e-short": (10, False), "e2e-refresh": (10, True)}
# The DigestInfo prefix of SHA-256 for a PKCS #1 v1.5 signature (RFC 8017, section 9.2).
SHA256_INFO = bytes.fromhex("3031300d060960864801650304020105000420")

lock = threading.Lock()
codes = {}
refresh = {}


def log(text):
    print(time.strftime("%H:%M:%S"), text, flush=True)


def issued(kind, value):
    with lock, open(ISSUED, "a") as f:
        f.write(kind + " " + value + "\n")


def b64(data):
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode()


def sign(kind, claims):
    head = b64(json.dumps({"alg": "RS256", "kid": KID, "typ": "JWT"}).encode())
    data = head + "." + b64(json.dumps(claims).encode())
    n, d = int(KEY["n"]), int(KEY["d"])
    size = (n.bit_length() + 7) // 8
    info = SHA256_INFO + hashlib.sha256(data.encode()).digest()
    block = b"\x00\x01" + b"\xff" * (size - len(info) - 3) + b"\x00" + info
    token = data + "." + b64(pow(int.from_bytes(block, "big"), d, n).to_bytes(size, "big"))
    issued(kind, token)
    return token


def tokens(user, nonce):
    life, with_refresh = USERS[user]
    now = int(time.time())
    claims = {"iss": ISSUER, "sub": user, "tenant": "team-e2e", "iat": now, "exp": now + life}
    answer = {
        "token_type": "Bearer",
        "expires_in": life,
        "access_token": sign("access", dict(claims, aud=AUDIENCE, jti=secrets.token_hex(8))),
        "id_token": sign("id", dict(claims, aud=CLIENT_ID, **({"nonce": nonce} if nonce else {}))),
    }
    if with_refresh:
        value = secrets.token_urlsafe(32)
        issued("refresh", value)
        with lock:
            refresh[value] = user
        answer["refresh_token"] = value
    return answer


def subject(token):
    try:
        part = token.split(".")[1]
        return json.loads(base64.urlsafe_b64decode(part + "=" * (-len(part) % 4)))["sub"]
    except Exception:
        return ""


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        url = urllib.parse.urlsplit(self.path)
        query = dict(urllib.parse.parse_qsl(url.query))
        if url.path == "/healthz":
            self.answer(200, "text/plain", "ok")
        elif url.path == "/authorize":
            self.authorize(query)
        elif url.path == "/endsession":
            self.end_session(query)
        else:
            self.answer(404, "text/plain", "not found")

    def do_POST(self):
        if self.path != "/token":
            return self.answer(404, "text/plain", "not found")
        size = int(self.headers.get("Content-Length") or 0)
        form = dict(urllib.parse.parse_qsl(self.rfile.read(size).decode()))
        if not self.client_ok(form):
            log("token refused: client")
            return self.json(401, {"error": "invalid_client"})
        grant = form.get("grant_type")
        if grant == "authorization_code":
            with lock:
                entry = codes.pop(form.get("code", ""), None)
            verifier = form.get("code_verifier", "")
            challenge = b64(hashlib.sha256(verifier.encode()).digest())
            if entry is None or time.time() - entry["time"] > 60:
                log("token refused: code")
                return self.json(400, {"error": "invalid_grant"})
            if form.get("redirect_uri") != entry["redirect"] or not hmac.compare_digest(challenge, entry["challenge"]):
                log("token refused: redirect or verifier")
                return self.json(400, {"error": "invalid_grant"})
            log("token user=%s grant=code" % entry["user"])
            return self.json(200, tokens(entry["user"], entry["nonce"]))
        if grant == "refresh_token":
            with lock:
                user = refresh.pop(form.get("refresh_token", ""), None)
            if user is None:
                log("refresh refused")
                return self.json(400, {"error": "invalid_grant"})
            log("refresh user=%s" % user)
            return self.json(200, tokens(user, ""))
        log("token refused: grant")
        self.json(400, {"error": "unsupported_grant_type"})

    def client_ok(self, form):
        client, secret = form.get("client_id", ""), form.get("client_secret", "")
        basic = self.headers.get("Authorization", "")
        if basic.startswith("Basic "):
            try:
                pair = base64.b64decode(basic[6:]).decode()
                client, secret = (urllib.parse.unquote_plus(p) for p in pair.split(":", 1))
            except Exception:
                return False
        return client == CLIENT_ID and hmac.compare_digest(secret, CLIENT_SECRET)

    def authorize(self, query):
        if query.get("client_id") != CLIENT_ID or query.get("response_type") != "code":
            log("authorize refused: client or response type")
            return self.answer(400, "text/plain", "invalid request")
        if query.get("code_challenge_method") != "S256" or not query.get("code_challenge"):
            log("authorize refused: no PKCE")
            return self.answer(400, "text/plain", "invalid request")
        user = query.get("user")
        if user is None:
            log("sign-in page")
            return self.answer(200, "text/html", "<!doctype html><title>Sign in</title><p>sign-in page</p>")
        if user not in USERS:
            return self.answer(403, "text/plain", "unknown user")
        code = secrets.token_urlsafe(32)
        issued("code", code)
        with lock:
            codes[code] = {"user": user, "redirect": query.get("redirect_uri", ""), "time": time.time(),
                           "challenge": query["code_challenge"], "nonce": query.get("nonce", "")}
        log("signed in user=%s nonce=%s" % (user, "yes" if query.get("nonce") else "no"))
        target = query.get("redirect_uri", "") + "?" + urllib.parse.urlencode(
            {"code": code, "state": query.get("state", "")})
        self.redirect(target)

    def end_session(self, query):
        hint = query.get("id_token_hint", "")
        user = subject(hint) if hint else ""
        with lock:
            for value in [v for v, u in refresh.items() if u == user]:
                del refresh[value]
        log("end-session user=%s hint=%s" % (user or "-", "yes" if hint else "no"))
        if query.get("post_logout_redirect_uri"):
            return self.redirect(query["post_logout_redirect_uri"])
        self.answer(200, "text/plain", "signed out")

    def redirect(self, target):
        self.send_response(302)
        self.send_header("Location", target)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def json(self, status, body):
        self.answer(status, "application/json", json.dumps(body))

    def answer(self, status, kind, text):
        data = text.encode()
        self.send_response(status)
        self.send_header("Content-Type", kind)
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass


http.server.ThreadingHTTPServer(("", int(os.environ.get("PORT", "8080"))), Handler).serve_forever()
