"""Fake TMDB for the refreshperson parity fixture (port 18723 by default).

Routes (query params other than the ones named are ignored):
  GET /person/{id}?language=en-US&api_key=..
      -> {"id": n, "profile_path": "/x.jpg"} for mapped ids,
         {"id": n} (no profile) for 5008, 404 otherwise.
  GET /search/person?query=..&api_key=..
      -> {"results": [...]} for mapped queries, {"results": []} otherwise.

Bench rules: /person/{7000..7099} -> profile /b{id}.jpg;
  /search/person?query=BenchPerson{i} -> one exact hit with /bp{i}.jpg.
"""
import json
import re
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

PERSON = {
    "5007": {"id": 5007, "profile_path": "/tom.jpg"},
    "5008": {"id": 5008},
    "5010": {"id": 5010, "profile_path": "/zhang.jpg"},
}

SEARCH = {
    "Unique Name": [
        {"id": 6001, "name": "Unique Name", "profile_path": "/uniq.jpg",
         "popularity": 10.0}],
    "Twin Star": [
        {"id": 6002, "name": "Twin Star", "popularity": 9.0},
        {"id": 6003, "name": "Twin Star", "profile_path": "/twin.jpg",
         "popularity": 8.0}],
    "NoPhoto Star": [
        {"id": 6005, "name": "NoPhoto Star", "popularity": 7.0}],
    "Near Miss": [
        {"id": 6004, "name": "Near Miss 2", "profile_path": "/near.jpg",
         "popularity": 7.0}],
}


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _send(self, code, payload):
        body = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        u = urlparse(self.path)
        q = parse_qs(u.query)
        m = re.fullmatch(r"/person/(\d+)", u.path)
        if m:
            pid = m.group(1)
            if pid in PERSON:
                self._send(200, PERSON[pid])
                return
            n = int(pid)
            if 7000 <= n < 7100:
                self._send(200, {"id": n, "profile_path": "/b%d.jpg" % n})
                return
            self._send(404, {"status_code": 34, "status_message": "not found"})
            return
        if u.path == "/search/person":
            name = (q.get("query") or [""])[0]
            if name in SEARCH:
                self._send(200, {"results": SEARCH[name]})
                return
            bm = re.fullmatch(r"BenchPerson(\d+)", name)
            if bm:
                i = int(bm.group(1))
                self._send(200, {"results": [
                    {"id": 8000 + i, "name": name,
                     "profile_path": "/bp%d.jpg" % i, "popularity": 5.0}]})
                return
            self._send(200, {"results": []})
            return
        self._send(404, {"status_code": 34, "status_message": "not found"})


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 18723
    srv = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    print("fake tmdb listening on %d" % port, flush=True)
    srv.serve_forever()
