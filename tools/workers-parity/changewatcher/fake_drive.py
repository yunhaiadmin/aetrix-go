"""假 Google Drive API（changewatcher 对拍用）。

用法：fake_drive.py <port> <tree.json>
tree.json 形态：{"files": [{id, name, parent, mime, size, modified}]}
（size 为字符串，与 Drive API 一致）。每次请求现读文件。
端点：POST /token（SA 换 token）、GET /drive/v3/files（按
q 里 '<parent>' in parents 列举，无分页）。
"""
import json
import re
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import urlparse, parse_qs

PORT = int(sys.argv[1])
TREE = sys.argv[2]
FOLDER = "application/vnd.google-apps.folder"


class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _json(self, obj, code=200):
        data = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        if self.path == "/token":
            self._json({"access_token": "fake-token-1",
                        "expires_in": 3600, "token_type": "Bearer"})
        else:
            self._json({"error": "not found"}, 404)

    def do_GET(self):
        u = urlparse(self.path)
        if u.path != "/drive/v3/files":
            self._json({"error": "not found"}, 404)
            return
        q = parse_qs(u.query).get("q", [""])[0]
        m = re.search(r"'([^']+)' in parents", q)
        parent = m.group(1) if m else ""
        with open(TREE) as f:
            tree = json.load(f)
        files = []
        for it in tree["files"]:
            if it["parent"] != parent:
                continue
            entry = {"id": it["id"], "name": it["name"],
                     "mimeType": it["mime"], "trashed": False}
            if it["mime"] != FOLDER:
                entry["size"] = it["size"]
                entry["modifiedTime"] = it["modified"]
            files.append(entry)
        self._json({"files": files})


HTTPServer(("127.0.0.1", PORT), H).serve_forever()
