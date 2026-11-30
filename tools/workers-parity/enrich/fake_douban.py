"""Fake Douban for the enrich parity fixture (port 18742 by default).

Both sides parse the same pages: suggest JSON, subject page JSON-LD
(details), celebrities HTML. Title "被封禁的剧" suggest -> HTTP 403
(ban circuit path on both clients).
"""
import base64
import json
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

JPEG = base64.b64decode(
    "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAMCAgMCAgMDAwMEAwMEBQgFBQQEBQoHBwYIDAoMDAsKCwsNDhIQDQ4RDgsLEBYQERMUFRUVDA8XGBYUGBIUFRT/2wBDAQMEBAUEBQkFBQkUDQsNFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBT/wAARCAAQABADASIAAhEBAxEB/8QAHwAAAQUBAQEBAQEAAAAAAAAAAAECAwQFBgcICQoL/8QAtRAAAgEDAwIEAwUFBAQAAAF9AQIDAAQRBRIhMUEGE1FhByJxFDKBkaEII0KxwRVS0fAkM2JyggkKFhcYGRolJicoKSo0NTY3ODk6Q0RFRkdISUpTVFVWV1hZWmNkZWZnaGlqc3R1dnd4eXqDhIWGh4iJipKTlJWWl5iZmqKjpKWmp6ipqrKztLW2t7i5usLDxMXGx8jJytLT1NXW19jZ2uHi4+Tl5ufo6erx8vP09fb3+Pn6/8QAHwEAAwEBAQEBAQEBAQAAAAAAAAECAwQFBgcICQoL/8QAtREAAgECBAQDBAcFBAQAAQJ3AAECAxEEBSExBhJBUQdhcRMiMoEIFEKRobHBCSMzUvAVYnLRChYkNOEl8RcYGRomJygpKjU2Nzg5OkNERUZHSElKU1RVVldYWVpjZGVmZ2hpanN0dXZ3eHl6goOEhYaHiImKkpOUlZaXmJmaoqOkpaanqKmqsrO0tba3uLm6wsPExcbHyMnK0tPU1dbX2Nna4uPk5ebn6Onq8vP09fb3+Pn6/9oADAMBAAIRAxEAPwD5V8KfCn7n7n9K9m8J/Cn7n7n9K9i8J/Cn7n7n9K9m8KfCn7n7n9K6854w394nw249+D3+x//Z")

SUGGEST = {
    "无 TMDB 的国产剧": [{"id": "3700001", "title": "无 TMDB 的国产剧",
                          "year": "2023", "type": "tv",
                          "img": "http://127.0.0.1:18742/img/guochan.jpg"}],
}

SUBJECT = {
    "3700001": {
        "@context": "http://schema.org", "@type": "TVSeries",
        "name": "无 TMDB 的国产剧", "description": "国产剧简介",
        "image": "http://127.0.0.1:18742/img/guochan.jpg",
        "datePublished": "2023-05-01", "genre": ["剧情"],
        "duration": "PT45M",
        "aggregateRating": {"@type": "AggregateRating",
                            "ratingValue": "8.4", "ratingCount": "100"},
    },
}

CELEB_HTML = {
    "3700001": [
        ("国产演员甲", "http://127.0.0.1:18742/img/guochan-a.jpg",
         "演员 Actor (饰 主角)"),
        ("国产演员乙", "", "演员 Actress (饰 配角)"),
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


def subject_page(data):
    return ('<html><head><script type="application/ld+json">%s</script>'
            '</head><body></body></html>' % json.dumps(data, ensure_ascii=False))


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
            if title == "被封禁的剧":
                # 延迟回 403：封禁是全局态，若先于「无 TMDB 的国产剧」
                # 的豆瓣流程落地，两侧都会把后者降级成封禁补刮——那是
                # 调度竞态不是行为差异。延迟后两侧顺序确定：国产剧
                # 先走完豆瓣 rich，封禁随后激活、只影响本条。
                time.sleep(2)
                self._send(403, "Forbidden", "text/plain")
                return
            self._send(200, json.dumps(SUGGEST.get(title, []), ensure_ascii=False))
            return
        if u.path.startswith("/img/"):
            self._send(200, JPEG, "image/jpeg")
            return
        if u.path.startswith("/subject/") and u.path.endswith("/celebrities"):
            did = u.path.split("/")[2]
            if did in CELEB_HTML:
                self._send(200, celeb_page(CELEB_HTML[did]), "text/html")
                return
        if u.path.startswith("/subject/"):
            did = u.path.split("/")[2]
            if did in SUBJECT:
                self._send(200, subject_page(SUBJECT[did]), "text/html")
                return
        self.send_response(404)
        self.send_header("Content-Length", "0")
        self.end_headers()


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 18742
    srv = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    print("fake douban listening on %d" % port, flush=True)
    srv.serve_forever()
