# A fake embedding model for the e2e tests. It answers POST /v1/embeddings with one vector for
# each input text: the count of words, the count of characters and 1. The usage has 1 input token
# for each word and no output token. It reads no key and calls no real model.
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_GET(self):
        self.send_json({"status": "ok"})

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
        if self.path != "/v1/embeddings":
            self.send_json({"error": {"message": "not found"}}, 404)
            return
        texts = body.get("input")
        texts = [texts] if isinstance(texts, str) else texts
        if not isinstance(texts, list) or not texts or not all(isinstance(t, str) for t in texts):
            self.send_json({"error": {"message": "the input is not a text or a list of texts"}}, 400)
            return
        tokens = sum(len(t.split()) for t in texts)
        self.send_json({
            "object": "list", "model": body.get("model", "fake"),
            "data": [{"object": "embedding", "index": i, "embedding": [float(len(t.split())), float(len(t)), 1.0]}
                     for i, t in enumerate(texts)],
            "usage": {"prompt_tokens": tokens, "total_tokens": tokens},
        })

    def send_json(self, obj, code=200):
        b = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(b)))
        self.end_headers()
        self.wfile.write(b)


ThreadingHTTPServer(("", 8080), Handler).serve_forever()
