"""Fake TMDB for the enrich parity fixture (port 18741 by default).

Data-driven by title/id; both the Python worker (TMDB_API_BASE env) and
the Go worker (TMDB_API_BASE config) point here, so both sides consume
byte-identical upstream data. Image routes serve a tiny valid JPEG.

Routes:
  GET /search/tv|movie?query=..   -> SEARCH_TV / SEARCH_MOVIE by title
  GET /tv/{id} /movie/{id}        -> DETAILS (incl. credits)
  GET /tv/{id}/season/{n}         -> SEASONS (episode list)
  GET /tv/{id}/season/{n}/images  -> SEASON_IMAGES
  GET /tv|movie/{id}/images       -> IMAGES (poster list)
  GET /tv/{id}/aggregate_credits  -> AGGREGATE
  GET /t/p/{size}/{file}          -> tiny JPEG
Title "瞬态失败剧" search -> HTTP 500 (transient path).
"""
import base64
import json
import re
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

JPEG = base64.b64decode(
    "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAMCAgMCAgMDAwMEAwMEBQgFBQQEBQoHBwYIDAoMDAsKCwsNDhIQDQ4RDgsLEBYQERMUFRUVDA8XGBYUGBIUFRT/2wBDAQMEBAUEBQkFBQkUDQsNFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBT/wAARCAAQABADASIAAhEBAxEB/8QAHwAAAQUBAQEBAQEAAAAAAAAAAAECAwQFBgcICQoL/8QAtRAAAgEDAwIEAwUFBAQAAAF9AQIDAAQRBRIhMUEGE1FhByJxFDKBkaEII0KxwRVS0fAkM2JyggkKFhcYGRolJicoKSo0NTY3ODk6Q0RFRkdISUpTVFVWV1hZWmNkZWZnaGlqc3R1dnd4eXqDhIWGh4iJipKTlJWWl5iZmqKjpKWmp6ipqrKztLW2t7i5usLDxMXGx8jJytLT1NXW19jZ2uHi4+Tl5ufo6erx8vP09fb3+Pn6/8QAHwEAAwEBAQEBAQEBAQAAAAAAAAECAwQFBgcICQoL/8QAtREAAgECBAQDBAcFBAQAAQJ3AAECAxEEBSExBhJBUQdhcRMiMoEIFEKRobHBCSMzUvAVYnLRChYkNOEl8RcYGRomJygpKjU2Nzg5OkNERUZHSElKU1RVVldYWVpjZGVmZ2hpanN0dXZ3eHl6goOEhYaHiImKkpOUlZaXmJmaoqOkpaanqKmqsrO0tba3uLm6wsPExcbHyMnK0tPU1dbX2Nna4uPk5ebn6Onq8vP09fb3+Pn6/9oADAMBAAIRAxEAPwD5V8KfCn7n7n9K9m8J/Cn7n7n9K9i8J/Cn7n7n9K9m8KfCn7n7n9K6854w394nw249+D3+x//Z")

CAST_CANG = [
    {"id": 3101, "name": "虞书欣", "character": "小兰花",
     "profile_path": "/yu.jpg", "order": 0},
    {"id": 3102, "name": "王鹤棣", "character": "东方青苍",
     "profile_path": "/wang.jpg", "order": 1},
]

DETAILS = {
    ("tv", "900001"): {
        "id": 900001, "name": "苍兰诀", "original_name": "苍兰诀",
        "first_air_date": "2022-08-07", "overview": "苍兰诀详情简介",
        "vote_average": 8.1, "poster_path": "/cang.jpg",
        "backdrop_path": "/cangbg.jpg", "original_language": "zh",
        "genres": [{"id": 18, "name": "剧情"}],
        "credits": {"cast": CAST_CANG},
        "external_ids": {"imdb_id": "tt21024999"},
    },
    ("movie", "900002"): {
        "id": 900002, "title": "流浪地球", "original_title": "流浪地球",
        "release_date": "2019-02-05", "overview": "流浪地球详情简介",
        "vote_average": 6.0, "poster_path": "/liu.jpg",
        "backdrop_path": "/liubg.jpg", "original_language": "zh",
        "imdb_id": "tt7607478", "runtime": 125,
        "genres": [{"id": 878, "name": "科幻"}],
        "credits": {"cast": [
            {"id": 3201, "name": "吴京", "character": "刘培强",
             "profile_path": "/wujing.jpg", "order": 0}]},
    },
    ("tv", "900003"): {
        "id": 900003, "name": "继承父剧", "original_name": "继承父剧",
        "first_air_date": "2021-01-01", "overview": "父剧简介",
        "vote_average": 7.0, "poster_path": "/parent.jpg",
        "backdrop_path": "", "original_language": "zh",
        "genres": [{"id": 18, "name": "剧情"}],
        "credits": {"cast": []},
        "external_ids": {},
    },
    ("movie", "900009"): {
        "id": 900009, "title": "NFO Detail Title",
        "original_title": "NFO Detail Title",
        "release_date": "2020-06-01", "overview": "详情简介应被NFO覆盖",
        "vote_average": 7.0, "poster_path": "/nfo.jpg",
        "backdrop_path": "", "original_language": "zh",
        "imdb_id": "tt9000099", "runtime": 100,
        "genres": [{"id": 18, "name": "剧情"}],
        "credits": {"cast": [
            {"id": 3901, "name": "甲", "character": "主角",
             "profile_path": "/jia.jpg", "order": 0}]},
    },
    ("tv", "900004"): {
        "id": 900004, "name": "季海报剧", "original_name": "季海报剧",
        "first_air_date": "2021-03-01", "overview": "季海报剧简介",
        "vote_average": 7.5, "poster_path": "/season.jpg",
        "backdrop_path": "", "original_language": "zh",
        "genres": [{"id": 18, "name": "剧情"}],
        "credits": {"cast": [
            {"id": 3401, "name": "季演员", "character": "主角",
             "profile_path": "/ji.jpg", "order": 0}]},
        "external_ids": {},
    },
    ("movie", "900005"): {
        "id": 900005, "title": "补资料电影", "original_title": "补资料电影",
        "release_date": "2018-05-01", "overview": "补资料简介",
        "vote_average": 7.7, "poster_path": "/bu.jpg",
        "backdrop_path": "", "original_language": "zh",
        "imdb_id": "tt9000055", "runtime": 110,
        "genres": [{"id": 28, "name": "动作"}],
        "credits": {"cast": [
            {"id": 3501, "name": "补资料演员", "character": "主角",
             "profile_path": "/buactor.jpg", "order": 0}]},
    },
    ("tv", "900006"): {
        "id": 900006, "name": "回填剧", "original_name": "回填剧",
        "first_air_date": "2020-09-09", "overview": "回填简介",
        "vote_average": 8.8, "poster_path": "/hui.jpg",
        "backdrop_path": "", "original_language": "zh",
        "genres": [{"id": 9648, "name": "悬疑"}],
        "credits": {"cast": [
            {"id": 3601, "name": "回填演员", "character": "侦探",
             "profile_path": "/huiactor.jpg", "order": 0}]},
        "external_ids": {},
    },
    ("movie", "900007"): {
        "id": 900007, "title": "崩溃恢复电影", "original_title": "崩溃恢复电影",
        "release_date": "2017-07-07", "overview": "恢复简介",
        "vote_average": 6.6, "poster_path": "/crash.jpg",
        "backdrop_path": "", "original_language": "zh",
        "imdb_id": "tt9000077", "runtime": 95,
        "genres": [{"id": 35, "name": "喜剧"}],
        "credits": {"cast": [
            {"id": 3701, "name": "恢复演员", "character": "主角",
             "profile_path": "/crashactor.jpg", "order": 0}]},
    },
    ("movie", "900008"): {
        "id": 900008, "title": "解绑电影", "original_title": "解绑电影",
        "release_date": "2016-06-06", "overview": "解绑简介",
        "vote_average": 6.1, "poster_path": "/jie.jpg",
        "backdrop_path": "", "original_language": "zh",
        "imdb_id": "tt9000088", "runtime": 90,
        "genres": [{"id": 18, "name": "剧情"}],
        "credits": {"cast": [
            {"id": 3801, "name": "解绑演员", "character": "主角",
             "profile_path": "/jieactor.jpg", "order": 0}]},
    },
}

SEARCH_TV = {
    "苍兰诀": [dict(DETAILS[("tv", "900001")], credits=None)],
    "季海报剧": [dict(DETAILS[("tv", "900004")], credits=None)],
}
SEARCH_MOVIE = {
    "流浪地球": [dict(DETAILS[("movie", "900002")], credits=None)],
}
for _d in (SEARCH_TV, SEARCH_MOVIE):
    for _k in _d:
        _d[_k] = [{k: v for k, v in hit.items() if k != "credits"}
                  for hit in _d[_k]]

SEASONS = {
    ("900003", "1"): {"episodes": [
        {"episode_number": 1, "name": "第1集 启程", "overview": "父剧第一集简介",
         "still_path": "", "runtime": 45, "air_date": "2021-01-01"},
        {"episode_number": 2, "name": "第2集 转折", "overview": "父剧第二集简介",
         "still_path": "/ep2.jpg", "runtime": 45, "air_date": "2021-01-08"},
    ]},
    ("900001", "1"): {"episodes": [
        {"episode_number": 1, "name": "第1集", "overview": "苍兰诀第一集",
         "still_path": "/cangep1.jpg", "runtime": 45, "air_date": "2022-08-07"},
    ]},
}

SEASON_IMAGES = {
    ("900004", "1"): {"posters": [
        {"file_path": "/s1poster.jpg", "iso_639_1": "zh", "vote_average": 5.0}]},
}

AGGREGATE = {
    "900001": {"cast": [
        {"name": "虞书欣", "profile_path": "/yu.jpg", "id": 3101, "order": 0,
         "roles": [{"character": "小兰花"}]},
        {"name": "王鹤棣", "profile_path": "/wang.jpg", "id": 3102, "order": 1,
         "roles": [{"character": "东方青苍"}]}]},
    "900006": {"cast": [
        {"name": "回填演员", "profile_path": "/huiactor.jpg", "id": 3601,
         "order": 0, "roles": [{"character": "侦探"}]}]},
}


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def _send(self, code, payload, ctype="application/json"):
        body = payload if isinstance(payload, bytes) else json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        u = urlparse(self.path)
        q = parse_qs(u.query)
        path = u.path
        if path.startswith("/t/p/"):
            self._send(200, JPEG, "image/jpeg")
            return
        if path in ("/search/tv", "/search/movie"):
            name = (q.get("query") or [""])[0]
            if name == "瞬态失败剧":
                self._send(500, {"status_message": "boom"})
                return
            table = SEARCH_TV if path.endswith("/tv") else SEARCH_MOVIE
            self._send(200, {"results": table.get(name, [])})
            return
        m = re.fullmatch(r"/(tv|movie)/(\d+)", path)
        if m:
            key = (m.group(1), m.group(2))
            if key in DETAILS:
                self._send(200, DETAILS[key])
                return
            self._send(404, {"status_code": 34, "status_message": "not found"})
            return
        m = re.fullmatch(r"/tv/(\d+)/season/(\d+)", path)
        if m:
            key = (m.group(1), m.group(2))
            if key in SEASONS:
                self._send(200, SEASONS[key])
                return
            self._send(404, {"status_code": 34, "status_message": "not found"})
            return
        m = re.fullmatch(r"/tv/(\d+)/season/(\d+)/images", path)
        if m:
            key = (m.group(1), m.group(2))
            self._send(200, SEASON_IMAGES.get(key, {"posters": []}))
            return
        m = re.fullmatch(r"/(tv|movie)/(\d+)/images", path)
        if m:
            key = (m.group(1), m.group(2))
            poster = ""
            if key in DETAILS:
                poster = DETAILS[key].get("poster_path") or ""
            posters = ([{"file_path": poster, "iso_639_1": "zh",
                         "vote_average": 5.0}] if poster else [])
            self._send(200, {"posters": posters, "backdrops": []})
            return
        m = re.fullmatch(r"/tv/(\d+)/aggregate_credits", path)
        if m:
            self._send(200, AGGREGATE.get(m.group(1), {"cast": []}))
            return
        self._send(404, {"status_code": 34, "status_message": "not found"})


if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 18741
    srv = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    print("fake tmdb listening on %d" % port, flush=True)
    srv.serve_forever()
