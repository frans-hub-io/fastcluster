"""Webhook receiver as docs/console.md describes it. Usage: hooks.py PORT CERT KEY SECRET_FILE LOG

Each genuine message becomes one line of JSON in LOG, once."""

import hashlib
import hmac
import http.server
import json
import ssl
import sys

PORT, CERT, KEY, SECRET, LOG = int(sys.argv[1]), *sys.argv[2:6]
seen = set()


class Receiver(http.server.BaseHTTPRequestHandler):
    timeout = 10

    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        with open(SECRET, "rb") as f:
            want = "sha256=" + hmac.new(f.read().strip(), body, hashlib.sha256).hexdigest()
        if not hmac.compare_digest(want.encode(), self.headers.get("X-FastCluster-Signature", "").encode()):
            self.send_error(403)
            return
        message = json.loads(body)
        if message["id"] not in seen:
            seen.add(message["id"])
            with open(LOG, "a") as f:
                f.write(json.dumps(message) + "\n")
        self.send_response(204)
        self.end_headers()


class Server(http.server.ThreadingHTTPServer):
    def finish_request(self, request, address):
        request.settimeout(10)
        with context.wrap_socket(request, server_side=True) as connection:
            super().finish_request(connection, address)


context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain(CERT, KEY)
Server(("0.0.0.0", PORT), Receiver).serve_forever()
