"""probe 对拍用的 HTTP 夹具端点（带 Range 支持）。

用法：http_fixture.py <media_dir> <port>
路由：
- /ok            正常返回 multi.mkv（支持 Range）
- /login         200 + text/html（登录页）
- /e403 /e404 /e429 /e500   对应状态码
- /[fx]/<name>   rclone rc 形态：剥掉 [fx] 前缀后按 media 文件名返回
其它路径 404。只读 HEAD/GET 的状态行与 Content-Type 也可用于变体探活。
"""
import os
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

MEDIA = sys.argv[1]
ERRORS = {"/e403": 403, "/e404": 404, "/e429": 429, "/e500": 500}


class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _send_file(self, path):
        try:
            size = os.path.getsize(path)
        except OSError:
            self.send_response(404)
            self.end_headers()
            return
        rng = self.headers.get("Range")
        start, end = 0, size - 1
        status = 200
        if rng and rng.startswith("bytes="):
            try:
                lo, _, hi = rng[6:].partition("-")
                start = int(lo) if lo else 0
                end = int(hi) if hi else size - 1
                end = min(end, size - 1)
                status = 206
            except ValueError:
                pass
        length = max(0, end - start + 1)
        self.send_response(status)
        self.send_header("Content-Type", "video/x-matroska")
        self.send_header("Content-Length", str(length))
        if status == 206:
            self.send_header("Content-Range", f"bytes {start}-{end}/{size}")
        self.send_header("Accept-Ranges", "bytes")
        self.end_headers()
        if self.command == "GET" and length > 0:
            with open(path, "rb") as f:
                f.seek(start)
                self.wfile.write(f.read(length))

    def _handle(self):
        p = self.path.split("?")[0]
        if p in ERRORS:
            self.send_response(ERRORS[p])
            self.send_header("Content-Type", "text/plain")
            self.end_headers()
            return
        if p == "/login":
            body = b"<html><head><title>Sign in</title></head><body>login</body></html>"
            self.send_response(200)
            self.send_header("Content-Type", "text/html; charset=utf-8")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            if self.command == "GET":
                self.wfile.write(body)
            return
        if p == "/ok":
            self._send_file(os.path.join(MEDIA, "multi.mkv"))
            return
        if p.startswith("/["):
            # rclone rc 形态 /[<fs>]/<name>（fs 可能带冒号）
            rest = p.split("]/", 1)[1] if "]/" in p else ""
            self._send_file(os.path.join(MEDIA, os.path.basename(rest)))
            return
        self.send_response(404)
        self.end_headers()

    do_GET = _handle
    do_HEAD = _handle


if __name__ == "__main__":
    port = int(sys.argv[2])
    ThreadingHTTPServer(("127.0.0.1", port), H).serve_forever()
