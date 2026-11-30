"""S4 会话写面对拍驱动（第 5 步）：逐用例「重置 → 打旧 → 快照 →
重置 → 打新 → 快照」，比较多步骤响应（状态码 + 体）与写后 DB 终态。

用法：s4_parity.py <cases.json> [only-substring]
  OLD=http://127.0.0.1:18091 NEW=http://127.0.0.1:18083（可 env 覆盖）
  DATABASE_URL / REDIS_URL 由调用方导出（run-proto-parity-s4.sh）。

用例形状（s4-cases.json）：
  {"name": ..., "steps": [
     {"method": "POST", "path": "/emby/Sessions/Playing",
      "body": "{...}", "token": "proto-token-user",
      "headers": {"X-Emby-Authorization": "..."}, "sleep_ms": 0},
     ...],
   "setup_sql": [...], "snap_umd": [[2, 101]], "snap_tokens": [...],
   "snap_variants": true}

比较口径（沿 S3）：
  - 响应：每步 JSON 深比（无 LastPlayedDate 这类时间字段，逐字比）；
    非 JSON 按字节比；Content-Type 只验 JSON 与否，不验参数。
  - DB 终态：sessions（全部列，时间戳新鲜度桶）、UMD、feed、
    守卫事件、站内信、令牌 is_revoked、转存变体 last_played_at。
"""
import datetime
import hashlib
import http.client
import json
import os
import subprocess
import sys
import time

import psycopg2

OLD = os.environ.get("OLD", "http://127.0.0.1:18091")
NEW = os.environ.get("NEW", "http://127.0.0.1:18083")
REPO = os.environ.get("REPO", "/data/home/worktrees/step5-s4")
SEED = os.path.join(REPO, "tools/proto-parity/harness/s4_seed.py")
PY = "/data/home/smoke-venv/bin/python"
CEDAR_REF = os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo")

TS_TOL = datetime.timedelta(seconds=600)


def parse_base(url):
    rest = url.split("://", 1)[1]
    host, _, port = rest.partition(":")
    return host, int(port)


def reset_fixture():
    subprocess.run([PY, SEED], check=True, capture_output=True,
                   cwd=CEDAR_REF)


def db_conn():
    return psycopg2.connect(os.environ["DATABASE_URL"])


def call_step(base, step):
    host, port = parse_base(base)
    conn = http.client.HTTPConnection(host, port, timeout=30)
    body = step.get("body")
    data = body.encode() if isinstance(body, str) else None
    headers = dict(step.get("headers") or {})
    token = step.get("token", "proto-token-user")
    if token:
        headers["X-Emby-Token"] = token
    ctype = step.get("content_type", "application/json")
    if ctype is not None:
        headers["Content-Type"] = ctype
    if data is not None:
        headers["Content-Length"] = str(len(data))
    if step.get("sleep_ms"):
        time.sleep(step["sleep_ms"] / 1000.0)
    conn.request(step["method"], step["path"], body=data, headers=headers)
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


def snapshot_sessions(conn):
    cur = conn.cursor()
    cur.execute(
        "SELECT session_key, server_session_id, variant, device_id,"
        " lease_identity, awaiting_first_report, user_id, item_id,"
        " device_name, client_name, client_version, remote_addr,"
        " play_method, start_time, last_update_at, position_ticks,"
        " is_paused, ended_at, rewards_settled_at"
        " FROM emby_playback_sessions ORDER BY id")
    rows = []
    for r in cur.fetchall():
        rows.append({
            "key": r[0], "server_id": r[1], "variant": r[2],
            "device_id": r[3], "lease": r[4], "awaiting": r[5],
            "user": r[6], "item": r[7], "device": r[8], "client": r[9],
            "version": r[10], "remote": r[11], "method": r[12],
            "start": norm_ts(r[13]), "updated": norm_ts(r[14]),
            "pos": r[15], "paused": r[16], "ended": norm_ts(r[17]),
            "settled": norm_ts(r[18]),
        })
    return rows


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


def snapshot_feed(conn):
    cur = conn.cursor()
    cur.execute("SELECT text, event_type, library, realm_id"
                " FROM panel_activity ORDER BY id")
    return [{"text": r[0], "type": r[1], "library": r[2],
             "realm": r[3]} for r in cur.fetchall()]


def snapshot_guard_events(conn):
    cur = conn.cursor()
    cur.execute("SELECT user_id, username, kind, action, is_baseline,"
                " ip, region, prev_region, sessions, detail"
                " FROM share_guard_events ORDER BY id")
    rows = [{"user": r[0], "username": r[1], "kind": r[2], "action": r[3],
             "baseline": r[4], "ip": r[5], "region": r[6],
             "prev_region": r[7], "sessions": r[8], "detail": r[9]}
            for r in cur.fetchall()]
    # 按内容排序：事件写入顺序在并发/通知路径下不保证，内容相同即等。
    rows.sort(key=lambda e: json.dumps(e, default=str, sort_keys=True))
    return rows


def snapshot_messages(conn):
    cur = conn.cursor()
    cur.execute("SELECT from_user_id, to_user_id, title, content,"
                " message_type, related_id, is_read"
                " FROM station_messages ORDER BY id")
    rows = [{"from": r[0], "to": r[1], "title": r[2], "content": r[3],
             "type": r[4], "related": r[5], "read": r[6]}
            for r in cur.fetchall()]
    # 按内容排序：站内信按 staff 行顺序写入，两侧顺序可能不同。
    rows.sort(key=lambda m: json.dumps(m, default=str, sort_keys=True))
    return rows


def snapshot_tokens(conn, plains):
    out = {}
    if not plains:
        return out
    cur = conn.cursor()
    for plain in plains:
        digest = hashlib.sha256(plain.encode()).hexdigest()
        cur.execute("SELECT is_revoked FROM emby_api_tokens WHERE token=%s",
                    (digest,))
        row = cur.fetchone()
        out[plain] = None if row is None else row[0]
    return out


def snapshot_variants(conn):
    cur = conn.cursor()
    cur.execute("SELECT item_id, owner_scope, owner_ref, status,"
                " last_played_at FROM emby_transfer_variants ORDER BY id")
    out = []
    for r in cur.fetchall():
        # last_played_at 用两档桶比：600 秒内 fresh、3600 秒内 recent、
        # 否则逐字比——variant-throttled 用例的 30 分钟前旧值靠 recent
        # 桶跨新旧两侧对齐（两次 setup 相差数秒，逐字比会误报）。
        v = r[4]
        if isinstance(v, datetime.datetime):
            now = datetime.datetime.now(datetime.timezone.utc)
            vv = v if v.tzinfo else v.replace(tzinfo=datetime.timezone.utc)
            gap = abs((now - vv).total_seconds())
            if gap < TS_TOL.total_seconds():
                played = "fresh"
            elif gap < 3600:
                played = "recent"
            else:
                played = vv.isoformat()
        else:
            played = v
        out.append({"item": r[0], "scope": r[1], "ref": r[2], "status": r[3],
                    "played_at": played})
    return out


def snapshot(case):
    with db_conn() as conn:
        snap = {
            "sessions": snapshot_sessions(conn),
            "umd": snapshot_umd(conn, [tuple(p) for p in case.get("snap_umd", [])]),
            "feed": snapshot_feed(conn),
            "guard_events": snapshot_guard_events(conn),
            "messages": snapshot_messages(conn),
            "tokens": snapshot_tokens(conn, case.get("snap_tokens", [])),
        }
        if case.get("snap_variants"):
            snap["variants"] = snapshot_variants(conn)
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
    if isinstance(a, dict) and isinstance(b, dict):
        if set(a) != set(b):
            return f"{path}: keys differ {sorted(set(a) ^ set(b))}"
        for k in a:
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


def compare_responses(old_list, new_list):
    if len(old_list) != len(new_list):
        return f"steps len {len(old_list)} != {len(new_list)}"
    for i, (old, new) in enumerate(zip(old_list, new_list)):
        o_status, o_raw, o_ct = old
        n_status, n_raw, n_ct = new
        if o_status != n_status:
            return (f"step {i}: status {o_status} != {n_status}"
                    f" (old={o_raw[:200]!r} new={n_raw[:200]!r})")
        if "application/json" in o_ct:
            try:
                oj = json.loads(o_raw.decode())
            except Exception as e:
                return f"step {i}: old body not JSON: {e}"
            try:
                nj = json.loads(n_raw.decode())
            except Exception as e:
                return f"step {i}: new body not JSON: {e} (old={o_raw[:200]!r})"
            err = deep_equal(oj, nj)
            if err:
                return f"step {i}: {err}"
        elif o_raw != n_raw:
            return (f"step {i}: raw body differs: {o_raw[:200]!r} !="
                    f" {n_raw[:200]!r}")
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
    steps = case["steps"]
    # 旧侧
    reset_fixture()
    run_setup(case)
    old_resp = [call_step(OLD, s) for s in steps]
    old_snap = snapshot(case)
    # 新侧
    reset_fixture()
    run_setup(case)
    new_resp = [call_step(NEW, s) for s in steps]
    new_snap = snapshot(case)
    errs = []
    err = compare_responses(old_resp, new_resp)
    if err:
        errs.append("response: " + err)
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
