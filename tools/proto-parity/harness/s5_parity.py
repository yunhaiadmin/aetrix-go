"""S5 播放面对拍驱动（第 5 步）：逐用例「重置 → 打旧 → 快照 →
重置 → 打新 → 快照」，比较响应（状态码 + JSON 深比）与写后终态。

与 S4 驱动的差异（S5 专属口径）：
  - 响应归一化：PlaySessionId 归一为 <psid>（另验格式）；一切 URL
    里的 uid/exp/sign 三件套先验签（HMAC-SHA256(SECRET_KEY,
    "{uid}:{guid}:{exp}") 前 32 hex，与两边共享密钥同算法——验过
    即证明跨实现签发等价，§6.2）再归一为 <exp>/<sign>。
  - xverify 用例：签发侧与消费侧交叉（旧签新验 / 新签旧验），
    证明 Go 签发的 sign 能被 Python 消费、反之亦然。
  - 快照：播放取用事件、一等会话、转存任务/决策轮、交付计划
    （等异步写落定）、条目 probe 字段、直链发放台账、Redis 基础
    体缓存（rb:pi:* 解析后深比）。

用法：s5_parity.py <cases.json> [only-substring]
"""
import datetime
import hashlib
import hmac as hmac_mod
import http.client
import json
import os
import re
import subprocess
import sys
import time
import urllib.parse

import psycopg2

OLD = os.environ.get("OLD", "http://127.0.0.1:18091")
NEW = os.environ.get("NEW", "http://127.0.0.1:18083")
REPO = os.environ.get("REPO", "/data/home/worktrees/step5-s5")
SEED = os.path.join(REPO, "tools/proto-parity/harness/s5_seed.py")
PY = "/data/home/smoke-venv/bin/python"
CEDAR_REF = os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo")
SECRET = os.environ.get("SECRET_KEY", "proto-parity-secret").encode()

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
    token = step.get("token")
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


# ---- 响应归一化 -------------------------------------------------------------

SIGN_PARAMS = re.compile(r"([?&])uid=(\d+)&exp=(\d+)&sign=([0-9a-f]{32})")


def verify_and_normalize_url(url, errors):
    """验签 URL 中的 uid/exp/sign（guid 取 MediaSourceId 或路径段），
    通过后把 exp/sign 归一。"""
    def repl(m):
        uid, exp, sign = m.group(2), m.group(3), m.group(4)
        guid = None
        q = urllib.parse.parse_qs(urllib.parse.urlparse(url).query)
        if q.get("MediaSourceId"):
            guid = q["MediaSourceId"][0].split(":")[0]
        if not guid:
            mm = re.search(r"/Videos/([^/]+)/", url)
            if mm:
                guid = mm.group(1)
        if not guid:
            errors.append(f"sign url without guid: {url[:120]}")
            return m.group(0)
        expect = hmac_mod.new(
            SECRET, f"{uid}:{guid}:{exp}".encode(),
            hashlib.sha256).hexdigest()[:32]
        if expect != sign:
            errors.append(f"sign mismatch for uid={uid} guid={guid}")
        now = int(time.time())
        if not (now - 60 < int(exp) <= now + 100000):
            errors.append(f"exp out of window: {exp} vs now {now}")
        return f"{m.group(1)}uid={uid}&exp=<exp>&sign=<sign>"
    return SIGN_PARAMS.sub(repl, url)


def normalize(value, errors, key=None):
    if key == "PlaySessionId" and isinstance(value, str):
        if not re.fullmatch(r"[0-9a-f]{16}([0-9a-f]{16})?", value):
            errors.append(f"PlaySessionId bad format: {value}")
        return "<psid>"
    if isinstance(value, str):
        if "sign=" in value and "uid=" in value:
            return verify_and_normalize_url(value, errors)
        return value
    if isinstance(value, dict):
        return {k: normalize(v, errors, k) for k, v in value.items()}
    if isinstance(value, list):
        return [normalize(v, errors) for v in value]
    return value


# ---- 快照 -------------------------------------------------------------------

def norm_ts(value):
    if value is None:
        return None
    if isinstance(value, datetime.datetime):
        now = datetime.datetime.now(datetime.timezone.utc)
        v = value if value.tzinfo else value.replace(
            tzinfo=datetime.timezone.utc)
        if abs((now - v).total_seconds()) < TS_TOL.total_seconds():
            return "fresh"
        return v.isoformat()
    return value


def snapshot_access_events(conn):
    cur = conn.cursor()
    cur.execute("SELECT user_id, item_id, entry, action, result, reason"
                " FROM drive_play_access_events ORDER BY id")
    return [{"user": r[0], "item": r[1], "entry": r[2], "action": r[3],
             "result": r[4], "reason": r[5]} for r in cur.fetchall()]


def snapshot_sessions(conn):
    cur = conn.cursor()
    cur.execute("SELECT session_key, server_session_id, variant,"
                " device_id, lease_identity, awaiting_first_report,"
                " user_id, item_id FROM emby_playback_sessions ORDER BY id")
    out = []
    for r in cur.fetchall():
        lease = r[4]
        if isinstance(lease, str) and lease.startswith("ses:"):
            lease = "ses:<key>"
        out.append({"key": "<key>", "server_id": "<key>",
                    "variant": r[2], "device_id": r[3],
                    "lease": lease, "awaiting": r[5],
                    "user": r[6], "item": r[7]})
    return out


def snapshot_jobs(conn):
    cur = conn.cursor()
    cur.execute("SELECT item_id, trigger, provider, owner_scope,"
                " owner_ref, dest_drive_id, status, error_kind,"
                " COALESCE(gate_rebuild,false) FROM emby_transfer_jobs"
                " ORDER BY id")
    return [{"item": r[0], "trigger": r[1], "provider": r[2],
             "scope": r[3], "ref": r[4], "dest": r[5], "status": r[6],
             "error_kind": r[7], "rebuild": r[8]} for r in cur.fetchall()]


def snapshot_decisions(conn):
    cur = conn.cursor()
    cur.execute("SELECT scope, resource_key, decision, reason,"
                " execution_ref, candidates_json, policy_hash"
                " FROM transfer_decision_rounds ORDER BY id")
    out = []
    for r in cur.fetchall():
        cand = None
        if r[5]:
            try:
                cand = json.loads(r[5])
            except Exception:
                cand = r[5]
        if isinstance(cand, dict) and cand.get("job_id") is not None:
            cand["job_id"] = "<id>"
        out.append({"scope": r[0], "resource": r[1], "decision": r[2],
                    "reason": r[3],
                    "exec_ref": "<id>" if r[4] is not None else None,
                    "candidates": cand, "policy_hash": r[6]})
    return out


def snapshot_plans(conn, wait=False):
    # 交付计划是后台 spawn 写：用例标 wait_plans 时等落定（约 3 秒）。
    deadline = time.time() + (3 if wait else 0)
    rows = []
    while True:
        cur = conn.cursor()
        cur.execute("SELECT user_id, item_id, plan_json"
                    " FROM playback_delivery_plans ORDER BY user_id, item_id")
        rows = cur.fetchall()
        if rows or time.time() > deadline:
            break
        time.sleep(0.2)
    out = []
    for r in rows:
        try:
            plan = json.loads(r[2])
            legs = plan.get("legs")
        except Exception:
            legs = r[2]
        if isinstance(legs, list):
            for leg in legs:
                if isinstance(leg, dict):
                    for k in ("variant_id", "job_id"):
                        if leg.get(k) is not None:
                            leg[k] = "<id>"
        out.append({"user": r[0], "item": r[1], "legs": legs})
    return out


def snapshot_probe(conn, item_ids):
    if not item_ids:
        return {}
    cur = conn.cursor()
    out = {}
    for iid in item_ids:
        cur.execute("SELECT COALESCE(probe_status,''),"
                    " COALESCE(probe_priority,0), COALESCE(probe_attempts,0),"
                    " probe_next_retry_at IS NULL FROM emby_items"
                    " WHERE id=%s", (iid,))
        row = cur.fetchone()
        out[str(iid)] = None if row is None else {
            "status": row[0], "prio": row[1], "attempts": row[2],
            "retry_null": row[3]}
    return out


def snapshot_issue_logs(conn):
    cur = conn.cursor()
    cur.execute("SELECT user_id, item_id, variant_id, variant_file_id, via"
                " FROM emby_direct_issue_logs ORDER BY id")
    return [{"user": r[0], "item": r[1], "variant": r[2], "fid": r[3],
             "via": r[4]} for r in cur.fetchall()]


def snapshot_redis_pi():
    try:
        import redis as redis_lib
        client = redis_lib.Redis.from_url(
            os.environ.get("REDIS_URL", "redis://127.0.0.1:16399/0"))
        out = {}
        for key in sorted(client.scan_iter(match="rb:pi:*")):
            raw = client.get(key)
            try:
                out[key.decode()] = json.loads(raw)
            except Exception:
                out[key.decode()] = raw.decode(errors="replace")
        return out
    except Exception as exc:  # noqa: BLE001
        return {"error": repr(exc)}


def snapshot(case):
    with db_conn() as conn:
        return {
            "access_events": snapshot_access_events(conn),
            "sessions": snapshot_sessions(conn),
            "jobs": snapshot_jobs(conn),
            "decisions": snapshot_decisions(conn),
            "plans": snapshot_plans(conn, case.get("wait_plans", False)),
            "probe": snapshot_probe(conn, case.get("snap_items", [])),
            "issue_logs": snapshot_issue_logs(conn),
            "redis_pi": snapshot_redis_pi(),
        }


# ---- 比较 -------------------------------------------------------------------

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


def run_setup(case):
    sqls = case.get("setup_sql", [])
    if not sqls:
        return
    with db_conn() as conn:
        cur = conn.cursor()
        for sql in sqls:
            cur.execute(sql)
        conn.commit()


def compare_response_pair(old, new, errors):
    o_status, o_raw, o_ct = old
    n_status, n_raw, n_ct = new
    if o_status != n_status:
        return (f"status {o_status} != {n_status}"
                f" (old={o_raw[:200]!r} new={n_raw[:200]!r})")
    if "application/json" in o_ct or "application/json" in n_ct:
        try:
            oj = json.loads(o_raw.decode())
            nj = json.loads(n_raw.decode())
        except Exception as e:
            return f"body not JSON: {e}"
        o_errs, n_errs = [], []
        oj = normalize(oj, o_errs)
        nj = normalize(nj, n_errs)
        for e in o_errs:
            errors.append("old-side: " + e)
        for e in n_errs:
            errors.append("new-side: " + e)
        err = deep_equal(oj, nj)
        if err:
            return err
        return None
    if o_raw != n_raw:
        return f"raw body differs: {o_raw[:200]!r} != {n_raw[:200]!r}"
    return None


def run_case(case):
    steps = case["steps"]
    reset_fixture()
    run_setup(case)
    old_resp = [call_step(OLD, s) for s in steps]
    old_snap = snapshot(case)
    reset_fixture()
    run_setup(case)
    new_resp = [call_step(NEW, s) for s in steps]
    new_snap = snapshot(case)
    errs = []
    if len(old_resp) != len(new_resp):
        errs.append("steps len differ")
    for i, (o, n) in enumerate(zip(old_resp, new_resp)):
        err = compare_response_pair(o, n, errs)
        if err:
            errs.append(f"step {i} response: " + err)
    if old_snap.keys() != new_snap.keys():
        errs.append("snap keys differ")
    for section in old_snap:
        if old_snap[section] != new_snap[section]:
            errs.append(
                f"{section} differs:\n  old={json.dumps(old_snap[section], default=str, sort_keys=True)}\n"
                f"  new={json.dumps(new_snap[section], default=str, sort_keys=True)}")
    return errs


def extract_triple(resp):
    status, raw, _ct = resp
    if status != 200:
        return None
    body = json.loads(raw.decode())
    for src in body.get("MediaSources") or []:
        url = src.get("DirectStreamUrl") or ""
        m = SIGN_PARAMS.search(url)
        if m:
            return {"uid": m.group(2), "exp": m.group(3),
                    "sign": m.group(4)}
    return None


def run_xverify(case):
    """签发/消费交叉：旧签 → 新消费、新签 → 旧消费，响应须一致。"""
    xv = case["xverify"]
    issue_step = xv["issue_step"]
    errs = []
    triples = {}
    for label, base in (("old", OLD), ("new", NEW)):
        reset_fixture()
        run_setup(case)
        resp = call_step(base, issue_step)
        triple = extract_triple(resp)
        if triple is None:
            return [f"{label} issue failed: status={resp[0]}"]
        triples[label] = triple
    results = {}
    for label, base, triple in (("old-consumes-new", OLD, triples["new"]),
                                ("new-consumes-old", NEW, triples["old"])):
        reset_fixture()
        run_setup(case)
        for sql in xv.get("revoke_sql", []):
            with db_conn() as conn:
                cur = conn.cursor()
                cur.execute(sql)
                conn.commit()
        path = xv["consume_path"].format(**triple)
        step = {"method": "GET", "path": path,
                "token": xv["consume_token"]}
        results[label] = call_step(base, step)
    err = compare_response_pair(results["old-consumes-new"],
                                results["new-consumes-old"], errs)
    if err:
        errs.append("xverify consume: " + err)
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
            if "xverify" in case:
                errs = run_xverify(case)
            else:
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
