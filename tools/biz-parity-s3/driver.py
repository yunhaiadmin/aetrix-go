#!/usr/bin/env python3
"""S3 对拍 driver：同一用例序列双跑（Python harness / Go biz），
记录 {name, status, body, derived}，compare.py 深比；末尾附终态
DB 快照与假外部服务请求日志段。

用法：driver.py --base http://127.0.0.1:18111 \
  --peer http://127.0.0.1:18112 --db postgresql://.../py \
  --fakedb postgresql://.../py --out result.json
"""
import argparse
import json
import os
import re
import sys
from datetime import datetime

import httpx
import psycopg2

SECRET = os.environ.get("SECRET_KEY", "biz-parity-secret")
JWT_RE = re.compile(r"eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+")
ISO_RE = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?$")

cases = []


def scrub(v, key=None):
    if isinstance(v, str):
        s = JWT_RE.sub("<jwt>", v)
        if ISO_RE.match(s):
            return "<ts>"
        return s
    if isinstance(v, dict):
        return {k: scrub(x, k) for k, x in v.items()}
    if isinstance(v, list):
        return [scrub(x) for x in v]
    return v


def rec(name, status, body, derived=None):
    cases.append({
        "name": name,
        "status": status,
        "body": scrub(body),
        "derived": scrub(derived or {}),
    })
    dbg = os.environ.get("DRIVER_DEBUG_OUT")
    if dbg:
        with open(dbg, "w") as f:
            json.dump({"cases": cases}, f, ensure_ascii=False, default=str)


class Ctx:
    def __init__(self, base, peer, dburl, fakedb):
        self.base = base
        self.http = httpx.Client(base_url=base, timeout=20,
                                 follow_redirects=False)
        self.db = psycopg2.connect(dburl)
        self.db.autocommit = True
        self.fakedb = psycopg2.connect(fakedb)
        self.fakedb.autocommit = True
        self.tokens = {}
        with self.fakedb.cursor() as cur:
            cur.execute("SELECT COALESCE(MAX(id), 0) FROM fake_http_log")
            self.fake_start = cur.fetchone()[0]

    def sql(self, q, args=None):
        with self.db.cursor() as cur:
            cur.execute(q, args)
            if cur.description:
                return cur.fetchall()
        return []

    def req(self, method, path, token=None, **kw):
        h = dict(kw.pop("headers", {}) or {})
        if token:
            h["Authorization"] = "Bearer " + token
        r = self.http.request(method, path, headers=h, **kw)
        try:
            body = r.json()
        except Exception:
            body = r.text
        return r.status_code, body

    def login(self, username, password):
        if username in self.tokens:
            return self.tokens[username]
        st, body = self.req("POST", "/api/user/auth/login",
                            json={"username": username, "password": password})
        assert st == 200, (username, st, body)
        tok = body["access_token"]
        self.tokens[username] = tok
        return tok

    def fake_logs(self, kind=None, since=None):
        q = "SELECT id, kind, method, path, headers, payload FROM fake_http_log WHERE id > %s"
        args = [self.fake_start if since is None else since]
        if kind:
            q += " AND kind = %s"
            args.append(kind)
        q += " ORDER BY id"
        with self.fakedb.cursor() as cur:
            cur.execute(q, args)
            out = []
            for rid, k, m, p, h, pl in cur.fetchall():
                out.append({"kind": k, "method": m, "path": p,
                            "headers": json.loads(h) if h else {},
                            "payload": json.loads(pl) if pl else None})
            return out

    def fake_mark(self):
        with self.fakedb.cursor() as cur:
            cur.execute("SELECT COALESCE(MAX(id), 0) FROM fake_http_log")
            return cur.fetchone()[0]


def jdump(v):
    if isinstance(v, str):
        try:
            return json.loads(v)
        except Exception:
            return v
    return v


def norm_details(v):
    # fill-config 审计 details.keys 的顺序源于 pydantic
    # model_fields_set（集合迭代序，Python 进程级不确定），
    # 归一化排序后再比。
    if isinstance(v, dict) and isinstance(v.get("keys"), list):
        v = dict(v)
        v["keys"] = sorted(v["keys"])
    return v


def rows_as_dicts(cur):
    cols = [d[0] for d in cur.description]
    out = []
    for row in cur.fetchall():
        d = {}
        for c, v in zip(cols, row):
            if isinstance(v, datetime):
                v = v.isoformat()
            d[c] = norm_details(jdump(v)) if c == "details" else (
                jdump(v) if c in ("config", "value") else v)
        out.append(d)
    return out


def snapshot(ctx):
    snap = {}
    with ctx.db.cursor() as cur:
        cur.execute("SELECT id, user_id, movie_name, year, type, tmdb_id,"
                    " season, note, status, admin_note, emby_item_id,"
                    " realm_id, push_target, push_status, push_message,"
                    " vote_count, title_only, request_kind, request_detail,"
                    " poster_url FROM movie_requests ORDER BY id")
        snap["movie_requests"] = rows_as_dicts(cur)
        cur.execute("SELECT id, request_id, user_id, weight_snapshot"
                    " FROM movie_request_votes ORDER BY id")
        snap["movie_request_votes"] = rows_as_dicts(cur)
        cur.execute("SELECT id, request_id, user_id, body"
                    " FROM movie_request_supplements ORDER BY id")
        snap["movie_request_supplements"] = rows_as_dicts(cur)
        cur.execute("SELECT id, from_user_id, to_user_id, title, content,"
                    " message_type, related_id FROM station_messages"
                    " ORDER BY id")
        snap["station_messages"] = rows_as_dicts(cur)
        cur.execute("SELECT id, admin_user_id, action, target_type,"
                    " target_id, details FROM admin_logs ORDER BY id")
        snap["admin_logs"] = rows_as_dicts(cur)
        cur.execute("SELECT id, name, kind, url, config, is_enabled,"
                    " is_active, remark, realm_id, node_key, last_check_ok,"
                    " last_check_message FROM remote_servers ORDER BY id")
        snap["remote_servers"] = rows_as_dicts(cur)
        cur.execute("SELECT key, value FROM system_configs"
                    " WHERE key LIKE 'emby_%' OR key LIKE 'media_seek%'"
                    " OR key LIKE 'mp_%' ORDER BY key")
        snap["system_configs"] = rows_as_dicts(cur)
        cur.execute("SELECT id, series_item_id, tmdb_id, status,"
                    " missing_count FROM emby_missing_episode_records"
                    " ORDER BY id")
        snap["missing_records"] = rows_as_dicts(cur)
    snap["fake_http_log"] = ctx.fake_logs()
    return snap


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True)
    ap.add_argument("--peer", default="")
    ap.add_argument("--db", required=True)
    ap.add_argument("--fakedb", required=True)
    ap.add_argument("--out", required=True)
    args = ap.parse_args()

    ctx = Ctx(args.base, args.peer, args.db, args.fakedb)
    admin = ctx.login("admin1", "admin-pass-1")
    alice = ctx.login("alice", "alice-pass-1")
    bob = ctx.login("bob", "bob-pass-123")
    carol = ctx.login("carol", "carol-pass-1")
    vera = ctx.login("vera", "vera-pass-12")
    lonely = ctx.login("lonely", "lonely-pass1")
    dave = ctx.login("dave", "dave-pass-12")
    parent = ctx.login("parent", "parent-pass1")

    U = "/api/user/media-seek"
    A = "/api/admin/media-seek"
    S = "/api/admin/servers"

    # ---------- 用户端：搜索/季/查库/缺集信息 ----------
    st, b = ctx.req("GET", U + "/search", token=alice, params={"query": "片"})
    rec("search-movie", st, b)
    st, b = ctx.req("GET", U + "/search", token=alice, params={"query": "剧", "type": "series"})
    rec("search-series", st, b)
    st, b = ctx.req("GET", U + "/search", token=alice, params={"query": ""})
    rec("search-empty", st, b)
    st, b = ctx.req("GET", U + "/search", token=alice)
    rec("search-missing-query", st, b)
    st, b = ctx.req("GET", U + "/seasons", token=alice, params={"tmdb_id": "222"})
    rec("seasons-222", st, b)
    st, b = ctx.req("GET", U + "/lookup", token=alice, params={"name": "库内"})
    rec("lookup-name", st, b)
    st, b = ctx.req("GET", U + "/missing", token=admin, params={"tmdb_id": "333"})
    rec("missing-info-333", st, b)
    st, b = ctx.req("GET", U + "/missing", token=admin, params={"tmdb_id": "222"})
    rec("missing-info-222", st, b)

    # ---------- 用户端：创建求片 ----------
    st, b = ctx.req("POST", U, token=alice, json={
        "movie_name": "新片五五五", "tmdb_id": "555", "type": "movie",
        "year": "2025"})
    rec("create-seek-new", st, b)
    new_seek_id = b.get("request_id") if isinstance(b, dict) else None
    st, b = ctx.req("POST", U, token=bob, json={
        "movie_name": "新片五五五", "tmdb_id": "555", "type": "movie"})
    rec("create-seek-dup-vote", st, b, {
        "row": ctx.sql("SELECT status, vote_count FROM movie_requests"
                       " WHERE tmdb_id = '555'")})
    st, b = ctx.req("POST", U, token=alice, json={
        "movie_name": "新片五五五", "tmdb_id": "555", "type": "movie"})
    rec("create-seek-dup-again", st, b)
    st, b = ctx.req("POST", U, token=alice, json={
        "movie_name": "纯片名求片"})
    rec("create-seek-title-only", st, b)
    st, b = ctx.req("POST", U, token=alice, json={"movie_name": "  "})
    rec("create-seek-empty-name", st, b)
    st, b = ctx.req("POST", U, token=alice, json={"movie_name": "长" * 256})
    rec("create-seek-long-name", st, b)
    st, b = ctx.req("POST", U, token=alice, json={
        "movie_name": "备注超长", "note": "x" * 2001})
    rec("create-seek-long-note", st, b)
    st, b = ctx.req("POST", U, token=alice, json={"year": "2020"})
    rec("create-seek-no-name-422", st, b)

    # bob 月限 2：两条成功、第三条月限 429
    st, b = ctx.req("POST", U, token=bob, json={
        "movie_name": "bob片一", "tmdb_id": "1001", "type": "movie"})
    rec("create-bob-1", st, b)
    st, b = ctx.req("POST", U, token=bob, json={
        "movie_name": "bob片二", "tmdb_id": "1002", "type": "movie"})
    rec("create-bob-2", st, b)
    st, b = ctx.req("POST", U, token=bob, json={
        "movie_name": "bob片三", "tmdb_id": "1003", "type": "movie"})
    rec("create-bob-monthly-limit", st, b)

    # dave 无订阅（默认月限 5 / 日限 5）：5 条成功、第 6 条日限 429
    for i in range(5):
        st, b = ctx.req("POST", U, token=dave, json={
            "movie_name": f"dave片{i}", "tmdb_id": str(2000 + i),
            "type": "movie"})
        rec(f"create-dave-{i}", st, b)
    st, b = ctx.req("POST", U, token=dave, json={
        "movie_name": "dave片六", "tmdb_id": "2006", "type": "movie"})
    rec("create-dave-daily-limit", st, b)

    # ---------- 补集 / 追新 ----------
    st, b = ctx.req("POST", U + "/missing-request", token=admin,
                    json={"tmdb_id": "333"})
    rec("missing-req-dup-vote", st, b)
    st, b = ctx.req("POST", U + "/missing-request", token=admin,
                    json={"tmdb_id": "222"})
    rec("missing-req-none-open", st, b)
    st, b = ctx.req("POST", U + "/missing-request", token=admin,
                    json={"tmdb_id": "999999"})
    rec("missing-req-not-in-lib", st, b)
    st, b = ctx.req("POST", U + "/chase", token=alice, json={
        "tmdb_id": "222", "note": "想追第二季"})
    rec("chase-dup-vote", st, b)
    st, b = ctx.req("POST", U + "/chase", token=alice, json={
        "tmdb_id": "111", "note": "电影也要追"})
    rec("chase-new-movie", st, b)
    chase_id = b.get("request_id") if isinstance(b, dict) else None
    st, b = ctx.req("POST", U + "/chase", token=alice, json={
        "tmdb_id": "111", "note": "  "})
    rec("chase-empty-note", st, b)
    st, b = ctx.req("POST", U + "/chase", token=alice, json={
        "tmdb_id": "abc", "note": "x"})
    rec("chase-bad-tmdb", st, b)

    # ---------- 附议切换 ----------
    st, b = ctx.req("POST", U + "/2/vote", token=parent)
    rec("vote-add", st, b)
    st, b = ctx.req("POST", U + "/2/vote", token=parent)
    rec("vote-remove", st, b)
    st, b = ctx.req("POST", U + "/99999/vote", token=alice)
    rec("vote-missing-row", st, b)

    # ---------- 补充说明 / 撤回 ----------
    st, b = ctx.req("POST", U + "/1/supplement", token=alice,
                    json={"body": "补充：要 4K 版"})
    rec("supplement-ok", st, b)
    st, b = ctx.req("POST", U + "/1/supplement", token=bob,
                    json={"body": "别人的"})
    rec("supplement-not-mine", st, b)
    st, b = ctx.req("POST", U + "/3/supplement", token=alice,
                    json={"body": "已完结的"})
    rec("supplement-completed", st, b)
    st, b = ctx.req("POST", U + "/1/supplement", token=alice,
                    json={"body": " "})
    rec("supplement-empty", st, b)
    st, b = ctx.req("POST", U, token=parent, json={
        "movie_name": "待撤回片", "tmdb_id": "3001", "type": "movie"})
    rec("create-for-delete", st, b)
    del_id = b.get("request_id") if isinstance(b, dict) else None
    st, b = ctx.req("DELETE", U + f"/{del_id}", token=parent)
    rec("delete-ok", st, b)
    st, b = ctx.req("DELETE", U + f"/{del_id}", token=parent)
    rec("delete-again", st, b)
    st, b = ctx.req("DELETE", U + "/1", token=bob)
    rec("delete-not-mine", st, b)

    # ---------- 列表面 ----------
    st, b = ctx.req("GET", U + "/hot", token=alice)
    rec("hot", st, b)
    st, b = ctx.req("GET", U + "/plaza", token=alice)
    rec("plaza", st, b)
    st, b = ctx.req("GET", U + "/plaza", token=alice, params={"kind": "chase"})
    rec("plaza-chase", st, b)
    st, b = ctx.req("GET", U + "/plaza", token=alice, params={"q": "已有"})
    rec("plaza-q", st, b)
    st, b = ctx.req("GET", U + "/work", token=alice, params={"tmdb_id": "999"})
    rec("work-by-tmdb", st, b)
    st, b = ctx.req("GET", U + "/work", token=alice,
                    params={"name": "已有求片", "year": "2021", "type": "movie"})
    rec("work-by-title", st, b)
    st, b = ctx.req("GET", U, token=alice)
    rec("my-list", st, b)
    st, b = ctx.req("GET", U, token=alice, params={"status": "pending"})
    rec("my-list-pending", st, b)

    # 配置开关：关求片 → 创建 403 / 广场空（driver 直改本侧库，
    # 两侧同序执行同一 SQL，两边口径一致）
    ctx.sql("INSERT INTO system_configs (key, value, description)"
            " VALUES ('media_seek_enabled', 'false', 't')"
            " ON CONFLICT (key) DO UPDATE SET value = 'false'")
    st, b = ctx.req("POST", U, token=alice, json={
        "movie_name": "关闸片", "tmdb_id": "4001"})
    rec("create-seek-disabled", st, b)
    st, b = ctx.req("GET", U + "/plaza", token=alice)
    rec("plaza-disabled", st, b)
    ctx.sql("UPDATE system_configs SET value = 'true'"
            " WHERE key = 'media_seek_enabled'")
    # 自动批准开 → 新求片直接 approved
    ctx.sql("INSERT INTO system_configs (key, value, description)"
            " VALUES ('media_seek_auto_approve', 'true', 't')"
            " ON CONFLICT (key) DO UPDATE SET value = 'true'")
    st, b = ctx.req("POST", U, token=parent, json={
        "movie_name": "自动批准片", "tmdb_id": "4002", "type": "movie"})
    rec("create-auto-approve", st, b, {
        "row": ctx.sql("SELECT status FROM movie_requests"
                       " WHERE tmdb_id = '4002'")})
    ctx.sql("DELETE FROM system_configs"
            " WHERE key = 'media_seek_auto_approve'")

    # ---------- 管理端求片 ----------
    st, b = ctx.req("GET", A, token=admin)
    rec("admin-list", st, b)
    st, b = ctx.req("GET", A, token=admin, params={"order": "hot", "realm_id": "0"})
    rec("admin-list-hot", st, b)
    st, b = ctx.req("GET", A + "/user-quota/2", token=admin)
    rec("admin-quota-alice", st, b)
    st, b = ctx.req("GET", A + "/user-quota/3", token=admin)
    rec("admin-quota-bob", st, b)
    st, b = ctx.req("GET", A + "/user-quota/99999", token=admin)
    rec("admin-quota-missing", st, b)
    st, b = ctx.req("GET", A, token=alice)
    rec("admin-list-as-user-401", st, b)
    st, b = ctx.req("POST", A + "/1/push", token=admin, json={})
    rec("admin-push-as-viewer", st, b)

    # 审核
    st, b = ctx.req("PUT", A + "/1", token=admin, json={"status": "approved"})
    rec("review-approve", st, b)
    st, b = ctx.req("PUT", A + "/2", token=admin,
                    json={"status": "rejected"})
    rec("review-reject-no-note", st, b)
    st, b = ctx.req("PUT", A + "/2", token=admin,
                    json={"status": "rejected", "admin_note": "已有高清版"})
    rec("review-reject", st, b)
    st, b = ctx.req("PUT", A + "/3", token=admin, json={"status": "approved"})
    rec("review-completed", st, b)
    st, b = ctx.req("PUT", A + "/1", token=admin, json={"status": "completed"})
    rec("review-bad-status", st, b)
    st, b = ctx.req("PUT", A + "/99999", token=admin, json={"status": "approved"})
    rec("review-missing", st, b)

    # 批量批准：含不存在、非法编号、重复
    st, b = ctx.req("POST", U, token=parent, json={
        "movie_name": "批量一", "tmdb_id": "5001", "type": "movie"})
    batch1 = b.get("request_id") if isinstance(b, dict) else None
    st, b = ctx.req("POST", U, token=parent, json={
        "movie_name": "批量二", "tmdb_id": "5002", "type": "movie"})
    batch2 = b.get("request_id") if isinstance(b, dict) else None
    st, b = ctx.req("POST", A + "/batch-approve", token=admin,
                    json={"ids": [batch1, batch2, 99999, "x", batch1]})
    rec("batch-approve", st, b)
    st, b = ctx.req("POST", A + "/approve-all-pending", token=admin,
                    json={"realm_id": 0})
    rec("approve-all", st, b)

    # 标记入库
    st, b = ctx.req("POST", U, token=alice, json={
        "movie_name": "库内电影", "tmdb_id": "111", "type": "movie"})
    rec("create-for-mark", st, b)
    mark_id = b.get("request_id") if isinstance(b, dict) else None
    st, b = ctx.req("POST", A + f"/{mark_id}/mark-in-library",
                    token=admin, json={})
    rec("mark-matched", st, b, {
        "row": ctx.sql("SELECT status, emby_item_id FROM movie_requests"
                       " WHERE id = %s", (mark_id,))})
    st, b = ctx.req("POST", U, token=parent, json={
        "movie_name": "没入库的片", "tmdb_id": "6001", "type": "movie"})
    nomatch_id = b.get("request_id") if isinstance(b, dict) else None
    st, b = ctx.req("POST", A + f"/{nomatch_id}/mark-in-library",
                    token=admin, json={})
    rec("mark-no-match-409", st, b)
    st, b = ctx.req("POST", A + f"/{nomatch_id}/mark-in-library",
                    token=admin, json={"force": True})
    rec("mark-force", st, b)

    # 推送：MP 成功（验 X-API-Key 与载荷）/ qB 成功 / MP 失败回滚
    st, b = ctx.req("POST", U, token=parent, json={
        "movie_name": "推送片", "tmdb_id": "7001", "type": "movie",
        "year": "2022"})
    push_id = b.get("request_id") if isinstance(b, dict) else None
    mark = ctx.fake_mark()
    st, b = ctx.req("POST", A + f"/{push_id}/push", token=admin,
                    json={"target": "moviepilot"})
    rec("push-mp-ok", st, b, {
        "fake": ctx.fake_logs("mp", since=mark),
        "row": ctx.sql("SELECT status, push_target, push_status"
                       " FROM movie_requests WHERE id = %s", (push_id,))})
    st, b = ctx.req("POST", U, token=parent, json={
        "movie_name": "推送QB片", "tmdb_id": "7002", "type": "movie"})
    push_qb_id = b.get("request_id") if isinstance(b, dict) else None
    mark = ctx.fake_mark()
    st, b = ctx.req("POST", A + f"/{push_qb_id}/push", token=admin,
                    json={"target": "qbittorrent",
                          "link": "magnet:?xt=urn:btih:abc123"})
    rec("push-qb-ok", st, b, {
        "fake": ctx.fake_logs("qb", since=mark),
        "row": ctx.sql("SELECT status, push_target, push_status"
                       " FROM movie_requests WHERE id = %s", (push_qb_id,))})
    # MP 订阅失败（片名带 MPFAIL → 假 MP 回 success=false）
    st, b = ctx.req("POST", U, token=parent, json={
        "movie_name": "MPFAIL片", "tmdb_id": "7003", "type": "movie"})
    push_fail_id = b.get("request_id") if isinstance(b, dict) else None
    st, b = ctx.req("POST", A + f"/{push_fail_id}/push", token=admin,
                    json={"target": "moviepilot"})
    rec("push-mp-subscribe-fail", st, b, {
        "row": ctx.sql("SELECT status, push_status, push_message"
                       " FROM movie_requests WHERE id = %s",
                       (push_fail_id,))})
    # MP 密钥坏（把好 MP 打回未体检、坏 MP 置体检通过 → 推送走坏 MP）
    ctx.sql("UPDATE remote_servers SET last_check_ok = false WHERE id = 2")
    ctx.sql("UPDATE remote_servers SET last_check_ok = true WHERE id = 5")
    st, b = ctx.req("POST", U, token=parent, json={
        "movie_name": "推送坏密钥片", "tmdb_id": "7004", "type": "movie"})
    push_bad_id = b.get("request_id") if isinstance(b, dict) else None
    st, b = ctx.req("POST", A + f"/{push_bad_id}/push", token=admin,
                    json={"target": "moviepilot"})
    rec("push-mp-bad-token", st, b, {
        "row": ctx.sql("SELECT status, push_status FROM movie_requests"
                       " WHERE id = %s", (push_bad_id,))})
    ctx.sql("UPDATE remote_servers SET last_check_ok = true WHERE id = 2")
    ctx.sql("UPDATE remote_servers SET last_check_ok = false WHERE id = 5")
    st, b = ctx.req("POST", A + "/3/push", token=admin, json={})
    rec("push-completed-409", st, b)

    # ---------- 外部服务管理 ----------
    st, b = ctx.req("GET", S, token=admin)
    rec("servers-list", st, b)
    st, b = ctx.req("GET", S, token=admin, params={"realm_id": "0"})
    rec("servers-list-all", st, b)
    st, b = ctx.req("GET", S + "/summary", token=admin)
    rec("servers-summary", st, b)
    st, b = ctx.req("GET", S + "/overview", token=admin)
    rec("servers-overview", st, b)
    st, b = ctx.req("GET", S + "/overview", token=admin, params={"live": "true"})
    rec("servers-overview-live", st, b)
    st, b = ctx.req("POST", S + "/test", token=admin, json={
        "kind": "moviepilot", "url": "http://127.0.0.1:18111/fake-mp",
        "config": {"api_token": "good-token"}})
    rec("test-mp-good", st, b)
    st, b = ctx.req("POST", S + "/test", token=admin, json={
        "kind": "moviepilot", "url": "http://127.0.0.1:18111/fake-mp",
        "config": {"api_token": "bad-token"}})
    rec("test-mp-bad", st, b)
    st, b = ctx.req("POST", S + "/test", token=admin, json={
        "kind": "moviepilot", "url": "http://127.0.0.1:18111/fake-mp",
        "config": {}})
    rec("test-mp-missing-token", st, b)
    st, b = ctx.req("POST", S + "/test", token=admin, json={
        "kind": "qbittorrent", "url": "http://127.0.0.1:18111/fake-qb",
        "config": {"username": "qbuser", "password": "qbpass"}})
    rec("test-qb-good", st, b)
    st, b = ctx.req("POST", S + "/test", token=admin, json={
        "kind": "qbittorrent", "url": "http://127.0.0.1:18111/fake-qb",
        "config": {"username": "qbuser", "password": "wrong"}})
    rec("test-qb-bad-pw", st, b)
    st, b = ctx.req("POST", S + "/test", token=admin, json={
        "kind": "emby", "url": "http://127.0.0.1:18111/fake-emby",
        "config": {"api_key": "emby-key"}})
    rec("test-emby", st, b)
    st, b = ctx.req("POST", S + "/test", token=admin, json={
        "kind": "ea", "url": "http://127.0.0.1:18111/fake-ea", "config": {}})
    rec("test-ea", st, b)
    st, b = ctx.req("POST", S + "/test", token=admin, json={
        "kind": "nope", "url": "http://127.0.0.1:18111/fake-ea", "config": {}})
    rec("test-bad-kind", st, b)
    st, b = ctx.req("POST", S + "/test", token=admin, json={
        "kind": "emby", "url": "notaurl", "config": {}})
    rec("test-bad-url", st, b)
    st, b = ctx.req("POST", S + "/2/test", token=admin)
    rec("test-stored-mp", st, b, {
        "row": ctx.sql("SELECT last_check_ok FROM remote_servers"
                       " WHERE id = 2")})
    st, b = ctx.req("POST", S + "/99999/test", token=admin)
    rec("test-stored-missing", st, b)

    st, b = ctx.req("POST", S, token=admin, json={
        "name": "新Emby", "kind": "emby",
        "url": "http://127.0.0.1:18111/fake-emby",
        "config": {"api_key": "emby-key"}, "realm_id": 1})
    rec("server-create-emby", st, b)
    created_server_id = (b.get("server") or {}).get("id") if isinstance(b, dict) else None
    st, b = ctx.req("POST", S, token=admin, json={
        "name": "新Emby", "kind": "emby",
        "url": "http://127.0.0.1:18111/fake-emby", "config": {}})
    rec("server-create-dup-name", st, b)
    st, b = ctx.req("POST", S, token=admin, json={
        "name": "无密钥MP", "kind": "moviepilot",
        "url": "http://127.0.0.1:18111/fake-mp", "config": {}})
    rec("server-create-mp-no-token", st, b)
    st, b = ctx.req("POST", S, token=admin, json={
        "name": "x", "kind": "emby", "url": "short", "config": {}})
    rec("server-create-short-url-422", st, b)
    st, b = ctx.req("PUT", S + f"/{created_server_id}", token=admin, json={
        "name": "新Emby改", "kind": "emby",
        "url": "http://127.0.0.1:18111/fake-emby",
        "config": {"api_key": ""}, "is_enabled": True, "remark": "r",
        "realm_id": 1})
    rec("server-update-rename-secret-keep", st, b, {
        "row": ctx.sql("SELECT config FROM remote_servers WHERE id = %s",
                       (created_server_id,))})
    st, b = ctx.req("POST", S + "/4/activate", token=admin)
    rec("server-activate-emby", st, b, {
        "cfg": ctx.sql("SELECT key, value FROM system_configs"
                       " WHERE key LIKE 'emby_external%' ORDER BY key")})
    st, b = ctx.req("POST", S + "/2/activate", token=admin)
    rec("server-activate-mp-noop", st, b)
    st, b = ctx.req("POST", S + "/5/activate", token=admin)
    rec("server-activate-bad-probe", st, b)
    st, b = ctx.req("POST", S + "/3/toggle", token=admin)
    rec("server-toggle-off", st, b)
    st, b = ctx.req("POST", S + "/3/toggle", token=admin)
    rec("server-toggle-on", st, b)
    st, b = ctx.req("DELETE", S + f"/{created_server_id}", token=admin)
    rec("server-delete", st, b)
    st, b = ctx.req("DELETE", S + "/99999", token=admin)
    rec("server-delete-missing", st, b)

    # rclone.conf（MOUNT_RCLONE_CONF 指向夹具文件，两侧同路径）
    st, b = ctx.req("GET", S + "/1/rclone-conf", token=admin)
    rec("rclone-get", st, b)
    st, b = ctx.req("POST", S + "/1/rclone-conf", token=admin, json={
        "conf": "[gdrive]\ntype = drive\ntoken = x\n\n[paul]\ntype = webdav\n"})
    rec("rclone-save", st, b)
    st, b = ctx.req("GET", S + "/1/rclone-conf", token=admin)
    rec("rclone-get-after", st, b)
    st, b = ctx.req("POST", S + "/1/rclone-conf", token=admin,
                    json={"conf": "没有段的文本"})
    rec("rclone-save-invalid", st, b)
    st, b = ctx.req("GET", S + "/2/rclone-conf", token=admin)
    rec("rclone-not-ea", st, b)

    # 挂载体检 / 运维面
    st, b = ctx.req("POST", S + "/mounts/health", token=admin)
    rec("mounts-health", st, b)
    st, b = ctx.req("GET", S + "/1/ops", token=admin)
    rec("ops-get", st, b)
    st, b = ctx.req("GET", S + "/2/ops", token=admin)
    rec("ops-not-ea", st, b)
    st, b = ctx.req("POST", S + "/1/ops/scan", token=admin,
                    json={"include_unassigned": True})
    rec("ops-scan", st, b)
    # 到货扫尾沉降等待：Python 单体在扫描成功后进程内异步跑
    # sync_arrived_requests（把在库的 chase/普通求片翻 completed）；
    # Go 分工下该扫尾挂在 worker 的 scanqueue 成功点，biz-only
    # harness 观察不到。轮询种子 chase 行（id 6）是否翻转，让两侧
    # 结果确定化，沉降与否记进 ops-scan 的 derived（DV-55）。
    import time as _time
    settled = False
    for _ in range(50):
        with ctx.db.cursor() as cur:
            cur.execute("SELECT status FROM movie_requests WHERE id = 6")
            row = cur.fetchone()
        if row and row[0] == "completed":
            settled = True
            break
        _time.sleep(0.5)
    cases[-1]["derived"] = {"arrival_sweep_settled": settled}

    # ---------- 缺集管理面 ----------
    M = "/api/admin/missing-episodes"
    st, b = ctx.req("GET", M, token=admin)
    rec("missing-list", st, b)
    st, b = ctx.req("GET", M, token=admin, params={"q": "缺集"})
    rec("missing-list-q", st, b)
    st, b = ctx.req("GET", M, token=admin, params={"library_id": "2"})
    rec("missing-list-lib", st, b)
    st, b = ctx.req("GET", M + "/summary", token=admin)
    rec("missing-summary", st, b)
    st, b = ctx.req("GET", M + "/fill-config", token=admin)
    rec("fill-config-get", st, b)
    st, b = ctx.req("PUT", M + "/fill-config", token=admin, json={
        "mp_download_base": "http://127.0.0.1:18111/fake-mp",
        "mp_download_token": "good-token",
        "mp_episode_fill_enabled": True,
        "mp_episode_fill_daily_cap": 20,
        "mp_episode_fill_cooldown_hours": 12})
    rec("fill-config-put", st, b)
    st, b = ctx.req("PUT", M + "/fill-config", token=admin, json={
        "mp_download_token": "", "mp_episode_fill_daily_cap": 999})
    rec("fill-config-put-bad-cap", st, b)
    st, b = ctx.req("PUT", M + "/fill-config", token=admin, json={
        "mp_episode_fill_daily_cap": "abc"})
    rec("fill-config-put-bad-type-422", st, b)
    st, b = ctx.req("GET", M + "/fill-config", token=admin)
    rec("fill-config-get-after", st, b)

    # ---------- 想看商店面（STORE_ENABLED=1） ----------
    ST = "/api/user/store/requests"
    st, b = ctx.req("POST", ST, token=alice, json={"tmdb_id": "555"})
    rec("store-create-member-410", st, b)
    st, b = ctx.req("POST", ST, token=lonely, json={"tmdb_id": "555"})
    rec("store-create-nonmember-403", st, b)
    st, b = ctx.req("POST", ST, token=alice, json={"tmdb_id": "x" * 33})
    rec("store-create-long-tmdb-422", st, b)
    st, b = ctx.req("GET", ST, token=alice)
    rec("store-my-list", st, b)
    st, b = ctx.req("GET", ST, token=lonely)
    rec("store-my-list-nonmember", st, b)
    st, b = ctx.req("GET", ST + "/board", token=alice)
    rec("store-board", st, b)
    st, b = ctx.req("GET", "/api/admin/store/requests", token=admin)
    rec("store-admin-list", st, b)

    # ---------- 终态快照 ----------
    rec("final-snapshot", 200, snapshot(ctx))

    with open(args.out, "w") as f:
        json.dump({"cases": cases}, f, ensure_ascii=False, default=str)
    print(f"driver done: {len(cases)} cases -> {args.out}")


if __name__ == "__main__":
    main()
