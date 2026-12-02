"""S5b 对拍 driver：同一用例序列双跑 py harness（18121）与
Go cmd/biz（18122），每例收集 {status, body, derived}。
随机输出（卡码/邀请码/danmu token/密码哈希）按形状/终态对拍。

用法：driver.py --base http://127.0.0.1:18121 \
  --db postgresql://.../biz_parity5b_py --out result.json
"""
import argparse
import json
import sys
import urllib.error
import urllib.parse
import urllib.request

import psycopg2
import psycopg2.extras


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
                    return resp.status, {"__raw__": raw}
        except urllib.error.HTTPError as e:
            raw = e.read().decode()
            try:
                return e.code, json.loads(raw)
            except ValueError:
                return e.code, {"__raw__": raw}

    def case(self, name, method, path, token=None, body=None, derived=None,
             pick=None, derive=None):
        st, resp = self.req(method, path, token=token, body=body)
        if pick is not None and isinstance(resp, dict):
            if callable(pick):
                resp = pick(resp)
            else:
                resp = {k: resp.get(k) for k in pick}
        if derive is not None:
            derived = derive(self, st, resp)
        self.cases.append({"name": name, "status": st, "body": resp,
                           "derived": derived})
        return st, resp

    def login(self, username, password):
        st, body = self.req("POST", "/api/user/auth/login",
                            body={"username": username, "password": password})
        assert st == 200, (username, st, body)
        self.tokens[username] = body["access_token"]
        return body["access_token"]


def snapshot(side):
    tables = {
        "admin_logs": "SELECT admin_user_id, action, target_type, target_id, details, ip_address FROM admin_logs ORDER BY id",
        "system_configs": "SELECT key, value FROM system_configs ORDER BY key",
        "web_users": "SELECT id, username, email, is_active, is_staff, admin_role, parent_user_id, token_version FROM web_users ORDER BY id",
        "user_passkeys": "SELECT id, user_id, device_name, sign_count FROM user_passkeys ORDER BY id",
        "user_totp": "SELECT id, user_id, enabled FROM user_totp ORDER BY id",
        "announcements": "SELECT id, title, content, type, is_active, is_pinned FROM announcements ORDER BY id",
        "server_realms": "SELECT id, name, slug, is_active, sort_order FROM server_realms ORDER BY id",
        "server_realm_lines": "SELECT id, realm_id, name, url, is_active, sort_order FROM server_realm_lines ORDER BY id",
        "remote_servers": "SELECT id, name, kind, is_enabled, is_active, last_check_ok FROM remote_servers ORDER BY id",
        "registration_codes": "SELECT id, code_type, max_uses, use_count, is_active, batch_id FROM registration_codes ORDER BY id",
        "code_redemptions": "SELECT id, code_kind, code_id, user_id FROM code_redemptions ORDER BY id",
        "user_devices": "SELECT id, user_id, device_id, name, is_blocked FROM user_devices ORDER BY id",
        "emby_api_tokens": "SELECT id, user_id, is_revoked FROM emby_api_tokens ORDER BY id",
        "login_logs": "SELECT id, user_id, username, success, reason FROM login_logs ORDER BY id",
        "invitation_codes": "SELECT id, user_id, max_uses, use_count, is_active, whitelist FROM invitation_codes ORDER BY id",
        "user_storage_bindings": "SELECT id, user_id, provider, status FROM user_storage_bindings ORDER BY id",
        "governance_reports": "SELECT id, reporter_id, target_id, reason, status, admin_id FROM governance_reports ORDER BY id",
        "governance_review_votes": "SELECT id, report_id, reviewer_id, decision FROM governance_review_votes ORDER BY id",
        "governance_suspensions": "SELECT id, user_id, reason, revoked_at IS NOT NULL AS revoked FROM governance_suspensions ORDER BY id",
        "governance_freezes": "SELECT id, user_id, reason, released_at IS NOT NULL AS released FROM governance_freezes ORDER BY id",
        "governance_audit_logs": "SELECT id, action, actor_user_id, target_user_id, detail FROM governance_audit_logs ORDER BY id",
        "danmaku_comments": "SELECT id, user_id, item_id, position_seconds, text FROM danmaku_comments ORDER BY id",
        "danmaku_mutes": "SELECT id, user_id, reason FROM danmaku_mutes ORDER BY id",
        "danmu_api_tokens": "SELECT id, user_id, expires_at IS NOT NULL AS has_exp FROM danmu_api_tokens ORDER BY id",
        "alert_rules": "SELECT id, event_type, severity, threshold, cooldown_sec, is_active FROM alert_rules ORDER BY id",
        "alerts": "SELECT id, rule_id, status, title FROM alerts ORDER BY id",
        "plugin_registry": "SELECT id, status FROM plugin_registry ORDER BY id",
        "emby_people": "SELECT id, item_id, name, role FROM emby_people ORDER BY id",
        "emby_user_person_favorites": "SELECT id, user_id, person_key, name FROM emby_user_person_favorites ORDER BY id",
        "station_messages": "SELECT user_id, title, content FROM station_messages ORDER BY id",
    }
    out = {}
    for name, sql in tables.items():
        try:
            rows = side.q(sql)
            if name == "admin_logs":
                # DV-75：Python admin_alerts 家族的 _audit 在最终
                # commit 之后调用、无人再提交，审计行实际不落库
                # （Python 真 bug，只登记不修）；Go 保留落库。
                # 快照比对剔除该家族动作，Go 侧行集已单独核验。
                rows = [r for r in rows if r.get("action") not in (
                    "update_alert_rule", "update_alert_settings",
                    "ack_alert", "send_test_alert")]
            out[name] = rows
        except Exception as e:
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
    user2 = s.login("user2", "user-pass-2")
    user3 = s.login("user3", "user-pass-3")
    A = "/api/admin"
    U = "/api/user"

    # ---- 鉴权门 ----
    s.case("auth_no_token", "GET", A + "/users")
    s.case("auth_user_forbidden", "GET", A + "/users", token=user)
    s.case("auth_viewer_users", "GET", A + "/users", token=viewer)
    s.case("auth_staff_users", "GET", A + "/users", token=staff)

    # ---- F2 用户 ----
    s.case("users_list", "GET", A + "/users", token=admin)
    s.case("users_search", "GET", A + "/users?search=user", token=admin)
    s.case("users_page2", "GET", A + "/users?page=2&page_size=3", token=admin)
    s.case("user_update", "PUT", A + "/users/5", token=admin,
           body={"email": "user2-new@example.com"})
    s.case("user_update_missing", "PUT", A + "/users/999", token=admin,
           body={"email": "x@example.com"})
    s.case("user_reset_password", "POST", A + "/users/5/reset-password",
           token=admin, body={"new_password": "reset-pass-9"})
    s.case("user_message", "POST", A + "/users/5/messages", token=admin,
           body={"title": "管理员消息", "content": "请查收"})
    s.case("user_passkeys", "GET", A + "/users/8/passkeys", token=admin)
    s.case("user_passkey_revoke", "DELETE", A + "/users/8/passkeys/2",
           token=admin)
    s.case("user_passkey_revoke_missing", "DELETE",
           A + "/users/8/passkeys/99", token=admin)
    s.case("user_totp", "GET", A + "/users/8/totp", token=admin)
    s.case("user_totp_none", "GET", A + "/users/6/totp", token=admin)
    s.case("user_totp_reset", "POST", A + "/users/5/totp/reset", token=admin,
           body={})
    s.case("user_favorites", "GET", A + "/users/4/favorites", token=admin)
    s.case("user_favorites_empty", "GET", A + "/users/6/favorites", token=admin)

    # ---- F2 人物 ----
    st, people = s.req("GET", A + "/people", token=admin)
    s.cases.append({"name": "people_list", "status": st, "body": people,
                    "derived": None})
    keys = {}
    rows = people.get("people") or people.get("items") or []
    for row in rows:
        keys[row.get("name")] = row.get("key")
    key_yi = keys.get("演员乙")
    key_jia = keys.get("演员甲")
    s.case("people_rename", "POST", A + "/people/rename", token=admin,
           body={"key": key_jia, "new_name": "演员甲改"})
    s.case("people_merge_preview", "GET",
           A + "/people/merge-preview?source_key=" +
           urllib.parse.quote(key_yi or "") + "&target_key=" +
           urllib.parse.quote(key_jia or ""), token=admin)
    s.case("people_merge", "POST", A + "/people/merge", token=admin,
           body={"source_key": key_jia, "target_key": key_yi})
    s.case("people_list_after", "GET", A + "/people", token=admin)

    # ---- F2 公告（DV-61） ----
    s.case("ann_list", "GET", A + "/announcements", token=admin)
    s.case("ann_create", "POST", A + "/announcements", token=admin,
           body={"title": "新公告", "content": "内容一", "is_active": True})
    s.case("ann_create_tg", "POST", A + "/announcements", token=admin,
           body={"title": "同步公告", "content": "内容二",
                 "is_active": True, "sync_to_tg": True})
    s.case("ann_update", "PUT", A + "/announcements/1", token=admin,
           body={"title": "维护通知改", "is_pinned": False})
    s.case("ann_delete", "DELETE", A + "/announcements/2", token=admin)
    s.case("ann_list_after", "GET", A + "/announcements", token=admin)

    # ---- F2 日志 / 注册设置 ----
    s.case("admin_logs", "GET", A + "/logs", token=admin)
    s.case("admin_logs_action", "GET",
           A + "/logs?action=update_alert_rule", token=admin)
    s.case("registration_get", "GET", A + "/settings/registration", token=admin)
    s.case("registration_put_closed", "PUT", A + "/settings/registration",
           token=admin, body={"mode": "closed"})
    s.case("registration_get2", "GET", A + "/settings/registration", token=admin)
    s.case("registration_put_open", "PUT", A + "/settings/registration",
           token=admin, body={"mode": "open"})

    # ---- F7 能力中心 ----
    C = A + "/capabilities"
    s.case("cap_list", "GET", C, token=admin)
    s.case("cap_get_branding", "GET", C + "/branding", token=admin)
    s.case("cap_get_unknown", "GET", C + "/nope", token=admin)
    s.case("cap_put_branding", "PUT", C + "/branding", token=admin,
           body={"values": {"site_name": "对拍站", "site_theme_color": "#ff0000"}})
    s.case("cap_get_branding2", "GET", C + "/branding", token=admin)
    s.case("cap_test_branding", "POST", C + "/branding/test", token=admin,
           body={})
    s.case("cap_test_telegram", "POST", C + "/telegram/test", token=admin,
           body={})
    s.case("cap_test_mail", "POST", C + "/mail/test", token=admin, body={})
    s.case("cap_get_community", "GET", C + "/community", token=admin)
    s.case("cap_put_community", "PUT", C + "/community", token=admin,
           body={"values": {"community_docs_url": "https://docs.example.com"}})

    # ---- F7 独立配置面 ----
    s.case("landing_get", "GET", A + "/landing/content", token=admin)
    s.case("landing_put", "PUT", A + "/landing/content", token=admin,
           body={"hero": {"title": "对拍标题"}})
    s.case("landing_get2", "GET", A + "/landing/content", token=admin)
    s.case("landing_delete", "DELETE", A + "/landing/content", token=admin)
    s.case("landing_get3", "GET", A + "/landing/content", token=admin)
    s.case("drawer_get", "GET", A + "/site-drawer/config", token=admin)
    s.case("drawer_put", "PUT", A + "/site-drawer/config", token=admin,
           body={"channels_title": "对拍渠道"})
    s.case("privacy_get", "GET", A + "/privacy-policy/content", token=admin)
    s.case("privacy_put", "PUT", A + "/privacy-policy/content", token=admin,
           body={"markdown": "# 对拍隐私政策\n正文"})
    s.case("privacy_get2", "GET", A + "/privacy-policy/content", token=admin)
    s.case("softdecode_get", "GET", A + "/softdecode/config", token=admin)
    s.case("softdecode_put", "PUT", A + "/softdecode/config", token=admin,
           body={"enabled": True},
           pick=lambda d: {})  # 响应体受 DV-74 读回滞后影响，只比状态码，落值看快照
    s.case("homepage_order_get", "GET", "/api/homepage/sections/order",
           token=admin)
    s.case("homepage_order_put", "PUT", "/api/homepage/sections/order",
           token=admin, body={"order": [2, 1]})

    # ---- F10 服 / 线路 ----
    R = A + "/realms"
    s.case("realms_list", "GET", R, token=admin)
    s.case("realms_overview", "GET", R + "/overview", token=admin)
    s.case("realm_subscriptions", "GET", R + "/1/subscriptions", token=admin)
    s.case("realm_create", "POST", R, token=admin,
           body={"name": "对拍服", "slug": "parity"})
    st, realms = s.req("GET", R, token=admin)
    new_realm_id = None
    for row in (realms.get("realms") or realms.get("items") or []):
        if row.get("slug") == "parity":
            new_realm_id = row.get("id")
    s.case("realm_update", "PUT", f"{R}/{new_realm_id}", token=admin,
           body={"name": "对拍服改"})
    s.case("realm_lines_list", "GET", R + "/1/lines", token=admin)
    s.case("realm_line_create", "POST", R + "/1/lines", token=admin,
           body={"name": "线路C", "url": "https://line-c.aetrix.love",
                 "category": "stream"})
    s.case("realm_line_create_placeholder", "POST", R + "/1/lines",
           token=admin,
           body={"name": "占位线路", "url": "https://bad.example.com"})
    st, lines = s.req("GET", R + "/1/lines", token=admin)
    new_line_id = None
    for row in (lines.get("lines") or lines.get("items") or []):
        if row.get("name") == "线路C":
            new_line_id = row.get("id")
    s.case("realm_line_update", "PUT", f"{R}/1/lines/{new_line_id}",
           token=admin, body={"name": "线路C改"})
    s.case("realm_line_reset", "POST",
           f"{R}/1/lines/{new_line_id}/reset-traffic", token=admin, body={})
    s.case("realm_line_delete", "DELETE", f"{R}/1/lines/{new_line_id}",
           token=admin)
    s.case("realm_sync", "POST", R + "/1/sync", token=admin, body={})
    s.case("realm_delete", "DELETE", f"{R}/{new_realm_id}", token=admin)
    s.case("realm_activate_2", "POST", R + "/2/activate", token=admin, body={})
    s.case("realm_activate_1", "POST", R + "/1/activate", token=admin, body={})

    # ---- F10 Emby 连接 / license ----
    s.case("emby_servers_get", "GET", A + "/emby/servers", token=admin)
    s.case("emby_server_name_put", "PUT", A + "/emby/server-name",
           token=admin, body={"name": "对拍服名"})
    s.case("emby_servers_test", "POST", A + "/emby/servers/test", token=admin,
           body={})
    s.case("emby_mounts_refresh", "POST", A + "/emby/servers/mounts/refresh",
           token=admin, body={})
    s.case("emby_servers_get2", "GET", A + "/emby/servers", token=admin)
    s.case("license_status", "GET", A + "/license/status", token=admin)
    s.case("license_config_bad", "PUT", A + "/license/config", token=admin,
           body={"license_token": "not-a-token"})
    s.case("license_verify", "POST", A + "/license/verify", token=admin,
           body={})
    s.case("license_status2", "GET", A + "/license/status", token=admin)

    # ---- F12 卡码 ----
    RC = A + "/registration-codes"
    s.case("codes_list", "GET", RC + "/list", token=admin)
    s.case("codes_stats", "GET", RC + "/stats", token=admin)
    s.case("codes_batches", "GET", RC + "/batches", token=admin)
    s.case("code_redemptions", "GET", RC + "/1/redemptions", token=admin)
    s.case("codes_generate", "POST", RC + "/generate", token=admin,
           body={"count": 2, "code_type": 1, "balance_value": 300,
                 "batch_name": "对拍批次"},
           pick=["success", "count"])
    s.case("code_patch", "PATCH", RC + "/2", token=admin,
           body={"note": "改备注"})
    s.case("code_delete", "DELETE", RC + "/4", token=admin)
    s.case("code_batch_export", "GET", RC + "/batches/batch-1/export",
           token=admin)
    s.case("code_batch_disable", "POST", RC + "/batches/batch-2/disable",
           token=admin, body={})
    s.case("whitelist_list", "GET", RC + "/whitelist-accounts", token=admin)
    s.case("whitelist_revoke", "POST", RC + "/whitelist-accounts/4/revoke",
           token=admin, body={})

    # ---- F12 设备 / 令牌 / 登录日志 ----
    s.case("devices_stats", "GET", A + "/devices/stats", token=admin)
    s.case("devices_list", "GET", A + "/devices", token=admin)
    s.case("device_update", "PUT", A + "/devices/1", token=admin,
           body={"name": "iPhone 改"})
    s.case("device_delete", "DELETE", A + "/devices/2", token=admin)
    s.case("emby_token_revoke", "DELETE", A + "/emby-tokens/1", token=admin)
    s.case("login_logs_list", "GET", A + "/login-logs", token=admin)
    s.case("login_logs_failed", "GET", A + "/login-logs?success=false",
           token=admin)
    s.case("login_logs_purge", "POST", A + "/login-logs/purge", token=admin,
           body={"days": 0})

    # ---- F12 守卫 / 库范围 / 邀请码 ----
    s.case("share_guard_get", "GET", A + "/share-guard", token=admin)
    s.case("share_guard_put", "PUT", A + "/share-guard/policy", token=admin,
           body={"enabled": True})
    s.case("share_guard_purge", "POST", A + "/share-guard/purge", token=admin,
           body={})
    s.case("access_guard_get", "GET", A + "/access-guard", token=admin)
    s.case("access_guard_put", "PUT", A + "/access-guard/policy", token=admin,
           body={"enabled": True})
    s.case("access_guard_preview", "POST", A + "/access-guard/preview",
           token=admin, body={"ip": "1.2.3.4"})
    s.case("library_scope_get", "GET", A + "/library-scope", token=admin)
    s.case("library_scope_put", "PUT", A + "/library-scope", token=admin,
           body={"enabled": True})
    s.case("library_scope_user_put", "PUT", A + "/library-scope/users/5",
           token=admin, body={"library_ids": [1]})
    s.case("library_scope_user_delete", "DELETE",
           A + "/library-scope/users/5", token=admin)
    s.case("invitation_list", "GET", A + "/invitation-codes", token=admin)
    s.case("invitation_create", "POST", A + "/invitation-codes", token=admin,
           body={"owner_user_id": 4, "max_uses": 3},
           pick=["success", "max_uses", "is_active"])
    s.case("invitation_update", "PUT", A + "/invitation-codes/1", token=admin,
           body={"max_uses": 9})
    s.case("invitation_revoke", "POST", A + "/invitation-codes/revoke",
           token=admin, body={"ids": [2]})
    s.case("audit_events", "GET", A + "/audit/events", token=admin)
    s.case("audit_events_play", "GET", A + "/audit/events?source=play_access",
           token=admin)
    s.case("storage_bindings", "GET", A + "/storage-bindings", token=admin)
    s.case("storage_bindings_invalid", "GET",
           A + "/storage-bindings?status=invalid", token=admin)

    # ---- F12 治理双侧 ----
    s.case("gov_report_create", "POST", U + "/governance/reports", token=user2,
           body={"target_id": 1, "reason": "spam", "detail": "重复举报"})
    s.case("gov_reports_mine", "GET", U + "/governance/reports", token=user)
    s.case("gov_report_get", "GET", U + "/governance/reports/1", token=user)
    s.case("gov_report_get_other", "GET", U + "/governance/reports/2",
           token=user)
    s.case("gov_vote", "POST", U + "/governance/reports/2/review-votes",
           token=staff, body={"decision": "agree"})
    s.case("gov_queue", "GET", A + "/governance/reports/queue", token=admin)
    s.case("gov_admin_get", "GET", A + "/governance/reports/1", token=admin)
    s.case("gov_decide", "POST", A + "/governance/reports/1/decide",
           token=admin, body={"decision": "accepted"})
    s.case("gov_suspensions", "GET", A + "/governance/suspensions",
           token=admin)
    s.case("gov_suspension_create", "POST", A + "/governance/suspensions",
           token=admin, body={"user_id": 6, "reason": "对拍停权",
                              "days": 7})
    s.case("gov_suspension_revoke", "POST",
           A + "/governance/suspensions/1/revoke", token=admin, body={})
    s.case("gov_freezes", "GET", A + "/governance/freezes", token=admin)
    s.case("gov_freeze_create", "POST", A + "/governance/freeze", token=admin,
           body={"user_id": 6, "reason": "对拍冻结", "hours": 24})
    s.case("gov_freeze_release", "POST", A + "/governance/freeze/release",
           token=admin, body={"user_id": 6})
    s.case("gov_audit_logs", "GET", A + "/governance/audit-logs", token=admin)

    # ---- F13 弹幕 ----
    D = A + "/danmaku"
    s.case("danmaku_config_get", "GET", D + "/config", token=admin)
    s.case("danmaku_config_put", "PUT", D + "/config", token=admin,
           body={"enabled": True, "max_text_length": 120},
           pick=lambda d: {k: v for k, v in d.items()
                           if k != "max_text_length"})
    s.case("danmaku_config_get2", "GET", D + "/config", token=admin,
           pick=lambda d: {k: v for k, v in d.items()
                           if k != "max_text_length"})  # DV-74 滞后字段除外
    s.case("user_danmaku_list", "GET", U + "/danmaku/item-guid-101", token=user,
           pick=lambda d: {k: v for k, v in d.items()
                           if k != "max_text_length"})  # DV-74 滞后字段除外
    s.case("user_danmaku_post", "POST", U + "/danmaku/item-guid-101",
           token=user, body={"position_seconds": 42.0, "text": "新弹幕"})
    s.case("user_danmaku_post_muted", "POST", U + "/danmaku/item-guid-101",
           token=user2, body={"position_seconds": 1.0, "text": "被禁言"})
    s.case("user_danmaku_post_bad_item", "POST", U + "/danmaku/no-such",
           token=user, body={"position_seconds": 1.0, "text": "无条目"})
    s.case("danmaku_comments", "GET", D + "/comments", token=admin)
    s.case("danmaku_comment_delete", "DELETE", D + "/comments/2", token=admin)
    s.case("danmaku_mutes", "GET", D + "/mutes", token=admin)
    s.case("danmaku_mute_create", "POST", D + "/mutes", token=admin,
           body={"user_id": 6, "reason": "对拍禁言", "duration_hours": 72})
    s.case("danmaku_mute_delete", "DELETE", D + "/mutes/5", token=admin)

    # ---- F13 danmu_api ----
    s.case("danmu_config_get", "GET", A + "/danmu-api/config", token=admin)
    s.case("danmu_config_put", "PUT", A + "/danmu-api/config", token=admin,
           body={"lines": [
               {"id": "dandanplay", "name": "弹弹play", "note": "",
                "host": "https://api.dandanplay.net", "enabled": True},
               {"id": "bilibili", "name": "B站", "note": "",
                "host": "https://comment.bilibili.com", "enabled": True}],
               "external_enabled": True})
    s.case("danmu_token_get", "GET", U + "/danmu/token", token=user)
    s.case("danmu_token_get_none", "GET", U + "/danmu/token", token=user3)
    s.case("danmu_token_post", "POST", U + "/danmu/token", token=user3,
           body={}, pick=["has_token", "expires_at"])
    s.case("danmu_lines", "GET", U + "/danmu/lines", token=user)
    s.case("danmu_address", "GET", U + "/danmu/address?line=danmu", token=user)
    s.case("danmu_token_delete", "DELETE", U + "/danmu/token", token=user3)
    # 公开面安全格：无/错 token 逐字对齐
    s.case("danmu_public_bad_token", "GET", "/api/v1/danmu/no-such-token")
    s.case("danmu_public_root", "GET", "/api/v1/danmu/danmu-token-aaa")
    s.case("danmu_public_item", "GET",
           "/api/v1/danmu/danmu-token-aaa/item-guid-101")
    s.case("danmu_public_item_raw", "GET",
           "/api/v1/danmu/danmu-token-aaa/item-guid-101/raw")
    s.case("danmu_public_bad_item", "GET",
           "/api/v1/danmu/danmu-token-aaa/no-such-item")

    # ---- F13 install_app / setup ----
    s.case("install_app_user", "GET", U + "/install-app", token=user)
    s.case("install_app_get", "GET", A + "/install-app/config", token=admin)
    s.case("install_app_put", "PUT", A + "/install-app/config", token=admin,
           body={"enabled": True, "title": "对拍安装"})
    s.case("setup_status", "GET", A + "/setup/status")
    s.case("setup_post", "POST", A + "/setup",
           body={"username": "newadmin", "password": "new-pass-123"})

    # ---- F14 告警 ----
    s.case("alerts_settings_get", "GET", A + "/alerts/settings", token=admin)
    s.case("alerts_rules_get", "GET", A + "/alerts/rules", token=admin)
    rows = s.q("SELECT id FROM alert_rules WHERE event_type='probe_queue_high'")
    rule_id = rows[0]["id"] if rows else 0
    s.case("alert_rule_update", "PUT", f"{A}/alerts/rules/{rule_id}",
           token=admin, body={"name": "探测队列堆积改", "threshold": 6000,
                              "severity": "critical",
                              "channels": ["in_app", "bogus"],
                              "cooldown_sec": 100})
    s.case("alert_rule_update_missing", "PUT", A + "/alerts/rules/9999",
           token=admin, body={"name": "无"})
    s.case("alerts_settings_put", "PUT", A + "/alerts/settings", token=admin,
           body={"check_interval_sec": 300,
                 "webhook_url": "https://hook.example.com/x"})
    s.case("alerts_settings_get2", "GET", A + "/alerts/settings", token=admin)
    s.case("alerts_list_open", "GET", A + "/alerts", token=admin)
    s.case("alerts_list_all", "GET", A + "/alerts?status=all", token=admin)
    s.case("alert_ack", "POST", A + "/alerts/1/ack", token=admin, body={})
    s.case("alert_ack_again", "POST", A + "/alerts/1/ack", token=admin,
           body={})
    s.case("alert_test_inapp", "POST", A + "/alerts/test", token=admin,
           body={"channel": "in_app"})
    s.case("alert_test_bad_channel", "POST", A + "/alerts/test", token=admin,
           body={"channel": "smoke-signal"})

    # ---- G3 站点公开面 ----
    S = "/api/site"
    s.case("site_branding", "GET", S + "/branding")
    s.case("site_plugins", "GET", S + "/plugins")
    s.case("site_softdecode", "GET", S + "/web-softdecode")
    s.case("site_drawer", "GET", S + "/drawer")
    s.case("site_privacy", "GET", S + "/privacy-policy")
    s.case("site_landing", "GET", S + "/landing")
    s.case("site_community", "GET", S + "/community")
    s.case("site_tg_entry", "GET", S + "/tg-login-entry")
    s.case("site_library_stats", "GET", S + "/library-stats")

    def posters_derive(side, st, resp):
        if not isinstance(resp, dict):
            return None
        items = resp.get("items") or []
        return {"ids": sorted(i.get("id") for i in items),
                "base": resp.get("emby_base_url")}

    s.case("site_login_posters", "GET", S + "/login-posters",
           pick=["emby_base_url"], derive=posters_derive)
    s.case("guide_user_grant", "GET", U + "/guide/server-address", token=user)
    s.case("guide_user_nogrant", "GET", U + "/guide/server-address",
           token=user3)
    s.case("guide_no_token", "GET", U + "/guide/server-address")


if __name__ == "__main__":
    main()
