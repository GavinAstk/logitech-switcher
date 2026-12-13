#!/usr/bin/env python3
# Serves out/ for Windows downloads AND accepts POST /upload reports from
# win-diag.ps1 — diagnostics land in /tmp/mxkeysd-reports/ instead of being
# copy-pasted across machines. Replaces bare `python3 -m http.server 8090`.
import os
import time
from http.server import SimpleHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "out")
PORT = int(os.environ.get("MXKEYSD_HTTP_PORT", "43537"))
REPORTS = os.environ.get("MXKEYSD_REPORTS", "/tmp/mxkeysd-reports")


class Handler(SimpleHTTPRequestHandler):
    def __init__(self, *a, **kw):
        super().__init__(*a, directory=os.path.abspath(ROOT), **kw)

    def do_POST(self):
        try:
            n = int(self.headers.get("Content-Length", 0))
        except ValueError:
            n = 0
        body = self.rfile.read(n)
        q = parse_qs(urlparse(self.path).query)
        name = (q.get("name") or ["report"])[0]
        name = "".join(c for c in name if c.isalnum() or c in "-._.") or "report"
        os.makedirs(REPORTS, exist_ok=True)
        path = os.path.join(REPORTS, f"{name}-{time.strftime('%Y%m%d-%H%M%S')}.log")
        with open(path, "wb") as f:
            f.write(body)
        print(f"saved {path} ({len(body)} bytes)", flush=True)
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"ok\n")


if __name__ == "__main__":
    print(f"serving {os.path.abspath(ROOT)} + POST /upload -> {REPORTS} on :{PORT}", flush=True)
    ThreadingHTTPServer(("0.0.0.0", PORT), Handler).serve_forever()
