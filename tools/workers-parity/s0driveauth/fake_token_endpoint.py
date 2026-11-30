#!/usr/bin/env python3
"""假 OAuth token 端点：解 JWT 的 iss、逐次铸币计数（追加写日志文件），
返回 {"access_token": "tok-<seq>-<iss>", "expires_in": 3600}。

用法: fake_token_endpoint.py <port> <mint-log-path>
两侧驱动共用同一个端点进程；铸币增量以日志行数计。
"""
import base64
import json
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs

LOG_PATH = sys.argv[2]
_lock = threading.Lock()
_seq = [0]


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):  # 静默
        pass

    def do_POST(self):
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length).decode("utf-8", "ignore")
        form = parse_qs(body)
        assertion = (form.get("assertion") or [""])[0]
        iss = ""
        try:
            payload = assertion.split(".")[1]
            payload += "=" * (-len(payload) % 4)
            iss = json.loads(base64.urlsafe_b64decode(payload)).get("iss", "")
        except Exception:
            pass
        with _lock:
            _seq[0] += 1
            seq = _seq[0]
            with open(LOG_PATH, "a", encoding="utf-8") as f:
                f.write(iss + "\n")
        data = json.dumps({
            "access_token": f"tok-{seq}-{iss}",
            "expires_in": 3600,
            "token_type": "Bearer",
        }).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


if __name__ == "__main__":
    ThreadingHTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
