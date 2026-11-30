"""Fake TMDB server for the missingepisodes parity fixture.

Usage: fake_tmdb.py <port>
Routes (query params ignored; both clients send language/api_key):
  GET /tv/{id}             -> details {"id", "seasons": [{"season_number": n}], "credits": {"cast": []}}
  GET /tv/{id}/season/{n}  -> {"id", "episodes": [{"episode_number", "air_date"}]}
  unknown id / other path  -> 404 {"status_code": 34, ...}
Parity ids 1001-1009 (1004/1005/1007 intentionally unmapped -> 404);
bench rule: 2000 <= id < 2100 -> 2 seasons x 2 aired episodes.
"""
import json
import re
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse

PARITY = {
    1001: {  # A: S0 (ignored: specials off), S1 eps 1-3 aired, S2 ep1 aired, ep2 unaired
        "seasons": [0, 1, 2],
        "episodes": {
            0: [(1, "2026-01-03")],
            1: [(1, "2026-01-05"), (2, "2026-01-12"), (3, "2026-01-19")],
            2: [(1, "2026-02-02"), (2, "2027-06-01")],
        },
    },
    1002: {  # B: S1 eps 1-2 aired
        "seasons": [1],
        "episodes": {1: [(1, "2026-01-05"), (2, "2026-01-12")]},
    },
    1003: {  # C: S1 eps 1-3 aired
        "seasons": [1],
        "episodes": {1: [(1, "2026-01-05"), (2, "2026-01-12"), (3, "2026-01-19")]},
    },
    1006: {  # F: S1 ep1 aired
        "seasons": [1],
        "episodes": {1: [(1, "2026-01-05")]},
    },
    1008: {  # H: S1 ep1 aired
        "seasons": [1],
        "episodes": {1: [(1, "2026-01-05")]},
    },
    1009: {  # I: S1 eps 1-2 aired
        "seasons": [1],
        "episodes": {1: [(1, "2026-01-05"), (2, "2026-01-12")]},
    },
}


def data_for(tid):
    if tid in PARITY:
        return PARITY[tid]
    if 2000 <= tid < 2100:
        return {
            "seasons": [1, 2],
            "episodes": {
                1: [(1, "2026-01-05"), (2, "2026-01-12")],
                2: [(1, "2026-01-05"), (2, "2026-01-12")],
            },
        }
    return None


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def _send(self, code, obj):
        body = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path = urlparse(self.path).path
        m = re.fullmatch(r"/tv/(\d+)", path)
        if m:
            data = data_for(int(m.group(1)))
            if data is None:
                self._send(404, {"status_code": 34,
                                 "status_message": "The resource you requested could not be found."})
                return
            self._send(200, {
                "id": int(m.group(1)),
                "seasons": [{"season_number": sn} for sn in data["seasons"]],
                "credits": {"cast": []},
            })
            return
        m = re.fullmatch(r"/tv/(\d+)/season/(\d+)", path)
        if m:
            data = data_for(int(m.group(1)))
            sn = int(m.group(2))
            if data is None or sn not in data["episodes"]:
                self._send(404, {"status_code": 34,
                                 "status_message": "The resource you requested could not be found."})
                return
            self._send(200, {
                "id": int(m.group(1)),
                "episodes": [{"episode_number": en, "air_date": ad}
                             for en, ad in data["episodes"][sn]],
            })
            return
        self._send(404, {"status_code": 34,
                         "status_message": "The resource you requested could not be found."})


if __name__ == "__main__":
    port = int(sys.argv[1])
    ThreadingHTTPServer.allow_reuse_address = True
    srv = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    print("fake tmdb listening on %d" % port, flush=True)
    srv.serve_forever()
