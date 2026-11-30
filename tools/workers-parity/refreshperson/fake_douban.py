"""Fake Douban for the refreshperson parity fixture (port 18724 by default).

Routes:
  GET /j/subject_suggest?q=.. -> [{"id", "title", "year", "type", "img"}]
  GET /subject/{id}/celebrities -> HTML with li.celebrity blocks
      (.name, background-image avatar, span.role "演员 Actor (饰 X)").

Only the two parity titles resolve; anything else returns [] / 404.
"""
import json
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

SUGGEST = {
    "红星照耀中国": [{"id": "3001", "title": "红星照耀中国", "year": 2020,
                      "type": "tv", "img": ""}],
    "山河故人": [{"id": "3002", "title": "山河故人", "year": 2019,
                  "type": "movie", "img": ""}],
}

CELEB_HTML = {
    "3001": [
        ("王五", "http://127.0.0.1:18724/img/wangwu.jpg",
         "演员 Actor (饰 大队长)"),
        ("李雷", "http://127.0.0.1:18724/img/lilei.jpg",
         "演员 Actor (饰 班长)"),
    ],
    "3002": [
        ("赵涛", "http://127.0.0.1:18724/img/zhaotao.jpg",
         "演员 Actress (饰 沈涛)"),
        # 非演员行：两边解析器都要跳过（role 不是 演员/Actor/Actress 开头）
        ("贾樟柯", "", "导演 Director"),
        ("已有角色", "http://127.0.0.1:18724/img/yiyou.jpg",
         "演员 Actor (饰 其他角色)"),
    ],
}


def celeb_page(rows):
    items = []
    for name, img, role in rows:
        avatar = ('<div class="avatar" style="background-image: '
                  'url(%s)"></div>' % img) if img else ""
        items.append(
            '<li class="celebrity">'
            '<span class="name"><a href="/celebrity/x/">%s</a></span>'
            '<span class="role">%s</span>%s</li>' % (name, role, avatar))
    return "<html><body><ul>%s</ul></body></html>" % "".join(items)


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _send(self, code, payload, ctype="application/json"):
        body = payload if isinstance(payload, bytes) else payload.encode()
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        u = urlparse(self.path)
        q = parse_qs(u.query)
        if u.path == "/j/subject_suggest":
            title = (q.get("q") or [""])[0]
            self._send(200, json.dumps(SUGGEST.get(title, [])))
            return
        if u.path.startswith("/subject/") and u.path.endswith("/celebrities"):
            did = u.path.split("/")[2]
            if did in CELEB_HTML:
                self._send(200, celeb_page(CELEB_HTML[did]), "text/html")
                return
            self.send_response(404)
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        self.send_response(404)
        self.send_header("Content-Length", "0")
        self.end_headers()


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 18724
    srv = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    print("fake douban listening on %d" % port, flush=True)
    srv.serve_forever()
