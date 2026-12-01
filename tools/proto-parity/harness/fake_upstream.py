"""S7 夹具假上游：模拟 rcd（rclone serve http 形态）字节源。

- /media/<name>：确定性字节（s7_media），单 Range 语义对齐 rcd：
  全量 200 / 区间 206 / 越界 416（Content-Range: bytes */size）；
  名字含 -<N> 时总长取 N（如 m-3000000.mkv），缺省 1500000。
- /status/<code>：以该状态码回小文本体。
- /redir/<n>：302 相对跳转链，终点 /media/m1.mkv。
- /redir-abs：302 跳绝对 loopback 地址（中继重定向校验应拒）。
- /redir-ext：302 跳 http://127.0.0.1:18099 之外的假外址
  （同样 loopback IP 但换端口 18098，无服务 → 连接失败形态）。

仅标准库；ThreadingHTTPServer。端口取 argv[1]，缺省 18099。
"""
import re
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

sys.path.insert(0, ".")
from s7_media import media_bytes  # noqa: E402

DEFAULT_SIZE = 1500000
LAST_MODIFIED = "Wed, 01 Jan 2025 00:00:00 GMT"
RANGE_RE = re.compile(r"bytes=(\d*)-(\d*)")


def media_size(name: str) -> int:
    m = re.search(r"-(\d{4,})", name)
    return int(m.group(1)) if m else DEFAULT_SIZE


def media_content_type(name: str) -> str:
    if name.endswith(".mkv"):
        return "video/x-matroska"
    if name.endswith(".mp4"):
        return "video/mp4"
    return "application/octet-stream"


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):  # 静默
        pass

    def _send(self, status, body=b"", headers=None, content_type=None):
        self.send_response(status)
        if content_type:
            self.send_header("Content-Type", content_type)
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def _media(self, name):
        size = media_size(name)
        etag = f'"s7etag-{size}"'
        base_headers = {
            "Accept-Ranges": "bytes",
            "ETag": etag,
            "Last-Modified": LAST_MODIFIED,
        }
        ct = media_content_type(name)
        rng = self.headers.get("Range")
        if rng:
            m = RANGE_RE.fullmatch(rng.strip())
            if m:
                first, last = m.group(1), m.group(2)
                if first == "" and last == "":
                    pass  # 当无 Range 处理
                else:
                    if first == "":
                        n = int(last)
                        if n <= 0:
                            return self._send(416, b"", {
                                "Content-Range": f"bytes */{size}"})
                        start, end = max(0, size - n), size - 1
                    else:
                        start = int(first)
                        end = int(last) if last else size - 1
                        end = min(end, size - 1)
                    if start >= size or start > end:
                        return self._send(416, b"", {
                            "Content-Range": f"bytes */{size}"})
                    body = media_bytes(start, end + 1)
                    headers = dict(base_headers)
                    headers["Content-Range"] = f"bytes {start}-{end}/{size}"
                    return self._send(206, body, headers, ct)
        body = media_bytes(0, size)
        return self._send(200, body, base_headers, ct)

    def do_GET(self):
        self._route()

    def do_HEAD(self):
        self._route()

    def _route(self):
        path = self.path.split("?", 1)[0]
        if path.endswith(".strm"):
            return self._send(
                200, b"http://127.0.0.1:18099/media/m1.mkv\n",
                {}, "text/plain; charset=utf-8")
        if path.endswith(".mkv") or path.endswith(".mp4"):
            return self._media(path.rsplit("/", 1)[-1])
        if path.startswith("/media/"):
            return self._media(path.rsplit("/", 1)[-1])
        if path.startswith("/status/"):
            code = int(path.rsplit("/", 1)[-1])
            return self._send(code, f"upstream status {code}".encode(),
                              {}, "text/plain; charset=utf-8")
        if path.startswith("/redir/"):
            n = int(path.rsplit("/", 1)[-1])
            loc = "/media/m1.mkv" if n <= 1 else f"/redir/{n - 1}"
            return self._send(302, b"", {"Location": loc})
        if path == "/redir-abs":
            return self._send(302, b"", {
                "Location": "http://127.0.0.1:18099/media/m1.mkv"})
        if path == "/redir-ext":
            return self._send(302, b"", {
                "Location": "http://127.0.0.1:18098/media/m1.mkv"})
        return self._send(404, b"nope", {}, "text/plain; charset=utf-8")


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 18099
    ThreadingHTTPServer(("127.0.0.1", port), Handler).serve_forever()
