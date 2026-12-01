"""TG API 桩：记录全部请求并按脚本应答。

应答规则（按 chat_id）：
- 4004（carol）→ 403 {"ok": false, "description": "Forbidden: bot was blocked by the user"}（永久失败）
- 其余 → 200 {"ok": true, "result": {"message_id": 1}}

端点：
- POST /bot<token>/<method>   TG API 形态
- GET  /__log                 已记录请求 [{method, payload}]
- POST /__reset               清空记录

环境：PORT（默认 18093）。
"""
import json
import os
from http.server import BaseHTTPRequestHandler, HTTPServer

LOG = []


class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _send(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/__log":
            self._send(200, LOG)
        else:
            self._send(404, {"ok": False})

    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(n) if n else b""
        if self.path == "/__reset":
            LOG.clear()
            self._send(200, {"ok": True})
            return
        # /bot<token>/<method>
        parts = self.path.strip("/").split("/")
        method = parts[-1] if parts else ""
        try:
            payload = json.loads(raw or b"{}")
        except Exception:
            payload = {}
        LOG.append({"method": method, "payload": payload})
        if str(payload.get("chat_id")) == "4004":
            self._send(403, {"ok": False, "error_code": 403,
                             "description": "Forbidden: bot was blocked by the user"})
            return
        self._send(200, {"ok": True, "result": {"message_id": 1}})


if __name__ == "__main__":
    port = int(os.environ.get("PORT", "18093"))
    HTTPServer(("127.0.0.1", port), H).serve_forever()
