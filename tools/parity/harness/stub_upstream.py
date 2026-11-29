#!/usr/bin/env python3
"""对拍用桩上游：确定性字节文件 + Range/错误/重定向端点。

与 Go 侧 tools/parity 的对拍约定：内容按偏移可复算（两侧打同一个桩，
字节天然一致）；ETag/Last-Modified 固定，保证两腿写穿登记的校验器一致。

用法：python3 stub_upstream.py [port]   # 默认 19090
"""
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

TOTAL = 3670016  # 3 个整段 + 524288 尾段


def byte_at(i: int) -> int:
    return (i * 31 + (i >> 8) * 7 + 13) % 256


DATA = bytes(byte_at(i) for i in range(TOTAL))


def parse_range(header, total):
    """与 relay_hot_cache.parse_range 同口径的单段解析（桩只需这点）。"""
    if not header:
        return None
    spec = header.strip()
    if not spec.lower().startswith("bytes="):
        return False
    spec = spec[len("bytes="):].strip()
    if "," in spec or spec.count("-") != 1:
        return False
    a, b = (p.strip() for p in spec.split("-"))
    try:
        if not a and not b:
            return False
        if not a:
            n = int(b)
            if n <= 0:
                return False
            return (max(0, total - n), total - 1)
        start = int(a)
        end = int(b) if b else total - 1
    except ValueError:
        return False
    if start < 0 or start >= total:
        return False
    end = min(end, total - 1)
    if end < start:
        return False
    return (start, end)


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):  # 静默
        pass

    def _send(self, status, body=b"", headers=None):
        self.send_response(status)
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if body:
            self.wfile.write(body)

    def do_GET(self):
        path = self.path.split("?")[0]
        if path == "/file":
            return self._file()
        if path == "/missing":
            return self._send(404, b"nope", {"Content-Type": "text/plain"})
        if path == "/boom":
            return self._send(500, b"boom", {"Content-Type": "text/plain"})
        if path == "/redirect":
            return self._send(302, b"", {"Location": "/file"})
        if path == "/redirect-loop":
            return self._send(302, b"", {"Location": "/redirect-loop"})
        if path == "/redirect-private":
            return self._send(302, b"", {"Location": "http://127.0.0.1:9/x"})
        if path == "/quota":
            return self._send(200, b"<html>downloadquotaexceeded</html>",
                              {"Content-Type": "text/html; charset=utf-8"})
        return self._send(404, b"unknown", {"Content-Type": "text/plain"})

    def _file(self):
        headers = {
            "ETag": '"stub-v1"',
            "Last-Modified": "Wed, 01 Jan 2025 00:00:00 GMT",
            "Content-Type": "video/mp4",
            "Accept-Ranges": "bytes",
        }
        rng = self.headers.get("Range")
        if not rng:
            return self._send(200, DATA, headers)
        parsed = parse_range(rng, TOTAL)
        if not parsed:
            headers["Content-Range"] = f"bytes */{TOTAL}"
            return self._send(416, b"", headers)
        start, end = parsed
        headers["Content-Range"] = f"bytes {start}-{end}/{TOTAL}"
        return self._send(206, DATA[start:end + 1], headers)


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 19090
    ThreadingHTTPServer(("127.0.0.1", port), Handler).serve_forever()
