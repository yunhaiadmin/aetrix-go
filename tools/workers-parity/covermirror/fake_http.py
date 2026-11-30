"""Fake image origin for covermirror parity. Serves only fixture paths.
Usage: fake_http.py <shared_dir> <port>
Routes: /ok.jpg (small JPEG), /big (9MB, over the 8MB cap),
/unknown (text/plain, no image magic), anything else -> 404.
Binds 127.0.0.1 only; only used while rerun.sh runs.
"""
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

SHARED = sys.argv[1]
PORT = int(sys.argv[2])


class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_GET(self):
        if self.path == "/ok.jpg":
            with open(os.path.join(SHARED, "http", "ok.jpg"), "rb") as fh:
                data = fh.read()
            self._send(200, "image/jpeg", data)
        elif self.path == "/big":
            with open(os.path.join(SHARED, "http", "big.bin"), "rb") as fh:
                data = fh.read()
            self._send(200, "image/jpeg", data)
        elif self.path == "/unknown":
            self._send(200, "text/plain",
                       b"this is plain text with no image magic bytes at all, just words")
        else:
            self._send(404, "text/plain", b"not found")

    def _send(self, code, ctype, data):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


if __name__ == "__main__":
    ThreadingHTTPServer(("127.0.0.1", PORT), H).serve_forever()
