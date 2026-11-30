"""S3 写面对拍驱动（第 5 步）：逐用例「重置 → 打旧 → 快照 →
重置 → 打新 → 快照」，比较响应（状态码 + 体）与写后 DB 终态。

用法：s3_parity.py <cases.json> [only-substring]
  OLD=http://127.0.0.1:18091 NEW=http://127.0.0.1:18083（可 env 覆盖）
  DATABASE_URL / REDIS_URL 由调用方导出（run-proto-parity-s3.sh）。

比较口径：
  - 响应：JSON 深比（LastPlayedDate 只验存在 + 双方在 60 秒内 +
    距现在 600 秒内）；非 JSON 按字节比；204 按空体比。
  - DB 终态：快照行逐字段比；时间戳字段（last_played_at /
    updated_at / created_at）双方都在距现在 600 秒内即算等，
    否则逐字比；行有无必须一致。
  - Redis（Library/Refresh 用例）：队列载荷只比 library_id /
    trigger / force_full（enqueued_at 是墙钟浮点）；dedup 集
    按集合比。
"""
import datetime
import http.client
import json
import os
import subprocess
import sys

import psycopg2
import redis as redis_lib

OLD = os.environ.get("OLD", "http://127.0.0.1:18091")
NEW = os.environ.get("NEW", "http://127.0.0.1:18083")
REPO = os.environ.get("REPO", "/data/home/worktrees/step5-s3")
SEED = os.path.join(REPO, "tools/proto-parity/harness/s3_seed.py")
PY = "/data/home/smoke-venv/bin/python"
CEDAR_REF = os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo")

TS_TOL = datetime.timedelta(seconds=600)
TS_GAP = datetime.timedelta(seconds=60)


def parse_base(url):
    rest = url.split("://", 1)[1]
    host, _, port = rest.partition(":")
    return host, int(port)


def reset_fixture():
    subprocess.run([PY, SEED], check=True, capture_output=True,
                   cwd=CEDAR_REF)


def db_conn():
    return psycopg2.connect(os.environ["DATABASE_URL"])


def redis_conn():
    url = os.environ.get("REDIS_URL", "")
    if not url:
        return None
    return redis_lib.Redis.from_url(url)


def call(base, case):
    host, port = parse_base(base)
    conn = http.client.HTTPConnection(host, port, timeout=30)
    body = case.get("body")
    data = body.encode() if isinstance(body, str) else None
    headers = {}
    token = case.get("token")
    if token:
        headers["X-Emby-Token"] = token
    ctype = case.get("content_type", "application/json")
    if ctype is not None:
        headers["Content-Type"] = ctype
    if data is not None:
        headers["Content-Length"] = str(len(data))
    conn.request(case["method"], case["path"], body=data, headers=headers)
    resp = conn.getresponse()
    raw = resp.read()
    ctype_resp = resp.getheader("Content-Type", "")
    conn.close()
    return resp.status, raw, ctype_resp


def norm_ts(value):
    """时间戳归一化：距现在 600 秒内 → 'fresh'，否则原值。"""
    if value is None:
        return None
    if isinstance(value, datetime.datetime):
        now = datetime.datetime.now(datetime.timezone.utc)
        v = value if value.tzinfo else value.replace(tzinfo=datetime.timezone.utc)
        if abs((now - v).total_seconds()) < TS_TOL.total_seconds():
            return "fresh"
        return v.isoformat()
    return value


def snapshot_umd(conn, pairs):
    out = {}
    if not pairs:
        return out
    cur = conn.cursor()
    for uid, iid in pairs:
        cur.execute(
            "SELECT playback_position_ticks, max_position_ticks, play_count,"
            " played, is_favorite, hide_from_resume, last_played_at, updated_at"
            " FROM emby_user_media_data WHERE user_id=%s AND item_id=%s",
            (uid, iid))
        row = cur.fetchone()
        if row is None:
            out[f"{uid}:{iid}"] = None
            continue
        out[f"{uid}:{iid}"] = {
            "pos": row[0], "max_pos": row[1], "play_count": row[2],
            "played": row[3], "fav": row[4], "hide": row[5],
            "last_played_at": norm_ts(row[6]),
            "updated_at": norm_ts(row[7]),
        }
    return out


def snapshot_segments(conn, item_ids):
    out = {}
    if not item_ids:
        return out
    cur = conn.cursor()
    for iid in item_ids:
        cur.execute(
            "SELECT id, segment_type, start_ticks, end_ticks, source,"
            " source_detail, is_suppressed, created_at, updated_at"
            " FROM emby_media_segments WHERE item_id=%s ORDER BY id", (iid,))
        rows = []
        for r in cur.fetchall():
            rows.append({
                "id": r[0], "type": r[1], "start": r[2], "end": r[3],
                "source": r[4], "detail": r[5], "suppressed": r[6],
                "created_at": norm_ts(r[7]), "updated_at": norm_ts(r[8]),
            })
        out[iid] = rows
    return out


def snapshot_config(conn, keys):
    out = {}
    if not keys:
        return out
    cur = conn.cursor()
    for k in keys:
        cur.execute(
            "SELECT value, description, updated_at FROM system_configs"
            " WHERE key=%s", (k,))
        row = cur.fetchone()
        if row is None:
            out[k] = None
        else:
            out[k] = {"value": row[0], "description": row[1],
                      "updated_at": norm_ts(row[2])}
    return out


def snapshot_redis(r):
    if r is None:
        return None
    queue = r.lrange("aetrix:scan:queue", 0, -1)
    payloads = []
    for raw in queue:
        p = json.loads(raw.decode())
        payloads.append({"library_id": p["library_id"],
                         "trigger": p["trigger"],
                         "force_full": p["force_full"]})
    dedup = sorted(int(x) for x in r.smembers("aetrix:scan:dedup"))
    return {"queue": payloads, "dedup": dedup}


def snapshot(case):
    with db_conn() as conn:
        snap = {
            "umd": snapshot_umd(conn, [tuple(p) for p in case.get("snap_umd", [])]),
            "segments": snapshot_segments(conn, case.get("snap_segments", [])),
            "config": snapshot_config(conn, case.get("snap_config", [])),
        }
    if case.get("snap_redis"):
        snap["redis"] = snapshot_redis(redis_conn())
    return snap


def run_setup(case):
    sqls = case.get("setup_sql", [])
    if not sqls:
        return
    with db_conn() as conn:
        cur = conn.cursor()
        for sql in sqls:
            cur.execute(sql)
        conn.commit()


def deep_equal(a, b, path="$"):
    """JSON 深比；LastPlayedDate 只验存在 + 新鲜度 + 双方 60 秒内。"""
    if isinstance(a, dict) and isinstance(b, dict):
        if set(a) != set(b):
            return f"{path}: keys differ {sorted(set(a) ^ set(b))}"
        for k in a:
            if k == "LastPlayedDate":
                err = check_last_played(a[k], b[k], path + "." + k)
                if err:
                    return err
                continue
            err = deep_equal(a[k], b[k], path + "." + k)
            if err:
                return err
        return None
    if isinstance(a, list) and isinstance(b, list):
        if len(a) != len(b):
            return f"{path}: len {len(a)} != {len(b)}"
        for i, (x, y) in enumerate(zip(a, b)):
            err = deep_equal(x, y, f"{path}[{i}]")
            if err:
                return err
        return None
    if isinstance(a, float) or isinstance(b, float):
        if float(a) != float(b):
            return f"{path}: {a!r} != {b!r}"
        return None
    if a != b:
        return f"{path}: {a!r} != {b!r}"
    return None


def parse_ts(s):
    if not isinstance(s, str):
        return None
    try:
        v = datetime.datetime.fromisoformat(s.replace("Z", "+00:00"))
        if v.tzinfo is None:
            v = v.replace(tzinfo=datetime.timezone.utc)
        return v
    except ValueError:
        return None


def check_last_played(a, b, path):
    ta, tb = parse_ts(a), parse_ts(b)
    if ta is None or tb is None:
        return f"{path}: unparsable {a!r} vs {b!r}"
    now = datetime.datetime.now(datetime.timezone.utc)
    if abs((ta - tb).total_seconds()) > TS_GAP.total_seconds():
        return f"{path}: gap {ta} vs {tb} > 60s"
    if abs((now - ta).total_seconds()) > TS_TOL.total_seconds():
        return f"{path}: old value stale {ta}"
    if abs((now - tb).total_seconds()) > TS_TOL.total_seconds():
        return f"{path}: new value stale {tb}"
    return None


def compare_response(old, new):
    o_status, o_raw, o_ct = old
    n_status, n_raw, n_ct = new
    if o_status != n_status:
        return f"status {o_status} != {n_status}"
    if o_status == 204:
        if o_raw != b"" or n_raw != b"":
            return "204 with non-empty body"
        return None
    if "application/json" in o_ct:
        try:
            oj = json.loads(o_raw.decode())
        except Exception as e:
            return f"old body not JSON: {e}"
        try:
            nj = json.loads(n_raw.decode())
        except Exception as e:
            return f"new body not JSON: {e} (old={o_raw[:200]!r})"
        return deep_equal(oj, nj)
    if o_raw != n_raw:
        return f"raw body differs: {o_raw[:200]!r} != {n_raw[:200]!r}"
    return None


def compare_snap(old, new):
    if old.keys() != new.keys():
        return f"snap keys differ: {old.keys()} vs {new.keys()}"
    for section in old:
        if old[section] != new[section]:
            return (f"{section} differs:\n  old={json.dumps(old[section], default=str, sort_keys=True)}\n"
                    f"  new={json.dumps(new[section], default=str, sort_keys=True)}")
    return None


def run_case(case):
    repeat = case.get("repeat", 1)
    # 旧侧
    reset_fixture()
    run_setup(case)
    old_resp = None
    for _ in range(repeat):
        old_resp = call(OLD, case)
    old_snap = snapshot(case)
    # 新侧
    reset_fixture()
    run_setup(case)
    new_resp = None
    for _ in range(repeat):
        new_resp = call(NEW, case)
    new_snap = snapshot(case)
    errs = []
    err = compare_response(old_resp, new_resp)
    if err:
        errs.append("response: " + err)
        errs.append(f"  old={old_resp[0]} {old_resp[1][:300]!r}")
        errs.append(f"  new={new_resp[0]} {new_resp[1][:300]!r}")
    err = compare_snap(old_snap, new_snap)
    if err:
        errs.append("db: " + err)
    return errs


def main():
    cases_file = sys.argv[1]
    only = sys.argv[2] if len(sys.argv) > 2 else None
    with open(cases_file) as f:
        cases = json.load(f)["cases"]
    passed, failed = 0, 0
    failures = []
    for case in cases:
        if only and only not in case["name"]:
            continue
        try:
            errs = run_case(case)
        except Exception as e:
            errs = [f"driver error: {e!r}"]
        if errs:
            failed += 1
            failures.append((case["name"], errs))
            print(f"FAIL {case['name']}")
            for e in errs:
                print("   " + e.replace("\n", "\n   "))
        else:
            passed += 1
            print(f"PASS {case['name']}")
    print(f"\n{passed} passed, {failed} failed, {passed + failed} total")
    if failures:
        sys.exit(1)


if __name__ == "__main__":
    main()
