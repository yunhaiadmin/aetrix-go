"""S5a 对拍 driver：同一用例序列双跑 py harness（18111）与
Go cmd/biz（18112），每例收集 {status, body, derived}。
阶段开跑前刷新动态夹具（DB 心跳配置 + Redis 种子键），保证
两侧在各自阶段内读到同形的新鲜状态。

用法：driver.py --base http://127.0.0.1:18111 \
  --db postgresql://.../biz_parity5_py --out result.json
"""
import argparse
import json
import socket
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone

import psycopg2
import psycopg2.extras

FAKE_HOST = "127.0.0.1"
REDIS_PORT = 6399


# ---------- 极简 RESP 客户端（种子用） ----------

class Resp:
    def __init__(self):
        self.sock = socket.create_connection((FAKE_HOST, REDIS_PORT), timeout=5)
        self.buf = b""

    def _line(self):
        while b"\r\n" not in self.buf:
            chunk = self.sock.recv(65536)
            if not chunk:
                raise ConnectionError("redis closed")
            self.buf += chunk
        line, self.buf = self.buf.split(b"\r\n", 1)
        return line

    def _read(self, n):
        while len(self.buf) < n + 2:
            chunk = self.sock.recv(65536)
            if not chunk:
                raise ConnectionError("redis closed")
            self.buf += chunk
        data, self.buf = self.buf[:n], self.buf[n + 2:]
        return data

    def _reply(self):
        line = self._line()
        t, rest = line[:1], line[1:]
        if t == b"+":
            return rest.decode()
        if t == b":":
            return int(rest)
        if t == b"$":
            n = int(rest)
            return None if n < 0 else self._read(n).decode()
        if t == b"*":
            return [self._reply() for _ in range(int(rest))]
        raise ValueError(line)

    def cmd(self, *args):
        out = f"*{len(args)}\r\n".encode()
        for a in args:
            b = str(a).encode()
            out += b"$" + str(len(b)).encode() + b"\r\n" + b + b"\r\n"
        self.sock.sendall(out)
        return self._reply()


class Side:
    def __init__(self, base, db_url):
        self.base = base
        self.db = psycopg2.connect(db_url)
        self.db.autocommit = True
        self.cases = []
        self.tokens = {}

    def q(self, sql, args=()):
        cur = self.db.cursor(cursor_factory=psycopg2.extras.RealDictCursor)
        cur.execute(sql, args)
        if cur.description is None:
            cur.close()
            return []
        rows = [dict(r) for r in cur.fetchall()]
        cur.close()
        return rows

    def req(self, method, path, token=None, body=None, raw_headers=None):
        data = None
        headers = {}
        if body is not None:
            data = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        if token:
            headers["Authorization"] = "Bearer " + token
        if raw_headers:
            headers.update(raw_headers)
        req = urllib.request.Request(self.base + path, data=data,
                                     headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=60) as resp:
                raw = resp.read().decode()
                try:
                    return resp.status, json.loads(raw)
                except ValueError:
                    return resp.status, {"__raw__": raw[:200]}
        except urllib.error.HTTPError as e:
            raw = e.read().decode()
            try:
                return e.code, json.loads(raw)
            except ValueError:
                return e.code, {"__raw__": raw[:200]}

    def case(self, name, method, path, token=None, body=None, derived=None, pick=None):
        st, resp = self.req(method, path, token=token, body=body)
        if pick is not None and isinstance(resp, dict):
            resp = {k: resp.get(k) for k in pick}
        self.cases.append({"name": name, "status": st, "body": resp,
                           "derived": derived})
        return st, resp

    def login(self, username, password):
        st, body = self.req("POST", "/api/user/auth/login",
                            body={"username": username, "password": password})
        assert st == 200, (username, st, body)
        self.tokens[username] = body["access_token"]
        return body["access_token"]


def phase_init(side):
    """刷新动态夹具：心跳配置 + 库 3 置 running + Redis 种子键。"""
    now = time.time()
    now_iso = datetime.now(timezone.utc).isoformat()
    hb = json.dumps({"last_poll_at": now_iso, "changes": 3, "libraries": 2,
                     "errors": 0, "run_status": "ok"})
    side.q("UPDATE system_configs SET value=%s WHERE key='drive_changes_heartbeat'",
           (hb,))
    side.q("UPDATE emby_libraries SET scan_status='running', "
           "scan_started_at=now() - interval '5 minutes' WHERE id=3")
    r = Resp()
    for key in ("aetrix:scan:queue", "aetrix:scan:dedup",
                "aetrix:playback_risk:counters", "aetrix:probe:status",
                "aetrix:enrich:stage_stats", "aetrix:worker:heartbeat",
                "aetrix:missing_episodes:status"):
        r.cmd("DEL", key)
    r.cmd("HSET", "aetrix:playback_risk:counters",
          "redirect_302", "7", "exists_cache_hit", "10",
          "exists_cache_miss", "2", "exists_404", "1", "exists_503", "0",
          "drive_403", "0", "drive_429", "0", "_started_at", str(int(now - 3600)))
    r.cmd("SET", "rb:aetrix:probe:status", json.dumps(
        {"running": True, "rate_per_min": 12.5, "in_flight": 1, "breakers": {}}))
    r.cmd("SET", "aetrix:enrich:stage_stats", json.dumps(
        {"ts": now, "throughput": {"done_per_min": 6.0, "retry_per_min": 0.0,
                                   "failed_per_min": 0.0, "done_total": 10,
                                   "retry_total": 0, "failed_total": 0,
                                   "last_done_at": now_iso}}))
    r.cmd("SET", "aetrix:worker:heartbeat", json.dumps({"updated_at": now}))
    r.cmd("SET", "rb:aetrix:missing_episodes:status", json.dumps(
        {"enabled": True, "last_round": {
            "checked": 3, "opened": 1, "kept_open": 2, "resolved": 1,
            "skipped_no_tmdb": 0, "tmdb_calls": 4, "tmdb_skipped": 0,
            "reason": "", "finished_at": "2026-01-05T05:00:00"}}))
    # 注：不种 Redis 扫描队列——Python 的 /scan-queue 快照与
    # tasks 排队数是进程内口径（队列恒空），Go 读共享 Redis；
    # 队列里有货时两边口径必然不同（拓扑差，spec §17 登记）。
    # 保持队列为空，两边在「无待扫任务」状态下全等。


def snapshot(side):
    tables = {
        "admin_logs": "SELECT admin_user_id, action, target_type, target_id, details, ip_address FROM admin_logs ORDER BY id",
        # items_dedup_version_lib_* 是 Python 进程内扫描线程的
        # 运行时副作用（Go 侧在 worker 执行时才落），不入快照
        "system_configs": "SELECT key, value FROM system_configs WHERE key <> 'drive_changes_heartbeat' AND key NOT LIKE 'items_dedup_version_lib_%' ORDER BY key",
        "emby_items_core": "SELECT id, tmdb_id, enrich_status, metadata_source, metadata_locked, manual_unbound, poster_path, primary_image_url FROM emby_items ORDER BY id",
        # scan_status 不入快照：它是扫描执行面的运行时状态
        # （py 进程内线程跑完会改，go 在 worker 执行时才改）
        "emby_libraries_core": "SELECT id, cover_path, cover_template, cover_title, cover_source FROM emby_libraries ORDER BY id",
        "emby_media_segments": "SELECT id, item_id, segment_type, source, start_ticks, end_ticks FROM emby_media_segments ORDER BY id",
        "emby_search_term_stats": "SELECT term_key, count FROM emby_search_term_stats ORDER BY id",
        "emby_search_term_overrides": "SELECT term_key, mode, pin_order FROM emby_search_term_overrides ORDER BY id",
        "emby_transfer_jobs": "SELECT id, item_id, status, trigger FROM emby_transfer_jobs ORDER BY id",
        "emby_transfer_variants": "SELECT id, item_id, status FROM emby_transfer_variants ORDER BY id",
        "emby_item_artwork_overrides": "SELECT id, item_id, kind, image_url FROM emby_item_artwork_overrides ORDER BY id",
        "emby_cover_mirrors": "SELECT source_hash, status, attempts FROM emby_cover_mirrors ORDER BY source_hash",
        "emby_identify_review_tasks": "SELECT id, status, resolved_tmdb_id FROM emby_identify_review_tasks ORDER BY id",
        "emby_visibility_tasks": "SELECT id, status FROM emby_visibility_tasks ORDER BY id",
        "emby_visibility_events": "SELECT task_id, item_id, event_type FROM emby_visibility_events ORDER BY id",
        "emby_item_visibility_decisions": "SELECT task_id, item_id, surface, visible, rule_key FROM emby_item_visibility_decisions ORDER BY id",
        "emby_library_scan_presets": "SELECT library_id, preset, extensions, path_filters FROM emby_library_scan_presets ORDER BY library_id",
        "source_path_policies": "SELECT id, mount_id, path_prefix FROM source_path_policies ORDER BY id",
        "role_templates": "SELECT id, name FROM role_templates ORDER BY id",
    }
    out = {}
    for name, sql in tables.items():
        try:
            out[name] = side.q(sql)
        except Exception as e:  # 表不存在等：记录错误形态供比对
            side.db.rollback()
            out[name] = {"error": str(e)[:120]}
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True)
    ap.add_argument("--db", required=True)
    ap.add_argument("--out", required=True)
    args = ap.parse_args()
    side = Side(args.base, args.db)
    phase_init(side)
    run_cases(side)
    side.cases.append({"name": "zz_snapshot", "status": 200, "body": {},
                       "derived": snapshot(side)})
    with open(args.out, "w", encoding="utf-8") as fh:
        json.dump({"cases": side.cases}, fh, ensure_ascii=False, default=str)
    print(f"driver done: {len(side.cases)} cases -> {args.out}")


def run_cases(s):
    admin = s.login("admin1", "admin-pass-1")
    staff = s.login("staff2", "staff-pass-1")
    viewer = s.login("viewer1", "viewer-pass-1")
    user = s.login("user1", "user-pass-1")
    A = "/api/admin"

    # ---- 鉴权门 ----
    s.case("auth_no_token", "GET", A + "/dashboard/overview")
    s.case("auth_user_forbidden", "GET", A + "/dashboard/overview", token=user)
    s.case("auth_viewer_write", "PUT", A + "/emby/libraries/order",
           token=viewer, body={"library_ids": [1]})

    # ---- F1 仪表盘 / panel / 库列表 ----
    s.case("dashboard_default", "GET", A + "/dashboard/overview", token=admin)
    s.case("dashboard_days7", "GET", A + "/dashboard/overview?days=7", token=admin)
    s.case("dashboard_days_bad", "GET", A + "/dashboard/overview?days=abc", token=admin)
    s.case("panel_server_user", "GET", "/api/panel/server", token=user)
    s.case("panel_server_admin", "GET", "/api/panel/server", token=admin)
    s.case("libraries_list", "GET", A + "/emby/libraries", token=staff)
    s.case("libraries_list_all", "GET", A + "/emby/libraries?realm_id=0", token=staff)
    s.case("services_status", "GET", A + "/services/status", token=admin)
    s.case("library_order_get", "GET", A + "/emby/libraries/order", token=staff)
    s.case("library_order_put", "PUT", A + "/emby/libraries/order",
           token=staff, body={"orders": [{"library_id": 2, "sort_order": 1}, {"library_id": 1, "sort_order": 2}]})
    s.case("library_order_put_unknown", "PUT", A + "/emby/libraries/order",
           token=staff, body={"orders": [{"library_id": 777, "sort_order": 1}]})

    # ---- F5 tasks 非 overview 面 ----
    s.case("tasks_overview", "GET", A + "/tasks/overview", token=admin)
    s.case("transfer_jobs_list", "GET", A + "/tasks/transfer-jobs", token=admin)
    s.case("transfer_job_cancel_pending", "POST",
           A + "/tasks/transfer-jobs/1/cancel", token=admin, body={})
    s.case("transfer_job_cancel_running", "POST",
           A + "/tasks/transfer-jobs/2/cancel", token=admin, body={})
    s.case("transfer_job_cancel_missing", "POST",
           A + "/tasks/transfer-jobs/999/cancel", token=admin, body={})
    s.case("decision_rounds", "GET", A + "/tasks/transfer-decision-rounds", token=admin)
    s.case("drive_error_summary", "GET", A + "/tasks/drive-error-summary?days=7", token=admin)

    # ---- F4 片段 ----
    s.case("segments_list", "GET", A + "/media-segments/items/101/segments", token=staff)
    s.case("segments_create", "POST", A + "/media-segments/items/201/segments",
           token=staff, body={"segment_type": "credits", "start_ticks": 100,
                              "end_ticks": 200})
    s.case("segments_delete_auto", "DELETE", A + "/media-segments/segments/2",
           token=staff)
    s.case("segments_delete_manual", "DELETE", A + "/media-segments/segments/1",
           token=staff)
    s.case("segments_suppress", "POST", A + "/media-segments/segments/3/suppress",
           token=staff, body={"is_suppressed": True})

    # ---- F6 播放器黑名单 ----
    s.case("blacklist_get_default", "GET", A + "/player-blacklist/config", token=admin)
    s.case("blacklist_put", "PUT", A + "/player-blacklist/config", token=admin,
           body={"rules": [{"label": "坏播放器", "match": ["badplayer"],
                            "exclude": []}]})
    s.case("blacklist_get_after", "GET", A + "/player-blacklist/config", token=admin)

    # ---- F4 字幕 ----
    s.case("subtitles_list", "GET", A + "/subtitles/items", token=admin)
    s.case("subtitles_with", "GET",
           A + "/subtitles/items?subtitle_filter=with", token=admin)
    s.case("subtitles_without", "GET",
           A + "/subtitles/items?subtitle_filter=without", token=admin)
    s.case("subtitles_bad_filter", "GET",
           A + "/subtitles/items?subtitle_filter=bad&limit=xx", token=admin)
    s.case("subtitles_detail", "GET", A + "/subtitles/items/101", token=admin)

    # ---- F6 一起看管理 ----
    s.case("wt_rooms", "GET", A + "/watch-together/rooms", token=admin)
    s.case("wt_close_missing", "POST", A + "/watch-together/rooms/XXXX/close",
           token=admin, body={})

    # ---- F6 播放治理 ----
    s.case("playback_lines", "GET", A + "/playback/lines", token=admin)
    s.case("playback_risk", "GET", A + "/playback/risk", token=admin)
    s.case("playback_policy_get", "GET", A + "/playback/policy", token=admin)
    s.case("playback_policy_put", "PUT", A + "/playback/policy", token=admin,
           body={"policy": {"unknown_key": "1"}})
    s.case("stream_path_import", "POST", A + "/playback/stream-path-policies/import",
           token=admin, body={})
    s.case("stream_path_seed", "POST", A + "/playback/stream-path-policies/seed-templates",
           token=admin, body={})
    s.case("transfer_variants_list", "GET", A + "/playback/transfer-variants", token=admin)
    s.case("transfer_jobs_playback", "GET", A + "/playback/transfer-variants/jobs", token=admin)
    s.case("transfer_create_nodrive", "POST", A + "/playback/transfer-variants/102/transfer",
           token=admin, body={})
    s.case("transfer_create_ready", "POST", A + "/playback/transfer-variants/101/transfer",
           token=admin, body={})
    s.case("transfer_create_ok", "POST", A + "/playback/transfer-variants/103/transfer",
           token=admin, body={})
    s.case("transfer_create_throttled", "POST", A + "/playback/transfer-variants/103/transfer",
           token=admin, body={})
    s.case("transfer_unbind", "POST", A + "/playback/transfer-variants/101/unbind",
           token=admin, body={})
    s.case("transfer_unbind_again", "POST", A + "/playback/transfer-variants/101/unbind",
           token=admin, body={})
    s.case("direct_issue_logs", "GET", A + "/playback/direct-issue-logs", token=admin)
    s.case("probe4k_results", "GET", A + "/probe-4k/results", token=admin)
    s.case("probe4k_detail", "GET", A + "/probe-4k/results/1", token=admin)

    # ---- 热搜管理 ----
    s.case("search_ranking", "GET", A + "/search/ranking", token=admin)
    s.case("search_terms", "GET", A + "/search/terms", token=admin)
    s.case("search_overrides", "GET", A + "/search/overrides", token=admin)
    s.case("search_set_pin", "POST", A + "/search/overrides", token=admin,
           body={"term": "测试剧", "mode": "pin"})
    s.case("search_reorder_ok", "POST", A + "/search/overrides/reorder",
           token=admin, body={"term_keys": ["测试剧", "测试电影"]})
    s.case("search_reorder_bad", "POST", A + "/search/overrides/reorder",
           token=admin, body={"term_keys": ["测试剧"]})
    s.case("search_set_block", "POST", A + "/search/overrides", token=admin,
           body={"term": "测试电影", "mode": "block"})
    s.case("search_remove_override", "DELETE",
           A + "/search/overrides?term=" + urllib.parse.quote("垃圾词"), token=admin)
    s.case("search_delete_stats", "DELETE",
           A + "/search/terms?term=" + urllib.parse.quote("测试电影"), token=admin)
    s.case("search_ranking_after", "GET", A + "/search/ranking", token=admin)

    # ---- 可见性治理 + 扫描预设 ----
    G = A + "/emby/visibility-governance"
    s.case("vg_tasks", "GET", G + "/tasks", token=staff)
    s.case("vg_approve_unbound", "POST", G + "/tasks/1/approve", token=staff,
           body={"note": "核对无误"})
    s.case("vg_approve_bound", "POST", G + "/tasks/2/approve", token=staff,
           body={"note": ""})
    s.case("vg_reject", "POST", G + "/tasks/3/reject", token=staff,
           body={"note": "驳回"})
    s.case("vg_approve_done", "POST", G + "/tasks/1/approve", token=staff,
           body={})
    s.case("vg_events", "GET", G + "/events", token=staff)
    s.case("preset_get", "GET", A + "/emby/library-scan-presets/1", token=staff)
    s.case("preset_get_none", "GET", A + "/emby/library-scan-presets/2", token=staff)
    s.case("preset_put", "PUT", A + "/emby/library-scan-presets/2", token=staff,
           body={"preset": "tvshows", "extensions": "MKV, .mp4, mkv",
                 "path_filters": "[\"国产\", \"剧集\"]"})
    s.case("preset_put_bad", "PUT", A + "/emby/library-scan-presets/2", token=staff,
           body={"preset": "bogus"})

    # ---- TMDB 段 ----
    T = A + "/emby/scrape"
    s.case("tmdb_keys_get", "GET", T + "/tmdb-keys", token=staff)
    s.case("tmdb_keys_put", "PUT", T + "/tmdb-keys", token=staff,
           body={"keys": "key-one-1234, key-two-5678"})
    s.case("tmdb_keys_get2", "GET", T + "/tmdb-keys", token=staff)
    s.case("tmdb_key_add", "POST", T + "/tmdb-keys/add", token=staff,
           body={"key": "key-three-9999"})
    s.case("tmdb_key_add_dup", "POST", T + "/tmdb-keys/add", token=staff,
           body={"key": "key-three-9999"})
    s.case("tmdb_key_test", "POST", T + "/tmdb-test", token=staff,
           body={"keys": ["key-one-1234", "bad-key-0000"]})
    s.case("tmdb_key_delete", "DELETE", T + "/tmdb-keys/2", token=staff)
    s.case("tmdb_key_delete_oob", "DELETE", T + "/tmdb-keys/9", token=staff)
    s.case("tmdb_cooldown_reset", "POST", T + "/tmdb-keys/cooldown/reset",
           token=staff, body={})
    s.case("tmdb_mirror_get", "GET", T + "/tmdb-mirror", token=staff)
    s.case("tmdb_mirror_put", "PUT", T + "/tmdb-mirror", token=staff,
           body={"api_base": "https://tmdb.example.com/", "image_base": ""})
    s.case("tmdb_mirror_put_bad", "PUT", T + "/tmdb-mirror", token=staff,
           body={"api_base": "not a url"})
    s.case("tmdb_language_get", "GET", T + "/tmdb-language", token=staff)
    s.case("tmdb_language_put", "PUT", T + "/tmdb-language", token=staff,
           body={"language": "en-US"})
    s.case("tmdb_language_put_bad", "PUT", T + "/tmdb-language", token=staff,
           body={"language": "fr-FR"})
    s.case("tmdb_poster_language_get", "GET", T + "/tmdb-poster-language", token=staff)
    s.case("tmdb_poster_language_put", "PUT", T + "/tmdb-poster-language",
           token=staff, body={"language": "original"})
    # 把镜像基址恢复成假 TMDB，后面的 preview/bind 用例要真打假服务
    s.case("tmdb_mirror_restore", "PUT", T + "/tmdb-mirror", token=admin,
           body={"api_base": "http://127.0.0.1:18111/fake-tmdb/3",
                 "image_base": "https://image.tmdb.org/t/p"})
    s.case("tmdb_cooldowns_get", "GET", T + "/tmdb-key-cooldowns", token=staff)
    s.case("tmdb_cooldowns_put", "PUT", T + "/tmdb-key-cooldowns", token=staff,
           body={"cooldown_sec": 300, "invalid_cooldown_sec": 7200})

    # ---- 多源 ----
    s.case("meta_get", "GET", T + "/meta-sources", token=staff)
    s.case("meta_put_quirk", "PUT", T + "/meta-sources", token=staff,
           body={"prefer_chinese": False,
                 "rates": {"douban": 2.5},
                 "toggles": {"douban": False}})
    s.case("meta_get2", "GET", T + "/meta-sources", token=staff)
    s.case("meta_key_add", "POST", T + "/meta-sources/omdb/keys", token=admin,
           body={"key": "omdb-key-2222"})
    s.case("meta_key_add_unknown", "POST", T + "/meta-sources/nope/keys",
           token=admin, body={"key": "whatever-123"})
    s.case("meta_key_delete", "DELETE", T + "/meta-sources/omdb/keys/1",
           token=admin)
    s.case("meta_key_reset", "POST", T + "/meta-sources/omdb/keys/reset",
           token=admin, body={})
    s.case("meta_test_no_key", "POST", T + "/meta-sources/tvdb/test",
           token=admin, body={"title": "测试剧", "kind": "series"})
    s.case("meta_probe_unknown", "POST", T + "/meta-sources/test", token=staff,
           body={"title": "测试剧", "kind": "series", "source": "nope"})

    # ---- chase / auto-scan / douban / enrich ----
    s.case("chase_get", "GET", T + "/chase-new", token=staff)
    s.case("chase_put", "PUT", T + "/chase-new", token=staff,
           body={"interval": 15, "excluded": "2"})
    s.case("chase_get2", "GET", T + "/chase-new", token=staff)
    s.case("autoscan_get", "GET", T + "/auto-scan", token=staff)
    s.case("autoscan_put", "PUT", T + "/auto-scan", token=staff,
           body={"time": "04:30"})
    s.case("autoscan_put_bad", "PUT", T + "/auto-scan", token=staff,
           body={"time": "25:00"})
    s.case("douban_get", "GET", T + "/douban-config", token=staff)
    s.case("douban_put", "PUT", T + "/douban-config", token=staff,
           body={"enabled": False, "min_interval": 2.5})
    s.case("altmeta_get", "GET", T + "/altmeta-rates", token=staff)
    s.case("altmeta_put", "PUT", T + "/altmeta-rates", token=staff,
           body={"douban_rate": 0.5, "bangumi_rate": 61})
    s.case("douban_ban_get", "GET", T + "/douban-ban-downgrade", token=staff)
    s.case("douban_ban_put", "PUT", T + "/douban-ban-downgrade", token=staff,
           body={"enabled": True})
    s.case("fallback_get", "GET", T + "/unified-fallback", token=staff)
    s.case("fallback_put", "PUT", T + "/unified-fallback", token=staff,
           body={"enabled": False})
    s.case("enrich_tuning_get", "GET", T + "/enrich-tuning", token=staff)
    s.case("enrich_tuning_put_unknown", "PUT", T + "/enrich-tuning", token=staff,
           body={"values": {"bogus_key": "1"}})
    s.case("enrich_tuning_put", "PUT", T + "/enrich-tuning", token=staff,
           body={"values": {"enrich_max_attempts": "7", "enrich_batch": "50"}})
    s.case("night_get", "GET", T + "/enrich-episode-night", token=staff)
    s.case("night_put", "PUT", T + "/enrich-episode-night", token=staff,
           body={"night_start": "01:00", "night_end": "05:00"})
    s.case("epfields_get", "GET", T + "/enrich-episode-fields", token=staff)
    s.case("epfields_put", "PUT", T + "/enrich-episode-fields", token=staff,
           body={"title": True, "overview": False, "still": True})
    s.case("none_stats", "GET", T + "/enrich-none-stats", token=staff)
    s.case("field_stats", "GET", T + "/enrich-field-stats", token=staff)
    s.case("enrich_progress", "GET", T + "/enrich-progress", token=staff)
    s.case("requeue_dry", "POST", T + "/missing-metadata/requeue", token=staff,
           body={"dry_run": True})
    s.case("requeue_real", "POST", T + "/missing-metadata/requeue", token=staff,
           body={"dry_run": False, "limit": 10})
    s.case("probe_pause", "POST", T + "/probe/pause", token=staff, body={})
    s.case("probe_resume", "POST", T + "/probe/resume", token=staff, body={})
    s.case("probe_reset", "POST", T + "/probe/reset", token=staff,
           body={"scope": "all"})
    s.case("probe_reset_bad", "POST", T + "/probe/reset", token=staff,
           body={"scope": "bogus"})

    # ---- 条目刮削面 ----
    s.case("items_search", "GET", A + "/emby/items/search?q=" +
           urllib.parse.quote("测试"), token=staff)
    s.case("items_search_empty", "GET", A + "/emby/items/search?q=", token=staff)
    s.case("unidentified", "GET", A + "/emby/libraries/2/unidentified", token=staff)
    s.case("unidentified_404", "GET", A + "/emby/libraries/999/unidentified",
           token=staff)
    s.case("tmdb_search", "GET", T + "/tmdb/search?q=" +
           urllib.parse.quote("测试剧") + "&kind=series", token=staff)
    s.case("tmdb_preview", "GET", T + "/items/102/tmdb-preview?tmdb_id=6001",
           token=staff)
    s.case("tmdb_preview_imdb", "GET", T + "/items/102/tmdb-preview?tmdb_id=tt9001",
           token=staff)
    s.case("tmdb_preview_bad", "GET", T + "/items/102/tmdb-preview?tmdb_id=xx",
           token=staff)
    s.case("tmdb_bind", "POST", T + "/items/102/bind-tmdb", token=staff,
           body={"tmdb_id": "6001"})
    s.case("item_get", "GET", T + "/items/102", token=staff)
    s.case("item_unlock", "POST", T + "/items/102/unlock", token=staff, body={})
    s.case("item_lock", "POST", T + "/items/102/lock", token=staff, body={})

    # ---- 认亲 ----
    I = A + "/emby/identify-review/tasks"
    s.case("irev_list", "GET", I, token=staff)
    s.case("irev_get", "GET", I + "/1", token=staff)
    s.case("irev_rerun", "POST", I + "/1/rerun", token=staff, body={})
    s.case("irev_ignore_after_rerun", "POST", I + "/1/ignore", token=staff, body={})
    s.case("irev_bind", "POST", I + "/2/bind", token=staff,
           body={"tmdb_id": "6001"})
    s.case("irev_list_after", "GET", I, token=staff)

    # ---- 扫描队列 ----
    # running/history 两边来源不同（py=进程内任务表，go=库表+
    # Redis 共享真值），只对拍信封与 waiting（§17 拓扑注）
    s.case("scanqueue_get", "GET", A + "/emby/scan-queue", token=staff, pick=["enabled", "max_parallel", "mount_serial", "mount_owners", "mount_names", "waiting", "remote"])
    s.case("scan_live_running", "GET", A + "/emby/libraries/3/scan-live", token=staff)
    s.case("scan_live_idle", "GET", A + "/emby/libraries/1/scan-live", token=staff)
    s.case("scanqueue_cancel", "DELETE", A + "/emby/scan-queue/1", token=staff)
    s.case("scanqueue_cancel_missing", "DELETE", A + "/emby/scan-queue/999",
           token=staff)
    s.case("scanqueue_get_after", "GET", A + "/emby/scan-queue", token=staff,
           pick=["enabled", "max_parallel", "mount_serial", "mount_owners", "mount_names", "waiting", "remote"])
    s.case("rescrape_busy", "POST", T + "/libraries/1/rescrape", token=staff,
           body={})
    s.case("rescrape_owner", "POST", T + "/libraries/2/rescrape", token=staff,
           body={"policy": "all"})
    s.case("rescrape_ok", "POST", A + "/emby/scrape/libraries/3/rescrape",
           token=staff, body={})

    # ---- F4 artwork / 封面策略 / 镜像 ----
    M = A + "/media-library"
    s.case("artwork_list", "GET", M + "/artwork-overrides", token=staff)
    s.case("artwork_set", "POST", M + "/artwork-overrides", token=staff,
           body={"item_id": 201, "kind": "Backdrop",
                 "image_url": "https://img.example.com/b.jpg"})
    s.case("artwork_set_bad_kind", "POST", M + "/artwork-overrides", token=staff,
           body={"item_id": 201, "kind": "Logo",
                 "image_url": "https://img.example.com/b.jpg"})
    s.case("artwork_set_bad_url", "POST", M + "/artwork-overrides", token=staff,
           body={"item_id": 201, "kind": "Primary",
                 "image_url": "ftp://x/y.jpg"})
    s.case("artwork_set_deleted_item", "POST", M + "/artwork-overrides",
           token=staff, body={"item_id": 104, "kind": "Primary",
                              "image_url": "https://img.example.com/c.jpg"})
    s.case("artwork_delete", "DELETE", M + "/artwork-overrides/101/Primary",
           token=staff)
    s.case("artwork_delete_missing", "DELETE", M + "/artwork-overrides/101/Primary",
           token=staff)
    s.case("cover_strategy_get", "GET", M + "/cover-strategy", token=staff)
    s.case("cover_strategy_put", "PUT", M + "/cover-strategy", token=staff,
           body={"order": ["svg", "render", "svg"]})
    s.case("cover_strategy_put_unknown", "PUT", M + "/cover-strategy",
           token=staff, body={"order": ["bogus"]})
    s.case("cover_mirrors", "GET", M + "/cover-mirrors", token=staff)
    s.case("cover_mirror_retry", "POST", M + "/cover-mirrors/retry", token=staff,
           body={"source_hash": "a" * 64})
    s.case("cover_mirror_retry_pending", "POST", M + "/cover-mirrors/retry",
           token=staff, body={"source_hash": "b" * 64})
    s.case("cover_mirror_retry_missing", "POST", M + "/cover-mirrors/retry",
           token=staff, body={"source_hash": "f" * 64})

    # ---- 库封面生成（无可用海报 → 422 / 无模板 → 400 / 模板非法 → 400） ----
    # 用空库 4：lib1 在 bind 成功后已有缓存海报，预览会真出图
    s.case("cover_preview_422", "POST", A + "/emby/libraries/4/cover/preview",
           token=staff, body={"template": "poster", "title": "电影库"})
    s.case("cover_preview_bad_template", "POST",
           A + "/emby/libraries/1/cover/preview", token=staff,
           body={"template": "bogus"})
    s.case("cover_render_422", "POST", A + "/emby/libraries/4/cover/render",
           token=staff, body={"template": "poster", "title": "演唱会"})
    s.case("cover_regen_no_template", "POST",
           A + "/emby/libraries/1/cover/regenerate", token=staff, body={})
    s.case("cover_404", "POST", A + "/emby/libraries/999/cover/preview",
           token=staff, body={"template": "poster"})


if __name__ == "__main__":
    main()
