"""A fake receiver of sink-http events, for full-loop.sh.

Usage: python3 -I fakesink.py PORT SECRET-FILE LOG

It takes POST requests on 127.0.0.1:PORT. For each one it checks the
header X-Pullgate-Signature-256 (HMAC-SHA256 of the body with the secret)
and the content type, and writes one line to LOG: "ok TYPE ID" or
"bad WHY". It answers 202 for a good event and 401 for a bad one.
"""

import hashlib
import hmac
import json
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer

port, secret_file, log = int(sys.argv[1]), sys.argv[2], sys.argv[3]
with open(secret_file, "rb") as f:
    secret = f.read().rstrip(b"\n")


def note(line):
    with open(log, "a", encoding="utf-8") as f:
        f.write(line + "\n")


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        want = "sha256=" + hmac.new(secret, body, hashlib.sha256).hexdigest()
        got = self.headers.get("X-Pullgate-Signature-256", "")
        ctype = self.headers.get("Content-Type", "")
        if not hmac.compare_digest(want, got):
            note("bad signature")
            self.send_response(401)
        elif not ctype.startswith("application/cloudevents+json"):
            note("bad content type " + ctype)
            self.send_response(415)
        else:
            ev = json.loads(body)
            note("ok %s %s %s" % (ev["type"], ev["id"], ev["data"].get("outcome", "")))
            self.send_response(202)
        self.end_headers()

    def log_message(self, *args):
        pass


HTTPServer(("127.0.0.1", port), Handler).serve_forever()
