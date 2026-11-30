"""假 Drive API + 假 OAuth token 端点（对拍专用）。

用法：fake_drive.py <port> <scenario.json> <requests.jsonl>

scenario.json 结构（由 seed.py 生成）：
  start: {"<driveId>": resp, "pers": resp}
  list:  {"<driveId>|<pageToken>": resp, "pers|<pageToken>": resp}
  files: {"<fileId>": resp}
resp = {"status": 200, "body": {...}}（status 缺省 200）。
POST /token 恒回合成 access_token（计数递增）。
所有请求逐行记入 requests.jsonl 便于排障。
"""
import json
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

PORT = int(sys.argv[1])
with open(sys.argv[2]) as f:
    SCENARIO = json.load(f)
LOG_PATH = sys.argv[3]
_counter = [0]


def log_req(rec):
    with open(LOG_PATH, "a") as f:
        f.write(json.dumps(rec, ensure_ascii=False) + "\n")


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):  # 静音默认日志
        pass

    def _send(self, status, body):
        raw = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def _resp(self, spec, default_status=404):
        if spec is None:
            self._send(default_status, {"error": {"code": default_status,
                                                   "message": "not in scenario"}})
            return
        self._send(spec.get("status", 200), spec.get("body", {}))

    def do_POST(self):
        u = urlparse(self.path)
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length).decode() if length else ""
        log_req({"method": "POST", "path": u.path, "body": body[:200]})
        if u.path == "/token":
            _counter[0] += 1
            self._send(200, {"access_token": "tok-%d" % _counter[0],
                             "expires_in": 3600, "token_type": "Bearer"})
            return
        self._send(404, {"error": {"message": "unknown path"}})

    def do_GET(self):
        u = urlparse(self.path)
        params = {k: v[0] for k, v in parse_qs(u.query).items()}
        log_req({"method": "GET", "path": u.path, "params": params})
        if u.path == "/drive/v3/changes/startPageToken":
            key = params.get("driveId") or "pers"
            self._resp(SCENARIO.get("start", {}).get(key))
            return
        if u.path == "/drive/v3/changes":
            drive = params.get("driveId") or "pers"
            key = "%s|%s" % (drive, params.get("pageToken", ""))
            self._resp(SCENARIO.get("list", {}).get(key))
            return
        if u.path.startswith("/drive/v3/files/"):
            file_id = u.path[len("/drive/v3/files/"):]
            self._resp(SCENARIO.get("files", {}).get(file_id))
            return
        self._send(404, {"error": {"message": "unknown path"}})


if __name__ == "__main__":
    ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
