"""S7 流面对拍驱动（第 5 步收口片）。

逐例：重置夹具（进程内重跑 s7_seed 回种子基线 → 用例 config /
sql / redis 覆盖）→ settle → 同一请求序分别打 old（Python
harness）与 new（Go cmd/proto）→ 比对：

- 响应：状态码 + 关键头子集（Content-Type / Content-Range /
  Accept-Ranges / Content-Length / ETag / Last-Modified /
  Cache-Control / Content-Disposition / Location / X-Error-Code /
  X-Accel-Buffering；Retry-After ±2s）+ 体（JSON 深比 / 非 JSON
  字节比；multipart/byteranges 的 boundary 归一化后字节比）；
- 六面终态：emby_play_start_events / drive_play_access_events /
  emby_watch_stream_activity / user_traffic_usage_daily /
  emby_transfer_variants / emby_transfer_jobs 的规范化快照深比
  （时间戳与毫秒列剔除，detail JSON 解析后深比）。

play_start 事件两侧都是异步批量落库（1 秒节拍），快照前统一
settle 1.8 秒。进程内状态（策略表 60 秒缓存等）靠轮次重启隔离：
策略类用例自成一轮且同轮内策略行不变。

用例 redis 植入：[["SETEX", key, ttl, value], ...]，value 里的
{EXP+N} 占位替换为 time.time()+N（描述符 exp 字段用）。

环境：OLD / NEW、DATABASE_URL、CEDAR_REF、REDIS_URL。
"""
import http.client
import io
import json
import os
import re
import sys
import time
import urllib.parse
from contextlib import redirect_stdout

import psycopg2
import redis as redis_lib

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.environ.get("CEDAR_REF", ""))

OLD = os.environ.get("OLD", "http://127.0.0.1:18091")
NEW = os.environ.get("NEW", "http://127.0.0.1:18083")
DB_URL = os.environ["DATABASE_URL"].replace(
    "postgresql+psycopg2://", "postgresql://")
REDIS_URL = os.environ.get("REDIS_URL", "redis://127.0.0.1:16399/0")

CMP_HEADERS = [
    "Content-Type", "Content-Range", "Accept-Ranges", "Content-Length",
    "ETag", "Last-Modified", "Cache-Control", "Content-Disposition",
    "Location", "X-Error-Code", "X-Accel-Buffering",
]

_seed_mod = None


def db_conn():
    conn = psycopg2.connect(DB_URL)
    conn.autocommit = True
    return conn


def reset_fixture(case):
    global _seed_mod
    if _seed_mod is None:
        import s7_seed
        _seed_mod = s7_seed
    with redirect_stdout(io.StringIO()):
        _seed_mod.main()
    media_dir = os.environ.get(
        "S7_MEDIA_DIR",
        os.path.expanduser("~/workspace/.parity-s7/media"))
    conn = db_conn()
    cur = conn.cursor()
    # 配置面归一：清掉上一例残留（如 allow_download），再回填
    # 种子三键基线（种子本身只 upsert 不清扫）。
    cur.execute("DELETE FROM system_configs")
    for key, value in (("play_inline_transfer_enabled", "false"),
                       ("drive_direct_play_enabled", "false"),
                       ("drive_relay_enabled", "true")):
        cur.execute(
            "INSERT INTO system_configs (key, value) VALUES (%s, %s)",
            (key, value))
    # 种子不清理的授权表与事件表在此归零，防用例间串扰。
    for tbl in ("user_source_path_grants", "library_access_grants",
                "role_template_source_path_grants",
                "emby_play_start_events", "emby_watch_stream_activity"):
        cur.execute(f"DELETE FROM {tbl}")
    for key, value in (case.get("config") or {}).items():
        cur.execute("DELETE FROM system_configs WHERE key=%s", (key,))
        if value is not None:
            cur.execute(
                "INSERT INTO system_configs (key, value) VALUES (%s, %s)",
                (key, value.replace("{MEDIA_DIR}", media_dir)))
    for stmt in case.get("sql") or []:
        cur.execute(stmt.replace("{MEDIA_DIR}", media_dir))
    conn.close()
    rds = redis_lib.Redis.from_url(REDIS_URL)
    for op in case.get("redis") or []:
        if op[0] == "SETEX":
            value = re.sub(r"\{EXP\+(\d+)\}",
                           lambda m: str(time.time() + int(m.group(1))),
                           op[3])
            rds.setex(op[1], int(op[2]), value)
        elif op[0] == "DEL":
            rds.delete(op[1])
    rds.close()


def _norm_detail(raw):
    if raw is None:
        return None
    try:
        return json.loads(raw)
    except Exception:
        return raw


def snapshot():
    conn = db_conn()
    cur = conn.cursor()
    faces = {}
    cur.execute(
        "SELECT user_id, item_id, provider, method, variant, result,"
        " error_kind FROM emby_play_start_events ORDER BY id")
    faces["play_events"] = [list(r) for r in cur.fetchall()]
    cur.execute(
        "SELECT user_id, item_id, entry, action, result, reason, detail"
        " FROM drive_play_access_events ORDER BY id")
    faces["access_events"] = [
        [u, i, e, a, rs, rn, _norm_detail(d)]
        for u, i, e, a, rs, rn, d in cur.fetchall()]
    cur.execute(
        "SELECT user_id, item_id, device_key, pending_segments"
        " FROM emby_watch_stream_activity ORDER BY user_id, item_id")
    faces["watch"] = [list(r) for r in cur.fetchall()]
    cur.execute(
        "SELECT user_id, relay_bytes, local_bytes, direct_plays"
        " FROM user_traffic_usage_daily ORDER BY user_id")
    faces["traffic"] = [list(r) for r in cur.fetchall()]
    cur.execute(
        "SELECT item_id, variant_file_id, status, stale_count"
        " FROM emby_transfer_variants ORDER BY id")
    faces["variants"] = [list(r) for r in cur.fetchall()]
    cur.execute(
        "SELECT item_id, status, trigger FROM emby_transfer_jobs"
        " ORDER BY id")
    faces["jobs"] = [list(r) for r in cur.fetchall()]
    conn.close()
    return faces


def call(base, step):
    parts = urllib.parse.urlsplit(base)
    conn = http.client.HTTPConnection(parts.hostname, parts.port,
                                      timeout=60)
    headers = dict(step.get("headers") or {})
    body = None
    if "body" in step:
        body = json.dumps(step["body"]).encode("utf-8")
        headers.setdefault("Content-Type", "application/json")
    conn.request(step.get("method", "GET"), step["path"],
                 body=body, headers=headers)
    resp = conn.getresponse()
    data = resp.read()
    out = {"status": resp.status, "body": data,
           "headers": {h: resp.getheader(h) for h in CMP_HEADERS},
           "retry_after": resp.getheader("Retry-After")}
    conn.close()
    return out


def normalize_body(resp):
    """回 (kind, value)：JSON 深比或字节比；multipart 先归一
    boundary（体与 Content-Type 一并处理）。"""
    raw = resp["body"]
    ctype = resp["headers"].get("Content-Type") or ""
    if ctype.startswith("multipart/byteranges"):
        m = re.search(r"boundary=([0-9a-f]+)", ctype)
        if m:
            raw = raw.replace(m.group(1).encode(), b"<BOUNDARY>")
    try:
        return ("json", json.loads(raw.decode("utf-8")))
    except Exception:
        return ("bytes", raw)


def deep_diff(a, b, path="$"):
    if type(a) is not type(b):
        return f"{path}: type {type(a).__name__} != {type(b).__name__} ({a!r} vs {b!r})"
    if isinstance(a, dict):
        if set(a) != set(b):
            return f"{path}: keys {sorted(set(a) ^ set(b))} differ"
        for k in a:
            d = deep_diff(a[k], b[k], path + "." + str(k))
            if d:
                return d
        return None
    if isinstance(a, list):
        if len(a) != len(b):
            return f"{path}: len {len(a)} != {len(b)}"
        for i, (x, y) in enumerate(zip(a, b)):
            d = deep_diff(x, y, f"{path}[{i}]")
            if d:
                return d
        return None
    if a != b:
        return f"{path}: {a!r} != {b!r}"
    return None


def compare_response(old, new, errors, label):
    if old["status"] != new["status"]:
        errors.append(f"{label}: status {old['status']} != {new['status']}")
    oh, nh = dict(old["headers"]), dict(new["headers"])
    for h in ("Content-Type",):
        oc, nc = oh.get(h), nh.get(h)
        if (oc or "").startswith("multipart/byteranges"):
            oc = "multipart/byteranges"
        if (nc or "").startswith("multipart/byteranges"):
            nc = "multipart/byteranges"
        if oc != nc:
            errors.append(f"{label}: {h} {oc!r} != {nc!r}")
    for h in CMP_HEADERS[1:]:
        if oh.get(h) != nh.get(h):
            errors.append(f"{label}: header {h} {oh.get(h)!r} != {nh.get(h)!r}")
    ora, nra = old["retry_after"], new["retry_after"]
    if (ora is None) != (nra is None):
        errors.append(f"{label}: Retry-After presence {ora!r} vs {nra!r}")
    elif ora is not None and abs(int(ora) - int(nra)) > 2:
        errors.append(f"{label}: Retry-After {ora} vs {nra} (>2s apart)")
    o = normalize_body(old)
    n = normalize_body(new)
    if o[0] != n[0]:
        errors.append(f"{label}: body kind {o[0]} != {n[0]}")
    elif o[0] == "bytes":
        if o[1] != n[1]:
            errors.append(
                f"{label}: body bytes differ (len {len(o[1])} vs"
                f" {len(n[1])}): {o[1][:100]!r} vs {n[1][:100]!r}")
    else:
        d = deep_diff(o[1], n[1])
        if d:
            errors.append(f"{label}: body diff at {d}")


def run_case(case):
    errors = []
    sides = {}
    for side, base in (("old", OLD), ("new", NEW)):
        reset_fixture(case)
        base_traffic = snapshot()["traffic"] if case.get(
            "snap_traffic") else None
        resps = [call(base, step) for step in case["steps"]]
        time.sleep(case.get("settle", 1.8))
        if base_traffic is not None:
            # 流量计量两侧都是 30 秒批量落库：轮询到本侧流量面
            # 相对基线变化（落库完成）或 40 秒超时为止。
            deadline = time.time() + 40
            while time.time() < deadline:
                if snapshot()["traffic"] != base_traffic:
                    break
                time.sleep(1.0)
        sides[side] = (resps, snapshot())
    old_resps, old_snap = sides["old"]
    new_resps, new_snap = sides["new"]
    for i, (o, n) in enumerate(zip(old_resps, new_resps)):
        compare_response(o, n, errors, f"step{i}")
    if case.get("snap", True):
        if not case.get("snap_traffic"):
            # 流量面是 30 秒批落库 + 跨例 pending 串扰面，只在
            # snap_traffic 用例（自成一轮、进程新鲜）里比。
            old_snap = {k: v for k, v in old_snap.items()
                        if k != "traffic"}
            new_snap = {k: v for k, v in new_snap.items()
                        if k != "traffic"}
        d = deep_diff(old_snap, new_snap, "snap")
        if d:
            errors.append(f"final-state diff at {d}")
    return errors


def main():
    files = sys.argv[1:]
    only = os.environ.get("S7_ONLY", "")
    total = passed = 0
    for path in files:
        with open(path, encoding="utf-8") as fh:
            cases = json.load(fh)
        for case in cases:
            if only and only not in case["name"]:
                continue
            total += 1
            errors = run_case(case)
            if errors:
                print(f"FAIL {case['name']}")
                for e in errors:
                    print(f"     {e}")
            else:
                passed += 1
                print(f"PASS {case['name']}")
    print(f"== {passed}/{total} passed")
    return 0 if passed == total else 1


if __name__ == "__main__":
    sys.exit(main())
