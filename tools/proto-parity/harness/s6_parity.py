"""S6 登录面对拍驱动。

逐例：重置夹具（令牌/设备/登录日志/防共享事件/配置行回到种子
基线 + 用例 setup）→ 同一请求序分别打 old（Python harness）与
new（Go cmd/proto）→ 比对：

- 响应：状态码 + Content-Type + Retry-After（±2s 容差）+ 体
  （JSON 深比 / 非 JSON 字节比）；
- 签发断言：AccessToken 为 40 位小写 hex、SessionInfo.Id ==
  sha256(明文)[:16]、库内 token 列只存 64 位 SHA256 hex；
- 五面终态：emby_api_tokens / user_devices / login_logs /
  web_users.is_active / share_guard_events 的规范化快照深比。

xverify 用例：步骤带 base 字段交替打两边，登录步捕获的
AccessToken 以 {TOKEN} 占位注入后续步骤（旧签→新验 / 新签→旧验）。

进程内状态（限流/锁定）无法靠 DB 重置隔离：用例一律带独立
X-Forwarded-For（夹具对端 127.0.0.1 恒可信，client_ip 取 XFF
首项），桶按 (IP, 用户名) 天然隔离；F/G 轮另起服务进程。

环境：OLD / NEW（基地址）、DATABASE_URL（psycopg2 形态）、
CEDAR_REF、SECRET_KEY（与两边服务一致，供 JWT 互验签发）。
"""
import hashlib
import http.client
import json
import os
import re
import sys
import urllib.parse

import psycopg2

OLD = os.environ.get("OLD", "http://127.0.0.1:18091")
NEW = os.environ.get("NEW", "http://127.0.0.1:18083")
DB_URL = os.environ["DATABASE_URL"].replace("postgresql+psycopg2://", "postgresql://")

SEEDED_TOKENS = ["s6-token-valid", "s6-token-expired", "s6-token-revoked", "s6-token-bob"]
HEX40 = re.compile(r"^[0-9a-f]{40}$")
HEX64 = re.compile(r"^[0-9a-f]{64}$")


def db_conn():
    conn = psycopg2.connect(DB_URL)
    conn.autocommit = True
    return conn


def reset_fixture(case):
    conn = db_conn()
    cur = conn.cursor()
    cur.execute("DELETE FROM emby_api_tokens")
    cur.execute("DELETE FROM user_devices")
    cur.execute("DELETE FROM login_logs")
    cur.execute("DELETE FROM share_guard_events")
    cur.execute("DELETE FROM system_configs")
    cur.execute("UPDATE web_users SET is_active = (id <> 14)")
    # 种子令牌回填（与 s6_seed.add_token 同口径）。
    seeded = [
        ("s6-token-valid", 11, False, None),
        ("s6-token-expired", 11, False, "now() - interval '1 hour'"),
        ("s6-token-revoked", 11, True, None),
        ("s6-token-bob", 12, False, None),
    ]
    for plain, uid, revoked, expires in seeded:
        digest = hashlib.sha256(plain.encode()).hexdigest()
        if expires:
            cur.execute(
                "INSERT INTO emby_api_tokens (token, user_id, device_id, app_name,"
                " app_version, is_revoked, expires_at) VALUES (%s,%s,'proto-parity',"
                "'Parity','1.0',%s," + expires + ")",
                (digest, uid, revoked))
        else:
            cur.execute(
                "INSERT INTO emby_api_tokens (token, user_id, device_id, app_name,"
                " app_version, is_revoked, expires_at) VALUES (%s,%s,'proto-parity',"
                "'Parity','1.0',%s,NULL)",
                (digest, uid, revoked))
    for key, value in (case.get("config") or {}).items():
        cur.execute("INSERT INTO system_configs (key, value) VALUES (%s, %s)", (key, value))
    for dev in case.get("devices") or []:
        cur.execute(
            "INSERT INTO user_devices (user_id, device_id, name, client, app_version,"
            " ip, first_seen_at, last_seen_at, is_blocked) VALUES (%s,%s,%s,%s,%s,%s,"
            " now() - interval '40 days', %s, %s)",
            (dev["user_id"], dev["device_id"], dev.get("name", "dev"),
             dev.get("client", "Parity"), dev.get("app_version", "1.0"),
             dev.get("ip", ""), dev.get("last_seen_sql", "now()"),
             dev.get("is_blocked", False)))
    conn.close()


def snapshot():
    conn = db_conn()
    cur = conn.cursor()
    faces = {}
    cur.execute("SELECT user_id, device_id, app_name, app_version, last_ip,"
                " is_revoked, expires_at IS NOT NULL, token FROM emby_api_tokens")
    tokens = []
    for uid, dev, app, ver, ip, revoked, has_exp, token in cur.fetchall():
        assert HEX64.match(token), f"token column is not sha256 hex: {token!r}"
        tokens.append([uid, dev, app, ver, ip, revoked, has_exp, "<HASH64>"])
    faces["tokens"] = sorted(tokens)
    cur.execute("SELECT user_id, device_id, name, client, app_version, ip, is_blocked"
                " FROM user_devices")
    faces["devices"] = sorted([list(r) for r in cur.fetchall()])
    cur.execute("SELECT user_id, username, ip, user_agent, success, reason, detail,"
                " region FROM login_logs ORDER BY id")
    faces["login_logs"] = [list(r) for r in cur.fetchall()]
    cur.execute("SELECT id, is_active FROM web_users ORDER BY id")
    faces["users"] = [list(r) for r in cur.fetchall()]
    cur.execute("SELECT user_id, kind FROM share_guard_events ORDER BY id")
    faces["share_events"] = [list(r) for r in cur.fetchall()]
    conn.close()
    return faces


_jwt_cache = {}


def mint_jwt(user_id):
    """用 cedar 自身 security.create_access_token 签 JWT（驱动进程
    须与两边服务同 SECRET_KEY），供 JWT 接触点用例。"""
    if user_id not in _jwt_cache:
        sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))
        from backend.security import create_access_token
        _jwt_cache[user_id] = create_access_token(user_id)
    return _jwt_cache[user_id]


def substitute(value, captured):
    for name, token in captured.items():
        value = value.replace("{" + name + "}", token)
    value = re.sub(r"\{JWT:(\d+)\}", lambda m: mint_jwt(int(m.group(1))), value)
    return value


def call(base, step, captured):
    parts = urllib.parse.urlsplit(base)
    conn = http.client.HTTPConnection(parts.hostname, parts.port, timeout=30)
    headers = {}
    for k, v in (step.get("headers") or {}).items():
        headers[k] = substitute(v, captured)
    body = None
    if "body_raw" in step:
        # latin-1 直映字节：用例里以 \uXXXX 写控制/高位字节，
        # 保证非法 UTF-8 等原始字节形状可精确构造。
        body = step["body_raw"].encode("latin-1")
    elif "body" in step:
        body = json.dumps(step["body"]).encode("utf-8")
        headers.setdefault("Content-Type", "application/json")
    if step.get("content_type"):
        headers["Content-Type"] = step["content_type"]
    conn.request(step.get("method", "POST"), substitute(step["path"], captured),
                 body=body, headers=headers)
    resp = conn.getresponse()
    data = resp.read()
    out = {
        "status": resp.status,
        "content_type": resp.getheader("Content-Type"),
        "retry_after": resp.getheader("Retry-After"),
        "body": data,
    }
    conn.close()
    return out


def normalize_body(raw, errors, side):
    """JSON 体归一：签发断言后把 AccessToken / SessionInfo.Id /
    LastActivityDate 换成占位符；非 JSON 原样返回字节串标记。"""
    try:
        value = json.loads(raw.decode("utf-8"))
    except Exception:
        return ("bytes", raw)
    if isinstance(value, dict) and "AccessToken" in value:
        token = value["AccessToken"]
        if not (isinstance(token, str) and HEX40.match(token)):
            errors.append(f"{side}: AccessToken not 40hex: {token!r}")
        else:
            digest = hashlib.sha256(token.encode()).hexdigest()
            sid = (value.get("SessionInfo") or {}).get("Id")
            if sid != digest[:16]:
                errors.append(f"{side}: SessionInfo.Id {sid!r} != sha256(token)[:16] {digest[:16]!r}")
        value["AccessToken"] = "<TOKEN>"
        if isinstance(value.get("SessionInfo"), dict):
            value["SessionInfo"]["Id"] = "<SID>"
            value["SessionInfo"]["LastActivityDate"] = "<TS>"
    return ("json", value)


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
    if old["content_type"] != new["content_type"]:
        errors.append(f"{label}: content-type {old['content_type']!r} != {new['content_type']!r}")
    ora, nra = old["retry_after"], new["retry_after"]
    if (ora is None) != (nra is None):
        errors.append(f"{label}: Retry-After presence {ora!r} vs {nra!r}")
    elif ora is not None and abs(int(ora) - int(nra)) > 2:
        errors.append(f"{label}: Retry-After {ora} vs {nra} (>2s apart)")
    o = normalize_body(old["body"], errors, "old")
    n = normalize_body(new["body"], errors, "new")
    if o[0] != n[0]:
        errors.append(f"{label}: body kind {o[0]} != {n[0]}")
    elif o[0] == "bytes":
        if o[1] != n[1]:
            errors.append(f"{label}: body bytes differ: {o[1][:120]!r} vs {n[1][:120]!r}")
    else:
        d = deep_diff(o[1], n[1])
        if d:
            errors.append(f"{label}: body diff at {d}")


def run_case(case):
    errors = []
    if case.get("type") == "xverify":
        reset_fixture(case)
        captured = {}
        for i, step in enumerate(case["steps"]):
            base = OLD if step.get("base", "old") == "old" else NEW
            resp = call(base, step, captured)
            if step.get("capture"):
                try:
                    payload = json.loads(resp["body"].decode("utf-8"))
                except Exception:
                    payload = {}
                if isinstance(payload, dict) and payload.get("AccessToken"):
                    captured[step["capture"]] = payload["AccessToken"]
            want = step.get("want_status")
            if want is not None and resp["status"] != want:
                errors.append(f"step{i}: status {resp['status']} != want {want}")
        return errors

    sides = {}
    for side, base in (("old", OLD), ("new", NEW)):
        reset_fixture(case)
        captured = {}
        resps = []
        for step in case["steps"]:
            resp = call(base, step, captured)
            resps.append(resp)
            if step.get("capture"):
                try:
                    payload = json.loads(resp["body"].decode("utf-8"))
                except Exception:
                    payload = {}
                if isinstance(payload, dict) and payload.get("AccessToken"):
                    captured[step["capture"]] = payload["AccessToken"]
        sides[side] = (resps, snapshot())
    old_resps, old_snap = sides["old"]
    new_resps, new_snap = sides["new"]
    for i, (o, n) in enumerate(zip(old_resps, new_resps)):
        compare_response(o, n, errors, f"step{i}")
    if case.get("snap", True):
        d = deep_diff(old_snap, new_snap, "snap")
        if d:
            errors.append(f"final-state diff at {d}")
    return errors


def main():
    files = sys.argv[1:]
    only = os.environ.get("S6_ONLY", "")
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
