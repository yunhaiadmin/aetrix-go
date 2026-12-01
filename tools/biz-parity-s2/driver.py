#!/usr/bin/env python3
"""S2 对拍 driver：同一用例序列双跑（Python harness / Go biz），
记录 {name, status, body, derived}，body 经 scrub 归一化后由
compare.py 深比；末尾附终态 DB 快照。

用法：driver.py --base http://127.0.0.1:18101 \
  --peer http://127.0.0.1:18102 --db postgresql://.../db \
  --out result.json
"""
import argparse
import asyncio
import base64
import hashlib
import hmac as hmac_mod
import json
import os
import re
import sys
import time
from datetime import datetime, timedelta, timezone

import httpx
import psycopg2
import pyotp
from jose import jwt as jose_jwt

SECRET = "biz-parity-secret"
JWT_RE = re.compile(r"eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+")
HEX64_RE = re.compile(r"^[0-9a-f]{64}$")
ISO_RE = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?$")
PAK_RE = re.compile(r"pak_[A-Za-z0-9_-]+")

cases = []


def b64u(b: bytes) -> str:
    return base64.urlsafe_b64encode(b).rstrip(b"=").decode()


def b64u_dec(s: str) -> bytes:
    return base64.urlsafe_b64decode(s + "=" * (-len(s) % 4))


def scrub(v, key=None):
    if key == "elapsed_seconds" and isinstance(v, (int, float)) \
            and not isinstance(v, bool):
        return "<elapsed>"
    if isinstance(v, str):
        if key in ("secret", "challenge", "challenge_token"):
            return "<scrubbed>"
        if key == "code" and re.fullmatch(r"\d{6}", v):
            return "<code6>"
        if key in ("public_id", "key_id"):
            return "<scrubbed>"
        if key in ("timestamp", "ts"):
            return "<ts>"
        if key == "elapsed_seconds" and isinstance(v, (int, float)):
            return "<elapsed>"
        s = JWT_RE.sub("<jwt>", v)
        s = PAK_RE.sub("<pak>", s)
        s = re.sub(r"(key=)[A-Za-z0-9_-]+", r"\1<key>", s)
        s = re.sub(r"(#magic=)[A-Za-z0-9_-]+", r"\1<code>", s)
        s = re.sub(r"(secret=)[A-Z2-7]+", r"\1<secret>", s)
        if HEX64_RE.match(s):
            return "<hex64>"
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
    # 调试开关：DRIVER_DEBUG_OUT 指向文件时每条用例增量落盘，
    # driver 中途崩溃也能看到已跑用例的两侧原始结果。
    dbg = os.environ.get("DRIVER_DEBUG_OUT")
    if dbg:
        with open(dbg, "w") as f:
            json.dump({"cases": cases}, f, ensure_ascii=False, default=str)


class Ctx:
    def __init__(self, base, peer, dburl):
        self.base = base
        self.peer = peer
        self.http = httpx.Client(base_url=base, timeout=15,
                                 follow_redirects=False)
        self.db = psycopg2.connect(dburl)
        self.db.autocommit = True
        self.tokens = {}

    def sql(self, q, args=()):
        with self.db.cursor() as cur:
            cur.execute(q, args)
            if cur.description:
                return cur.fetchall()
        return []

    def req(self, method, path, token=None, ip=None, headers=None,
            **kw):
        h = dict(headers or {})
        if token:
            h["Authorization"] = "Bearer " + token
        if ip:
            h["X-Forwarded-For"] = ip
        r = self.http.request(method, path, headers=h, **kw)
        try:
            body = r.json()
        except Exception:
            body = r.text
        return r.status_code, body, r

    def login(self, username, password, ip, **extra):
        payload = {"username": username, "password": password}
        payload.update(extra)
        st, body, _ = self.req("POST", "/api/user/auth/login",
                               json=payload, ip=ip)
        return st, body

    def must_login_admin(self, username, password, ip):
        st, body, _ = self.req("POST", "/api/admin/auth/login",
                               json={"username": username,
                                     "password": password}, ip=ip)
        assert st == 200, (username, st, body)
        return body

    def must_login(self, username, password, ip, **extra):
        st, body = self.login(username, password, ip, **extra)
        assert st == 200, (username, st, body)
        return body


def jwt_derived(token):
    payload = jose_jwt.get_unverified_claims(token)
    # 现行 Python/Go 签发均不带 iat（_create_token 只写 exp/type/
    # jti），ttl 无法精确派生；用 300 秒粗桶表达剩余寿命量级，
    # 吸收两侧 driver 运行的秒级时差，仍能抓 TTL 常量级错误。
    import time as _time
    ttl_bucket = round((int(payload["exp"]) - int(_time.time())) / 300)
    return {
        "keys": sorted(payload.keys()),
        "sub": payload.get("sub"),
        "type": payload.get("type"),
        "tv": payload.get("tv"),
        "has_fid": bool(payload.get("fid")),
        "has_jti": bool(payload.get("jti")),
        "ttl_bucket": ttl_bucket,
    }


def auth_body_derived(body):
    return {
        "user_keys": sorted(body["user"].keys()),
        "access": jwt_derived(body["access_token"]),
        "refresh": jwt_derived(body["refresh_token"]),
        "expires_in": body.get("expires_in"),
        "token_type": body.get("token_type"),
    }


def snapshot(c):
    """终态 DB 快照（归一化由 scrub + 本函数列裁剪完成）。"""
    out = {}

    def q(name, query, args=()):
        out[name] = [list(r) for r in c.sql(query, args)]

    q("users", "SELECT id, username, is_active, is_staff, admin_role, "
               "token_version, parent_user_id, telegram_id IS NOT NULL "
               "FROM web_users ORDER BY id")
    q("revoked_jti", "SELECT reason, count(*) FROM revoked_jwt "
                     "GROUP BY reason ORDER BY reason")
    q("revoked_fam", "SELECT reason, count(*) FROM revoked_token_families "
                     "GROUP BY reason ORDER BY reason")
    q("web_sessions", "SELECT user_id, count(*) FROM user_web_sessions "
                      "GROUP BY user_id ORDER BY user_id")
    q("login_logs", "SELECT user_id, username, success, reason "
                    "FROM login_logs ORDER BY id")
    q("admin_logs", "SELECT admin_user_id, action, target_type "
                    "FROM admin_logs ORDER BY id")
    q("magic_links", "SELECT admin_user_id, is_active, "
                     "last_used_at IS NOT NULL FROM admin_magic_links "
                     "ORDER BY id")
    q("magic_codes", "SELECT admin_user_id, used_at IS NOT NULL "
                     "FROM admin_magic_exchange_codes ORDER BY id")
    q("totp_rows", "SELECT user_id, enabled FROM user_totp ORDER BY id")
    q("passkeys", "SELECT user_id, sign_count FROM user_passkeys "
                  "ORDER BY id")
    q("platform_keys", "SELECT user_id, name, is_active "
                       "FROM user_platform_api_keys ORDER BY id")
    q("devices", "SELECT user_id, device_id, is_blocked "
                 "FROM user_devices ORDER BY id")
    q("email_codes", "SELECT user_id, purpose, used_at IS NOT NULL "
                     "FROM email_verification_codes ORDER BY id")
    q("reset_tokens", "SELECT user_id, used_at IS NOT NULL "
                      "FROM password_reset_tokens ORDER BY id")
    q("tg_codes", "SELECT user_id, used_at IS NOT NULL "
                  "FROM tg_bind_codes ORDER BY id")
    q("emby_tokens", "SELECT user_id, is_revoked FROM emby_api_tokens "
                     "ORDER BY id")
    q("lockout_cfg", "SELECT key, value FROM system_configs "
                     "WHERE key LIKE 'login_lockout%%' ORDER BY key")
    return out


def run_ws_cases(c, args):
    import threading
    from websockets.sync.client import connect as ws_connect

    base = args.base
    ws_base = base.replace("http://", "ws://")
    results = {}

    def recv_until(sock, want_type, timeout=6):
        got = []
        end = time.time() + timeout
        while time.time() < end:
            try:
                raw = sock.recv(timeout=max(0.1, end - time.time()))
            except TimeoutError:
                break
            msg = json.loads(raw)
            got.append(msg)
            if msg.get("type") == want_type:
                return msg, got
        return None, got

    # 鉴权失败：坏 token / 身份不符
    for name, url in (
            ("ws_bad_token", f"{ws_base}/ws/2?token=bogus"),
            ("ws_wrong_user",
             f"{ws_base}/ws/7?token={c.tokens['alice']}")):
        try:
            with ws_connect(url, open_timeout=5) as _:
                results[name] = {"status": 101, "body": {}}
        except Exception as exc:
            code = getattr(getattr(exc, "response", None),
                           "status_code", None)
            results[name] = {"status": code or 0, "body": {}}

    host = ws_connect(f"{ws_base}/ws/2?token={c.tokens['alice']}",
                      open_timeout=5)
    msg, _ = recv_until(host, "connection.connected")
    results["ws_connected"] = {"status": 200, "body": msg}
    host.send(json.dumps({"action": "ping"}))
    msg, _ = recv_until(host, "pong")
    results["ws_ping"] = {"status": 200, "body": msg}
    host.send(json.dumps({"action": "subscribe",
                          "channels": ["news"]}))
    msg, _ = recv_until(host, "subscription.success")
    results["ws_subscribe"] = {"status": 200, "body": msg}

    host.send(json.dumps({"action": "wt.create",
                          "item_id": "itemmovie1"}))
    created, _ = recv_until(host, "wt.created")
    results["wt_create"] = {"status": 200, "body": created}
    room_code = created["code"] if created else ""

    member = ws_connect(f"{ws_base}/ws/7?token={c.tokens['parent']}",
                        open_timeout=5)
    recv_until(member, "connection.connected")
    member.send(json.dumps({"action": "wt.join", "code": room_code}))
    joined, _ = recv_until(member, "wt.joined")
    results["wt_join"] = {"status": 200, "body": joined}
    msg, _ = recv_until(host, "wt.member_joined")
    results["wt_member_joined_seen"] = {"status": 200, "body": msg}

    # 成员控制信号 → 服务端拒绝（not_host），房主收不到事件
    member.send(json.dumps({"action": "wt.event", "event": "play",
                            "position": 3}))
    msg, _ = recv_until(member, "wt.error")
    results["wt_member_event_rejected"] = {"status": 200, "body": msg}

    # 房主控制信号 → 成员收到 wt.event（只控制面字段）
    host.send(json.dumps({"action": "wt.event", "event": "play",
                          "position": 12}))
    msg, _ = recv_until(member, "wt.event")
    results["wt_host_event"] = {"status": 200, "body": msg}

    # 通知端点 → 在线用户收到推送
    st, body, _ = c.req("POST", "/api/notifications/send",
                        token=c.tokens["admin"], ip="10.1.20.1",
                        json={"user_id": 2, "title": "标题",
                              "message": "内容",
                              "notification_type": "system.announcement",
                              "data": {"k": 1}})
    results["notify_send"] = {"status": st, "body": body}
    msg, _ = recv_until(host, "system.announcement")
    results["notify_received"] = {"status": 200, "body": msg}
    st, body, _ = c.req("GET", "/api/notifications/online-users",
                        token=c.tokens["admin"], ip="10.1.20.2")
    if isinstance(body, dict):
        body = {"count": body.get("count"),
                "users": sorted(body.get("users", []))}
    results["notify_online"] = {"status": st, "body": body}

    # 房主解散
    host.send(json.dumps({"action": "wt.dissolve"}))
    msg_h, _ = recv_until(host, "wt.ended")
    msg_m, _ = recv_until(member, "wt.ended")
    results["wt_dissolved"] = {"status": 200,
                               "body": {"host": msg_h, "member": msg_m}}
    host.close()
    member.close()

    for name, r in results.items():
        body = r["body"]
        if room_code:
            body = json.loads(json.dumps(body).replace(
                room_code, "<code>"))
        rec(name, r["status"], body)



def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True)
    ap.add_argument("--peer", default="")
    ap.add_argument("--db", required=True)
    ap.add_argument("--out", required=True)
    args = ap.parse_args()
    c = Ctx(args.base, args.peer, args.db)

    IP = "10.1.0.1"
    # ---------- 注册 ----------
    st, body, _ = c.req("GET", "/api/user/auth/register-config", ip=IP)
    rec("register_config", st, body)

    st, body, _ = c.req("POST", "/api/user/auth/register", ip="10.1.1.1",
                        json={"username": "reguser1",
                              "password": "reg-pass-123",
                              "email": "reg1@example.com"})
    rec("register_ok", st, body,
        auth_body_derived(body) if st == 201 else {})
    if st == 201:
        c.tokens["reguser1"] = body["access_token"]

    st, body, _ = c.req("POST", "/api/user/auth/register", ip="10.1.1.2",
                        json={"username": "ALICE",
                              "password": "reg-pass-123"})
    rec("register_dup_ci", st, body)

    st, body, _ = c.req("POST", "/api/user/auth/register", ip="10.1.1.3",
                        json={"username": "bad name!",
                              "password": "reg-pass-123"})
    rec("register_bad_username", st, body)

    st, body, _ = c.req("POST", "/api/user/auth/register", ip="10.1.1.4",
                        json={"username": "shorty", "password": "123"})
    rec("register_short_password", st, body)

    c.sql("UPDATE system_configs SET value='closed' WHERE key='registration_mode'")
    c.sql("INSERT INTO system_configs (key, value, description, updated_at) "
          "SELECT 'registration_mode','closed','fixture',now() "
          "WHERE NOT EXISTS (SELECT 1 FROM system_configs WHERE key='registration_mode')")
    st, body, _ = c.req("POST", "/api/user/auth/register", ip="10.1.1.5",
                        json={"username": "lateuser",
                              "password": "reg-pass-123"})
    rec("register_closed", st, body)
    c.sql("DELETE FROM system_configs WHERE key='registration_mode'")

    # ---------- 登录 / JWT ----------
    st, body = c.login("alice", "alice-pass-1", "10.1.2.1")
    rec("login_ok", st, body, auth_body_derived(body) if st == 200 else {})
    alice = body["access_token"]
    alice_refresh = body["refresh_token"]
    c.tokens["alice"] = alice

    # 跨侧互认：本侧签发的 token 拿去 peer 验（run.sh 双向各跑一次）
    if args.peer:
        with httpx.Client(base_url=args.peer, timeout=15) as pc:
            r = pc.get("/api/user/auth/me",
                       headers={"Authorization": "Bearer " + alice})
            rec("jwt_cross_side_me", r.status_code, r.json())

    st, body = c.login("alice", "wrong-password", "10.1.2.2")
    rec("login_bad_password", st, body)
    st, body = c.login("ghostuser", "whatever-123", "10.1.2.3")
    rec("login_no_user", st, body)
    st, body = c.login("dave", "dave-pass-12", "10.1.2.4")
    rec("login_disabled", st, body)

    st, body, _ = c.req("GET", "/api/user/auth/me", token=alice, ip=IP)
    rec("me_ok", st, body)
    st, body, _ = c.req("GET", "/api/user/auth/me", ip=IP)
    rec("me_no_token", st, body)

    now = int(time.time())
    bad_sig = jose_jwt.encode(
        {"sub": "2", "type": "access", "tv": 0,
         "exp": now + 600, "iat": now},
        "wrong-secret", algorithm="HS256")
    st, body, _ = c.req("GET", "/api/user/auth/me", token=bad_sig, ip=IP)
    rec("me_bad_signature", st, body)
    expired = jose_jwt.encode(
        {"sub": "2", "type": "access", "tv": 0,
         "exp": now - 10, "iat": now - 7200},
        SECRET, algorithm="HS256")
    st, body, _ = c.req("GET", "/api/user/auth/me", token=expired, ip=IP)
    rec("me_expired", st, body)
    st, body, _ = c.req("GET", "/api/user/auth/me",
                        token=alice_refresh, ip=IP)
    rec("me_refresh_as_access", st, body)

    # ---------- refresh 轮换 / 复用 ----------
    st, body, _ = c.req("POST", "/api/user/auth/refresh", ip="10.1.3.1",
                        json={"refresh_token": alice_refresh})
    rec("refresh_ok", st, body,
        auth_body_derived(body) if st == 200 else {})
    refresh2 = body["refresh_token"]
    # 窗内复用旧 refresh（刚轮换）→ 应放行
    st, body, _ = c.req("POST", "/api/user/auth/refresh", ip="10.1.3.2",
                        json={"refresh_token": alice_refresh})
    rec("refresh_grace_reuse", st, body,
        {"ok": st == 200})
    refresh3 = body["refresh_token"] if st == 200 else refresh2
    # 把 refresh2 的吊销行调老 → 再用 refresh2 触发窗外复用检测
    c.sql("UPDATE revoked_jwt SET revoked_at = now() - interval '200 seconds' "
          "WHERE reason='refresh_rotation'")
    st, body, _ = c.req("POST", "/api/user/auth/refresh", ip="10.1.3.3",
                        json={"refresh_token": refresh2})
    rec("refresh_reuse_detected", st, body)
    # 家族已吊销：最新 refresh 也应失效
    st, body, _ = c.req("POST", "/api/user/auth/refresh", ip="10.1.3.4",
                        json={"refresh_token": refresh3})
    rec("refresh_family_revoked", st, body)

    # 重新登录拿干净会话（登出格用）
    body = c.must_login("alice", "alice-pass-1", "10.1.3.5")
    alice2, alice2_refresh = body["access_token"], body["refresh_token"]
    rows = c.sql("SELECT count(*) FROM user_web_sessions WHERE user_id=2")
    rec("web_session_row_present", 200, {"count": rows[0][0]})
    st, body, _ = c.req("POST", "/api/user/auth/logout",
                        token=alice2, ip="10.1.3.6")
    rec("logout", st, body)
    st, body, _ = c.req("GET", "/api/user/auth/me", token=alice2, ip=IP)
    rec("me_after_logout", st, body)
    rows = c.sql("SELECT count(*) FROM user_web_sessions WHERE user_id=2")
    rec("web_session_row_cleared", 200, {"count": rows[0][0]})

    # ---------- 登录历史 ----------
    body = c.must_login("alice", "alice-pass-1", "10.1.4.1")
    alice = body["access_token"]
    c.tokens["alice"] = alice
    st, body, _ = c.req("GET", "/api/user/auth/login-history",
                        token=alice, ip=IP)
    items = body.get("items", []) if isinstance(body, dict) else []
    rec("login_history", st, {
        "total": body.get("total") if isinstance(body, dict) else None,
        "first_keys": sorted(items[0].keys()) if items else [],
        "reasons": [i.get("reason") for i in items[:3]],
    })

    # ---------- 改密（bob 无邮箱 → password_only） ----------
    body = c.must_login("bob", "bob-pass-123", "10.1.5.1")
    bob = body["access_token"]
    st, body2, _ = c.req("POST", "/api/user/auth/change-password",
                         token=bob, ip="10.1.5.2",
                         json={"old_password": "wrong-old",
                               "new_password": "bob-new-pass1"})
    rec("change_pw_wrong_old", st, body2)
    st, body2, _ = c.req("POST", "/api/user/auth/change-password",
                         token=bob, ip="10.1.5.3",
                         json={"old_password": "bob-pass-123",
                               "new_password": "bob-pass-123"})
    rec("change_pw_same", st, body2)
    st, body2, _ = c.req("POST", "/api/user/auth/change-password",
                         token=bob, ip="10.1.5.4",
                         json={"old_password": "bob-pass-123",
                               "new_password": "bob-new-pass1"})
    rec("change_pw_ok", st, body2)
    st, body2, _ = c.req("GET", "/api/user/auth/me", token=bob, ip=IP)
    rec("me_after_change_pw", st, body2)
    st, body2 = c.login("bob", "bob-pass-123", "10.1.5.5")
    rec("login_old_pw_after_change", st, body2)
    body = c.must_login("bob", "bob-new-pass1", "10.1.5.6")
    bob = body["access_token"]
    rows = c.sql("SELECT is_revoked FROM emby_api_tokens WHERE user_id=3")
    rec("emby_token_revoked_after_pw", 200, {"revoked": rows[0][0]})

    st, body2, _ = c.req("POST", "/api/user/auth/change-password/send-code",
                         token=bob, ip="10.1.5.7")
    rec("change_pw_send_code_no_email", st, body2)
    st, body2, _ = c.req("POST", "/api/user/auth/change-password/send-code",
                         token=alice, ip="10.1.5.8")
    rec("change_pw_send_code_no_channel", st, body2)

    # ---------- 找回密码 ----------
    st, body2, _ = c.req("POST", "/api/auth/password-reset/request",
                         ip="10.1.6.1", json={"identifier": "alice"})
    rec("reset_request_existing", st, body2)
    st, body2, _ = c.req("POST", "/api/auth/password-reset/request",
                         ip="10.1.6.2", json={"identifier": "ghostuser"})
    rec("reset_request_ghost", st, body2)
    # 已知令牌直插（sha256 落库）→ confirm
    raw_token = "fixture-reset-token-abcdef"
    th = hashlib.sha256(raw_token.encode()).hexdigest()
    c.sql("DELETE FROM password_reset_tokens WHERE user_id=2")
    c.sql("INSERT INTO password_reset_tokens (user_id, token_hash, "
          "created_at, expires_at, used_at, request_ip) VALUES "
          "(2, %s, now(), now() + interval '30 minutes', NULL, '10.1.6.3')",
          (th,))
    st, body2, _ = c.req("POST", "/api/auth/password-reset/confirm",
                         ip="10.1.6.4",
                         json={"token": raw_token,
                               "new_password": "alice-new-pass1"})
    rec("reset_confirm_ok", st, body2)
    st, body2, _ = c.req("POST", "/api/auth/password-reset/confirm",
                         ip="10.1.6.5",
                         json={"token": raw_token,
                               "new_password": "alice-new-pass2"})
    rec("reset_confirm_reuse", st, body2)
    st, body2, _ = c.req("POST", "/api/auth/password-reset/confirm",
                         ip="10.1.6.6",
                         json={"token": "bogus-token",
                               "new_password": "alice-new-pass2"})
    rec("reset_confirm_bogus", st, body2)
    body = c.must_login("alice", "alice-new-pass1", "10.1.6.7")
    alice = body["access_token"]
    c.tokens["alice"] = alice

    # ---------- 登录因子 / TOTP 登录 ----------
    st, body2, _ = c.req("GET", "/api/user/auth/login-factors",
                         params={"username": "alice"}, ip=IP)
    rec("login_factors_alice", st, body2)
    st, body2, _ = c.req("GET", "/api/user/auth/login-factors",
                         params={"username": "totpuser"}, ip=IP)
    rec("login_factors_totpuser", st, body2)
    st, body2, _ = c.req("GET", "/api/user/auth/login-factors",
                         params={"username": "ghostuser"}, ip=IP)
    rec("login_factors_ghost", st, body2)

    st, body2 = c.login("totpuser", "totp-pass-12", "10.1.7.1")
    rec("totp_login_no_code", st, body2)
    st, body2 = c.login("totpuser", "totp-pass-12", "10.1.7.2",
                        totp_code="000000")
    rec("totp_login_wrong_code", st, body2)
    code = pyotp.TOTP("JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP").now()
    st, body2 = c.login("totpuser", "totp-pass-12", "10.1.7.3",
                        totp_code=code)
    rec("totp_login_ok", st, body2,
        auth_body_derived(body2) if st == 200 else {})

    # ---------- 管理端登录 ----------
    st, body2, _ = c.req("POST", "/api/admin/auth/login", ip="10.1.8.1",
                         json={"username": "admin1",
                               "password": "admin-pass-1"})
    rec("admin_login_ok", st, body2, {
        "keys": sorted(body2.keys()),
        "user": body2.get("user"),
        "access": jwt_derived(body2["access_token"]),
    } if st == 200 else {})
    admin = body2["access_token"]
    c.tokens["admin"] = admin
    st, body2, _ = c.req("POST", "/api/admin/auth/login", ip="10.1.8.2",
                         json={"username": "admin1",
                               "password": "wrong"})
    rec("admin_login_bad_pw", st, body2)
    st, body2, _ = c.req("POST", "/api/admin/auth/login", ip="10.1.8.3",
                         json={"username": "alice",
                               "password": "alice-new-pass1"})
    rec("admin_login_not_staff", st, body2)
    st, body2, _ = c.req("GET", "/api/admin/auth/me", token=admin, ip=IP)
    rec("admin_me", st, body2)

    body = c.must_login_admin("carol", "carol-pass-1", "10.1.8.4")
    carol_admin = body["access_token"]
    st, body2, _ = c.req("POST", "/api/admin/auth/change-password",
                         token=carol_admin, ip="10.1.8.5",
                         json={"old_password": "carol-pass-1",
                               "new_password": "carol-new-pass1"})
    rec("admin_change_pw", st, body2)
    st, body2, _ = c.req("GET", "/api/admin/auth/me",
                         token=carol_admin, ip=IP)
    rec("admin_me_after_pw_change", st, body2)

    body = c.must_login_admin("vera", "vera-pass-12", "10.1.8.6")
    vera_admin, vera_refresh = body["access_token"], body["refresh_token"]
    st, body2, _ = c.req("POST", "/api/admin/auth/logout",
                         token=vera_admin, ip="10.1.8.7",
                         json={"refresh_token": vera_refresh})
    rec("admin_logout", st, body2)
    st, body2, _ = c.req("GET", "/api/admin/auth/me",
                         token=vera_admin, ip=IP)
    rec("admin_me_after_logout", st, body2)

    # ---------- admins CRUD / 角色门 ----------
    st, body2, _ = c.req("GET", "/api/admin/admins", token=admin, ip=IP)
    rec("admins_list", st, body2)
    st, body2, _ = c.req("POST", "/api/admin/admins", token=admin,
                         ip="10.1.9.1",
                         json={"username": "bob", "role": "operator"})
    rec("admins_create", st, body2)
    st, body2, _ = c.req("POST", "/api/admin/admins", token=admin,
                         ip="10.1.9.2",
                         json={"username": "bob", "role": "operator"})
    rec("admins_create_dup", st, body2)
    st, body2, _ = c.req("POST", "/api/admin/admins", token=admin,
                         ip="10.1.9.3",
                         json={"username": "lonely", "role": "bogus"})
    rec("admins_create_bad_role", st, body2)
    body = c.must_login_admin("vera", "vera-pass-12", "10.1.9.4")
    vera_admin = body["access_token"]
    st, body2, _ = c.req("POST", "/api/admin/admins", token=vera_admin,
                         ip="10.1.9.5",
                         json={"username": "lonely", "role": "viewer"})
    rec("admins_create_by_viewer", st, body2)
    body = c.must_login_admin("carol", "carol-new-pass1", "10.1.9.6")
    carol_admin = body["access_token"]
    st, body2, _ = c.req("POST", "/api/admin/admins", token=carol_admin,
                         ip="10.1.9.7",
                         json={"username": "lonely", "role": "viewer"})
    rec("admins_create_by_operator", st, body2)
    st, body2, _ = c.req("PATCH", "/api/admin/admins/3", token=admin,
                         ip="10.1.9.8", json={"role": "viewer"})
    rec("admins_update_role", st, body2)
    st, body2, _ = c.req("PATCH", "/api/admin/admins/1", token=admin,
                         ip="10.1.9.9", json={"role": "viewer"})
    rec("admins_update_self", st, body2)
    st, body2, _ = c.req("DELETE", "/api/admin/admins/3", token=admin,
                         ip="10.1.9.10")
    rec("admins_delete", st, body2)

    # ---------- 登录锁定配置 ----------
    st, body2, _ = c.req("GET", "/api/admin/login-lockout/config",
                         token=admin, ip=IP)
    rec("lockout_config_get", st, body2)
    st, body2, _ = c.req("PUT", "/api/admin/login-lockout/config",
                         token=admin, ip="10.1.10.1",
                         json={"enabled": True, "account_max_failures": 3,
                               "ip_max_failures": 30, "window_sec": 900,
                               "lock_sec": 900})
    rec("lockout_config_put", st, body2)
    st, body2, _ = c.req("PUT", "/api/admin/login-lockout/config",
                         token=admin, ip="10.1.10.2",
                         json={"enabled": True, "account_max_failures": 0,
                               "ip_max_failures": 30, "window_sec": 900,
                               "lock_sec": 900})
    rec("lockout_config_put_range", st, body2)

    # 锁定格：lockme 新账号 3 次错密后第 4 次（对密）应 429
    c.req("POST", "/api/user/auth/register", ip="10.1.10.3",
          json={"username": "lockme", "password": "lockme-pass-1"})
    for i in range(3):
        st, body2 = c.login("lockme", "bad-password", f"10.1.10.{10 + i}")
        rec(f"lockout_fail_{i + 1}", st, body2)
    st, body2 = c.login("lockme", "lockme-pass-1", "10.1.10.20")
    rec("lockout_locked", st, body2)
    # 配置复位
    st, body2, _ = c.req("PUT", "/api/admin/login-lockout/config",
                         token=admin, ip="10.1.10.21",
                         json={"enabled": True, "account_max_failures": 10,
                               "ip_max_failures": 30, "window_sec": 900,
                               "lock_sec": 900})
    rec("lockout_config_restore", st, body2)

    # IP 限流格：同 IP 9 个不同用户名错密，第 9 次 429
    for i in range(9):
        st, body2 = c.login(f"nosuch{i}", "bad-password", "10.1.11.1")
        rec(f"ip_limit_{i + 1}", st, body2)

    # ---------- 免登录链接 ----------
    st, body2, _ = c.req("GET", "/api/admin/auth/magic-link",
                         token=admin, ip=IP)
    rec("magic_link_status_none", st, body2)
    st, body2, _ = c.req("POST", "/api/admin/auth/magic-link/generate",
                         token=admin, ip="10.1.12.1")
    rec("magic_link_generate", st, body2)
    magic_url = body2.get("url", "") if isinstance(body2, dict) else ""
    magic_key = magic_url.split("key=")[-1] if "key=" in magic_url else ""
    st, body2, _ = c.req("GET", "/api/admin/auth/magic-link",
                         token=admin, ip=IP)
    rec("magic_link_status_active", st, body2)
    st, body2, r = c.req("GET", "/api/admin/magic-login",
                         params={"key": "bogus-key"}, ip="10.1.12.2")
    rec("magic_login_bad_key", st, body2)
    st, body2, r = c.req("GET", "/api/admin/magic-login",
                         params={"key": magic_key}, ip="10.1.12.3")
    rec("magic_login_ok", st,
        {"location": r.headers.get("location", "")})
    loc = r.headers.get("location", "")
    code = loc.split("#magic=")[-1] if "#magic=" in loc else ""
    st, body2, _ = c.req("POST", "/api/admin/auth/magic-exchange",
                         ip="10.1.12.4", json={"code": code})
    rec("magic_exchange_ok", st, body2, {
        "keys": sorted(body2.keys()),
        "user": body2.get("user"),
    } if st == 200 else {})
    st, body2, _ = c.req("POST", "/api/admin/auth/magic-exchange",
                         ip="10.1.12.5", json={"code": code})
    rec("magic_exchange_reuse", st, body2)
    st, body2, _ = c.req("POST", "/api/admin/auth/magic-link/disable",
                         token=admin, ip="10.1.12.6")
    rec("magic_link_disable", st, body2)
    st, body2, r = c.req("GET", "/api/admin/magic-login",
                         params={"key": magic_key}, ip="10.1.12.7")
    rec("magic_login_after_disable", st, body2)

    # ---------- 子账号 ----------
    body = c.must_login("parent", "parent-pass1", "10.1.13.1")
    parent = body["access_token"]
    c.tokens["parent"] = parent
    st, body2, _ = c.req("GET", "/api/user/sub-accounts",
                         token=parent, ip=IP)
    rec("subaccounts_get", st, body2)
    st, body2, _ = c.req("POST", "/api/user/sub-accounts",
                         token=parent, ip="10.1.13.2",
                         json={"username": "subtwo",
                               "password": "subtwo-pass1"})
    rec("subaccounts_create", st, body2)
    st, body2, _ = c.req("POST", "/api/user/sub-accounts",
                         token=parent, ip="10.1.13.3",
                         json={"username": "SUBKID",
                               "password": "subtwo-pass1"})
    rec("subaccounts_create_dup", st, body2)
    body = c.must_login("subkid", "subkid-pass1", "10.1.13.4")
    subkid = body["access_token"]
    st, body2, _ = c.req("POST", "/api/user/sub-accounts",
                         token=subkid, ip="10.1.13.5",
                         json={"username": "grandkid",
                               "password": "grand-pass-1"})
    rec("subaccounts_create_by_sub", st, body2)
    body = c.must_login("lonely", "lonely-pass1", "10.1.13.6")
    lonely = body["access_token"]
    st, body2, _ = c.req("POST", "/api/user/sub-accounts",
                         token=lonely, ip="10.1.13.7",
                         json={"username": "lonelykid",
                               "password": "lonely-pass1"})
    rec("subaccounts_create_no_sub", st, body2)
    rows = c.sql("SELECT id FROM web_users WHERE username='subtwo'")
    subtwo_id = rows[0][0]
    st, body2, _ = c.req("DELETE", f"/api/user/sub-accounts/{subtwo_id}",
                         token=parent, ip="10.1.13.8")
    rec("subaccounts_delete", st, body2)
    st, body2, _ = c.req("GET", "/__parity/sub-forbid",
                         params={"user_id": 8}, ip=IP)
    rec("sub_forbid_sub", st, body2)
    st, body2, _ = c.req("GET", "/__parity/sub-forbid",
                         params={"user_id": 7}, ip=IP)
    rec("sub_forbid_parent", st, body2)

    # ---------- TG 绑定 / 登录 ----------
    st, body2, _ = c.req("GET", "/api/user/telegram/status",
                         token=alice, ip=IP)
    rec("tg_status_alice", st, body2)
    st, body2, _ = c.req("POST", "/api/user/telegram/bind-code",
                         token=lonely, ip="10.1.14.1")
    rec("tg_bind_code", st, body2)
    st, body2, _ = c.req("POST", "/api/user/telegram/verify",
                         token=lonely, ip="10.1.14.2")
    rec("tg_verify_no_token", st, body2)
    c.sql("INSERT INTO system_configs (key, value, description, updated_at) "
          "VALUES ('tg_bot_poller_heartbeat', %s, 'fixture', now()) "
          "ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value",
          (datetime.now().isoformat(),))
    st, body2, _ = c.req("POST", "/api/user/telegram/verify",
                         token=lonely, ip="10.1.14.3")
    rec("tg_verify_poller_active", st, body2)
    c.sql("DELETE FROM system_configs WHERE key='tg_bot_poller_heartbeat'")
    st, body2, _ = c.req("GET", "/__parity/tg-login-token",
                         params={"user_id": 2}, ip=IP)
    tg_token = body2.get("token") if isinstance(body2, dict) else None
    rec("tg_login_token_issued", st, {"issued": bool(tg_token)})
    st, body2, _ = c.req("POST", "/api/user/auth/tg-login",
                         ip="10.1.14.5", json={"token": tg_token or "x"})
    rec("tg_login_ok", st, body2,
        auth_body_derived(body2) if st == 200 else {})
    st, body2, _ = c.req("POST", "/api/user/auth/tg-login",
                         ip="10.1.14.6", json={"token": tg_token or "x"})
    rec("tg_login_reuse", st, body2)
    st, body2, _ = c.req("DELETE", "/api/user/telegram/unbind",
                         token=alice, ip="10.1.14.4")
    rec("tg_unbind_alice", st, body2)
    st, body2, _ = c.req("GET", "/api/user/telegram/status",
                         token=alice, ip=IP)
    rec("tg_status_after_unbind", st, body2)

    # ---------- 设备 / 网络 / stream-ranges ----------
    body = c.must_login("alice", "alice-new-pass1", "10.1.15.1")
    alice = body["access_token"]
    c.tokens["alice"] = alice
    st, body2, _ = c.req("GET", "/api/user/emby/devices",
                         token=alice, ip=IP)
    rec("devices_list", st, body2)
    st, body2, _ = c.req("DELETE", "/api/user/emby/devices/dev-1",
                         token=alice, ip="10.1.15.2")
    rec("devices_delete", st, body2)
    st, body2, _ = c.req("DELETE", "/api/user/emby/devices/dev-1",
                         token=alice, ip="10.1.15.3")
    rec("devices_delete_again", st, body2)

    st, body2, _ = c.req("GET", "/api/user/network-info", token=alice,
                         headers={"Cf-Ipcountry": "SG",
                                  "X-Forwarded-For": "139.162.1.2"})
    rec("network_info_sg", st, body2)
    st, body2, _ = c.req("GET", "/api/user/network-info", token=alice,
                         ip="10.1.15.4")
    rec("network_info_plain", st, body2)

    exp = int(time.time()) + 600
    msg = f"2:itemmovie1:{exp}".encode()
    sign = hmac_mod.new(SECRET.encode(), msg,
                        hashlib.sha256).hexdigest()[:32]
    st, body2, _ = c.req("GET", "/api/user/emby/stream-ranges",
                         token=alice, ip=IP,
                         params={"item_id": "itemmovie1",
                                 "exp": exp, "sign": sign})
    rec("stream_ranges_ok", st, body2)
    st, body2, _ = c.req("GET", "/api/user/emby/stream-ranges",
                         token=alice, ip=IP,
                         params={"item_id": "itemmovie1",
                                 "exp": exp, "sign": "0" * 32})
    rec("stream_ranges_bad_sign", st, body2)

    # ---------- 起播状态 ----------
    for name, tok in (("alice", alice), ("parent", parent)):
        st, body2, _ = c.req("GET", "/api/play/items/itemmovie1/status",
                             token=tok, ip=IP)
        rec(f"play_status_movie_{name}", st, body2)
    body = c.must_login("bob", "bob-new-pass1", "10.1.16.1")
    bob = body["access_token"]
    st, body2, _ = c.req("GET", "/api/play/items/itemmovie1/status",
                         token=bob, ip=IP)
    rec("play_status_movie_bob", st, body2)
    st, body2, _ = c.req("GET", "/api/play/items/itemmovie1/status",
                         token=lonely, ip=IP)
    rec("play_status_movie_lonely", st, body2)
    st, body2, _ = c.req("GET", "/api/play/items/itemseries1/status",
                         token=parent, ip=IP)
    rec("play_status_series_parent", st, body2)
    st, body2, _ = c.req("GET", "/api/play/items/nosuchguid/status",
                         token=alice, ip=IP)
    rec("play_status_404", st, body2)

    # ---------- 播放器偏好 ----------
    st, body2, _ = c.req("GET", "/api/user/player-preferences",
                         token=alice, ip=IP)
    rec("prefs_get_empty", st, body2)
    st, body2, _ = c.req("PUT", "/api/user/player-preferences",
                         token=alice, ip="10.1.17.1",
                         json={"danmaku": {"show": True}, "rate": 1.5})
    rec("prefs_put", st, body2)
    st, body2, _ = c.req("GET", "/api/user/player-preferences",
                         token=alice, ip=IP)
    rec("prefs_get_saved", st, body2)
    st, body2, _ = c.req("PUT", "/api/user/player-preferences",
                         token=alice, ip="10.1.17.2", json=[1, 2])
    rec("prefs_put_non_object", st, body2)
    st, body2, _ = c.req("PUT", "/api/user/player-preferences",
                         token=alice, ip="10.1.17.3",
                         content=b"{not json",
                         headers={"Content-Type": "application/json"})
    rec("prefs_put_bad_json", st, body2)
    st, body2, _ = c.req("PUT", "/api/user/player-preferences",
                         token=alice, ip="10.1.17.4",
                         json={"blob": "x" * 17000})
    rec("prefs_put_oversize", st, body2)

    # ---------- 账号安全面 ----------
    st, body2, _ = c.req("GET", "/api/user/security/overview",
                         token=alice, ip=IP)
    rec("security_overview_alice", st, body2)
    st, body2, _ = c.req("POST", "/api/user/security/api-keys",
                         token=alice, ip="10.1.18.1",
                         json={"name": "early"})
    rec("apikey_create_no_factor", st, body2)
    st, body2, _ = c.req("POST", "/api/user/security/totp/setup",
                         token=alice, ip="10.1.18.2")
    rec("totp_setup", st, body2)
    totp_secret = body2.get("secret") if isinstance(body2, dict) else ""
    code = pyotp.TOTP(totp_secret).now() if totp_secret else "000000"
    st, body2, _ = c.req("POST", "/api/user/security/totp/enable",
                         token=alice, ip="10.1.18.3",
                         json={"code": code})
    rec("totp_enable", st, body2)
    st, body2, _ = c.req("POST", "/api/user/security/api-keys",
                         token=alice, ip="10.1.18.4",
                         json={"name": "fixture key"})
    rec("apikey_create", st, body2)
    pak = ""
    if isinstance(body2, dict):
        for item in body2.get("items", []) if isinstance(body2.get("items"), list) else []:
            pass
        pak = body2.get("plaintext") or ""
        if not pak and isinstance(body2.get("items"), list) and body2["items"]:
            pak = body2["items"][0].get("plaintext") or ""
    st, body2, _ = c.req("GET", "/api/user/security/api-keys",
                         token=alice, ip=IP)
    rec("apikey_list", st, body2)
    key_row_id = None
    if isinstance(body2, dict) and body2.get("items"):
        key_row_id = body2["items"][0]["id"]
    st, body2, _ = c.req("GET", "/api/platform/me",
                         headers={"X-API-Key": pak}, ip=IP)
    rec("platform_me", st, body2)
    st, body2, _ = c.req("DELETE",
                         f"/api/user/security/api-keys/{key_row_id}",
                         token=alice, ip="10.1.18.5")
    rec("apikey_revoke", st, body2)
    st, body2, _ = c.req("GET", "/api/platform/me",
                         headers={"X-API-Key": pak}, ip=IP)
    rec("platform_me_revoked", st, body2)
    st, body2, _ = c.req("POST", "/api/user/security/totp/disable",
                         token=alice, ip="10.1.18.6",
                         json={"password": "wrong"})
    rec("totp_disable_wrong_pw", st, body2)
    st, body2, _ = c.req("POST", "/api/user/security/totp/disable",
                         token=alice, ip="10.1.18.7",
                         json={"password": "alice-new-pass1"})
    rec("totp_disable", st, body2)

    # 会话面：alice 当前会话（web）锁定/改名/吊销
    st, body2, _ = c.req("GET", "/api/user/security/sessions",
                         token=alice, ip=IP)
    rec("sessions_list", st, body2)
    web_sid = None
    if isinstance(body2, dict):
        for item in body2.get("items", []):
            if str(item.get("id", "")).startswith("web:"):
                web_sid = item["id"]
                break
    if web_sid:
        st, body3, _ = c.req(
            "POST", f"/api/user/security/sessions/{web_sid}/lock",
            token=alice, ip="10.1.18.8", json={"locked": True})
        rec("session_lock", st, body3)
        st, body3, _ = c.req(
            "PATCH", f"/api/user/security/sessions/{web_sid}",
            token=alice, ip="10.1.18.9",
            json={"display_name": "我的手机"})
        rec("session_rename", st, body3)
        st, body3, _ = c.req(
            "DELETE", f"/api/user/security/sessions/{web_sid}",
            token=alice, ip="10.1.18.10")
        rec("session_revoke", st, body3)
        st, body3, _ = c.req("GET", "/api/user/auth/me",
                             token=alice, ip=IP)
        rec("me_after_session_revoke", st, body3)
        body = c.must_login("alice", "alice-new-pass1", "10.1.18.11")
        alice = body["access_token"]
        c.tokens["alice"] = alice

    # ---------- 授权卡片 ----------
    st, body2, _ = c.req("GET", "/api/admin/user-grants/7",
                         token=admin, ip=IP)
    rec("user_grants_parent", st, body2)
    st, body2, _ = c.req("GET", "/api/admin/user-grants/9999",
                         token=admin, ip=IP)
    rec("user_grants_404", st, body2)

    # ---------- admin-handoff ----------
    body = c.must_login("admin1", "admin-pass-1", "10.1.21.1")
    admin_portal = body["access_token"]
    st, body2, _ = c.req("POST", "/api/user/auth/admin-handoff",
                         token=admin_portal, ip="10.1.21.2")
    rec("admin_handoff_ok", st, body2)
    st, body2, _ = c.req("POST", "/api/user/auth/admin-handoff",
                         token=alice, ip="10.1.21.3")
    rec("admin_handoff_not_staff", st, body2)

    # ---------- Passkey（fmt=none 注册 + 断言登录） ----------
    import cbor2
    from cryptography.hazmat.primitives.asymmetric import ec
    from cryptography.hazmat.primitives import hashes
    from cryptography.hazmat.backends import default_backend

    priv = ec.generate_private_key(ec.SECP256R1(), default_backend())
    pub = priv.public_key().public_numbers()
    cred_id = bytes(range(1, 33))
    cose_key = {1: 2, 3: -7, -1: 1,
                -2: pub.x.to_bytes(32, "big"),
                -3: pub.y.to_bytes(32, "big")}
    origin = "http://fixture.local"
    rp_hash = hashlib.sha256(b"fixture.local").digest()

    st, body2, _ = c.req("POST",
                         "/api/user/security/passkeys/register/options",
                         token=alice, ip="10.1.19.1")
    rec("passkey_options", st, body2)
    challenge = body2["options"]["challenge"]
    register_challenge_token = body2["challenge_token"]
    client_data = json.dumps({
        "type": "webauthn.create", "challenge": challenge,
        "origin": origin, "crossOrigin": False},
        separators=(",", ":")).encode()
    auth_data = (rp_hash + bytes([0x41]) + (0).to_bytes(4, "big")
                 + bytes(16) + len(cred_id).to_bytes(2, "big")
                 + cred_id + cbor2.dumps(cose_key))
    att_obj = cbor2.dumps({"fmt": "none", "attStmt": {},
                           "authData": auth_data})
    cred_json = {
        "id": b64u(cred_id), "rawId": b64u(cred_id),
        "response": {"clientDataJSON": b64u(client_data),
                     "attestationObject": b64u(att_obj)},
        "type": "public-key",
    }
    st, body2, _ = c.req(
        "POST", "/api/user/security/passkeys/register/verify",
        token=alice, ip="10.1.19.2",
        headers={"Origin": origin},
        json={"credential": cred_json,
              "challenge_token": register_challenge_token})
    rec("passkey_register", st, body2)

    st, body2, _ = c.req("GET", "/api/user/auth/login-factors",
                         params={"username": "alice"}, ip=IP)
    rec("login_factors_after_passkey", st, body2)

    st, body2, _ = c.req("POST", "/api/user/auth/passkey/login/options",
                         ip="10.1.19.3", json={"username": "alice"})
    rec("passkey_login_options", st, body2)
    challenge = body2["options"]["challenge"]
    challenge_token = body2["challenge_token"]
    client_data = json.dumps({
        "type": "webauthn.get", "challenge": challenge,
        "origin": origin, "crossOrigin": False},
        separators=(",", ":")).encode()
    auth_data = rp_hash + bytes([0x01]) + (1).to_bytes(4, "big")
    sig_base = auth_data + hashlib.sha256(client_data).digest()
    signature = priv.sign(sig_base, ec.ECDSA(hashes.SHA256()))
    cred_json = {
        "id": b64u(cred_id), "rawId": b64u(cred_id),
        "response": {"clientDataJSON": b64u(client_data),
                     "authenticatorData": b64u(auth_data),
                     "signature": b64u(signature)},
        "type": "public-key",
    }
    st, body2, _ = c.req(
        "POST", "/api/user/auth/passkey/login/verify",
        ip="10.1.19.4", headers={"Origin": origin},
        json={"username": "alice", "credential": cred_json,
              "challenge_token": challenge_token})
    rec("passkey_login", st, body2,
        auth_body_derived(body2) if st == 200 else {})

    st, body2, _ = c.req("GET", "/api/user/security/overview",
                         token=alice, ip=IP)
    pk_items = (body2.get("passkeys", {}).get("items")
                if isinstance(body2, dict) else [])
    rec("passkey_in_overview", st, {"count": len(pk_items or [])})
    if pk_items:
        st, body2, _ = c.req(
            "DELETE",
            f"/api/user/security/passkeys/{pk_items[0]['id']}",
            token=alice, ip="10.1.19.5")
        rec("passkey_delete", st, body2)

    # ---------- WS + 一起看 + 通知 ----------
    run_ws_cases(c, args)

    # ---------- 终态快照 ----------
    snap = snapshot(c)
    cases.append({"name": "__snapshot__", "status": 200,
                  "body": scrub(snap), "derived": {}})

    with open(args.out, "w") as f:
        json.dump({"cases": cases}, f, ensure_ascii=False, indent=1)
    print(f"driver part 1 done: {len(cases)} cases")


if __name__ == "__main__":
    main()
