"""假 rclone RC 服务（changewatcher 对拍用）。

用法：fake_rc.py <port> <tree.json>
tree.json 形态：{"dirs": {"<remote>": [item...]}}，remote 为不带
首尾斜杠的路径（根为 ""）；item = {name, dir, size, modtime, id}。
每次请求现读文件——驱动在两轮之间改写 tree 即可变出新文件。
端点：POST /operations/list、POST /config/listremotes。
"""
import json
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer

PORT = int(sys.argv[1])
TREE = sys.argv[2]


class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def do_POST(self):
        n = int(self.headers.get("Content-Length") or 0)
        body = json.loads(self.rfile.read(n) or b"{}")
        with open(TREE) as f:
            tree = json.load(f)
        if self.path == "/config/listremotes":
            out = {"remotes": ["gdrive"]}
        elif self.path == "/operations/list":
            remote = (body.get("remote") or "").strip("/")
            items = []
            for it in tree["dirs"].get(remote, []):
                path = (remote + "/" + it["name"]) if remote else it["name"]
                items.append({
                    "Path": path, "Name": it["name"],
                    "Size": -1 if it["dir"] else it["size"],
                    "IsDir": it["dir"], "ModTime": it["modtime"],
                    "ID": it.get("id", ""),
                })
            out = {"list": items}
        else:
            self.send_response(404)
            self.end_headers()
            return
        data = json.dumps(out).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)


HTTPServer(("127.0.0.1", PORT), H).serve_forever()
