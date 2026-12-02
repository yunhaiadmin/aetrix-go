"""S6 对拍 driver：同一用例序列双跑 py harness（18121）与
Go cmd/biz（18122），每例收集 {status, body, derived}。
随机输出（邀请码自动生成）按形状对拍；sa-status 的 disk 数值
按 ok/warning 形态对拍。

用法：driver.py --base http://127.0.0.1:18121 \
  --db postgresql://.../biz_parity6_py --out result.json
"""
import argparse
import json
import re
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
        "web_users": "SELECT id, username, is_active, is_staff, admin_role, parent_user_id FROM web_users ORDER BY id",
        "user_wallet_balances": "SELECT user_id, balance FROM user_wallet_balances ORDER BY user_id",
        "wallet_ledger": "SELECT id, user_id, kind, amount, balance_after, ref_id, note, operator_id, prev_hash, entry_hash FROM wallet_ledger ORDER BY id",
        "registration_codes": "SELECT id, code, source, is_active, use_count, balance_value FROM registration_codes ORDER BY id",
        "invitation_codes": "SELECT id, user_id, is_active, use_count FROM invitation_codes ORDER BY id",
        "coupon_codes": "SELECT id, code, use_count, is_active FROM coupon_codes ORDER BY id",
        "teams": "SELECT id, name, owner_id, status FROM teams ORDER BY id",
    }
    out = {}
    for name, sql in tables.items():
        try:
            rows = side.q(sql)
            for row in rows:
                for k, v in list(row.items()):
                    if hasattr(v, "isoformat"):
                        row[k] = v.isoformat()
                    elif v is not None and not isinstance(
                            v, (str, int, float, bool, list, dict)):
                        row[k] = str(v)
            out[name] = rows
        except Exception as e:  # noqa: BLE001
            out[name] = f"<error {e}>"
    return out


GEN_CODE = re.compile(r"^[A-Z0-9]{6}$")


def derive_mycode_gen(side, st, resp):
    body = dict(resp) if isinstance(resp, dict) else {}
    code = body.get("code")
    shape = bool(code and GEN_CODE.match(str(code)))
    if isinstance(resp, dict):
        resp["code"] = "<gen-code>" if shape else code
    return {"code_shape_ok": shape}


def derive_sa_status(side, st, resp):
    if not isinstance(resp, dict):
        return {}
    disk = resp.get("disk") or {}
    resp["disk"] = {
        "keys": sorted(disk.keys()),
        "ok": disk.get("ok"),
        "warning_is_null": disk.get("warning") is None,
    }
    return {}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True)
    ap.add_argument("--db", required=True)
    ap.add_argument("--out", required=True)
    args = ap.parse_args()

    s = Side(args.base, args.db)
    adm = s.login("admin1", "admin-pass-1")
    s.login("staff2", "staff-pass-1")
    u4 = s.login("user1", "user-pass-1")
    u5 = s.login("user2", "user-pass-2")
    u6 = s.login("user3", "user-pass-3")
    sub = s.login("subkid", "sub-pass-1")

    # ---------- 公开面 ----------
    s.case("pay-methods", "GET", "/api/user/economy/payment/methods")
    s.case("pay-plans", "GET", "/api/user/economy/payment/plans")
    s.case("pay-plans-realm0", "GET", "/api/user/economy/payment/plans?realm_id=0")
    s.case("pay-plans-realm2", "GET", "/api/user/economy/payment/plans?realm_id=2")
    s.case("coupon-config", "GET", "/api/user/economy/payment/coupon/config", token=u4)

    # ---------- 用户经济面 ----------
    s.case("discount-credit-u4", "GET", "/api/user/economy/exchange/discount-credit", token=u4)
    s.case("discount-credit-u5", "GET", "/api/user/economy/exchange/discount-credit", token=u5)
    s.case("discount-credit-u6", "GET", "/api/user/economy/exchange/discount-credit", token=u6)
    s.case("quote-nocode", "POST", "/api/user/economy/payment/coupon/quote",
           token=u4, body={"kind": "subscription", "item_id": 2, "months": 3})
    s.case("quote-save10", "POST", "/api/user/economy/payment/coupon/quote",
           token=u5, body={"code": "SAVE10", "kind": "subscription", "item_id": 1, "months": 1})
    s.case("quote-flat5", "POST", "/api/user/economy/payment/coupon/quote",
           token=u5, body={"code": "FLAT5", "kind": "subscription", "item_id": 1})
    s.case("quote-dead", "POST", "/api/user/economy/payment/coupon/quote",
           token=u5, body={"code": "DEAD20", "kind": "subscription", "item_id": 1})
    s.case("quote-future", "POST", "/api/user/economy/payment/coupon/quote",
           token=u5, body={"code": "FUTURE30", "kind": "subscription", "item_id": 1})
    s.case("quote-badkind", "POST", "/api/user/economy/payment/coupon/quote",
           token=u5, body={"code": "SAVE10", "kind": "recharge"})
    s.case("quote-limit-used", "POST", "/api/user/economy/payment/coupon/quote",
           token=u4, body={"code": "SAVE10", "kind": "subscription", "item_id": 1})
    s.case("quote-months-bad", "POST", "/api/user/economy/payment/coupon/quote",
           token=u4, body={"kind": "subscription", "item_id": 1, "months": 13})
    s.case("quote-plan-404", "POST", "/api/user/economy/payment/coupon/quote",
           token=u5, body={"code": "SAVE10", "kind": "subscription", "item_id": 999})
    s.case("my-orders", "GET", "/api/user/economy/payment/orders", token=u4)
    s.case("my-orders-kind", "GET", "/api/user/economy/payment/orders?kind=topup", token=u4)

    # ---------- 钱包 ----------
    s.case("wallet-get", "GET", "/api/user/wallet", token=u4)
    s.case("wallet-get-u6", "GET", "/api/user/wallet", token=u6)
    s.case("wallet-ledger", "GET", "/api/user/wallet/ledger", token=u4)
    s.case("wallet-ledger-p2", "GET", "/api/user/wallet/ledger?page=2&page_size=1", token=u4)
    s.case("wallet-giftcodes", "GET", "/api/user/wallet/gift-codes", token=u4)
    s.case("wallet-giftcodes-used", "GET", "/api/user/wallet/gift-codes?status=used", token=u4)
    s.case("wallet-giftcodes-expired", "GET", "/api/user/wallet/gift-codes?status=expired", token=u4)
    s.case("topup-order-ok", "GET", "/api/user/wallet/topup/orders/tp-001", token=u4)
    s.case("topup-order-other", "GET", "/api/user/wallet/topup/orders/tp-002", token=u4)
    s.case("topup-order-u5", "GET", "/api/user/wallet/topup/orders/tp-002", token=u5)
    s.case("wallet-noauth", "GET", "/api/user/wallet")

    # ---------- 邀请 ----------
    s.case("invite-config", "GET", "/api/user/invite/config")
    s.case("invite-mycode", "GET", "/api/user/invite/my-code", token=u4)
    s.case("invite-mycode-gen", "GET", "/api/user/invite/my-code", token=u6,
           derive=derive_mycode_gen)
    s.case("invite-records", "GET", "/api/user/invite/records", token=u4)
    s.case("invite-rebates", "GET", "/api/user/invite/rebates", token=u4)
    s.case("invite-trialcodes", "GET", "/api/user/invite/trial-codes", token=u4)

    # ---------- 代理中心 ----------
    s.case("agent-me", "GET", "/api/user/agent/me", token=u5)
    s.case("agent-me-not", "GET", "/api/user/agent/me", token=u4)
    s.case("agent-products", "GET", "/api/user/agent/products", token=u5)
    s.case("agent-codes", "GET", "/api/user/agent/codes", token=u5)
    s.case("agent-ledger", "GET", "/api/user/agent/ledger", token=u5)
    s.case("agent-purchases", "GET", "/api/user/agent/purchases", token=u5)
    s.case("agent-sales", "GET", "/api/user/agent/sales", token=u5)
    s.case("agent-stats", "GET", "/api/user/agent/stats", token=u5)
    s.case("agent-products-403", "GET", "/api/user/agent/products", token=u4)

    # ---------- 团队 / 流量 ----------
    s.case("teams-get-u4", "GET", "/api/user/teams", token=u4)
    s.case("teams-get-u5", "GET", "/api/user/teams", token=u5)
    s.case("teams-get-u6", "GET", "/api/user/teams", token=u6)
    s.case("teams-members", "GET", "/api/user/teams/members", token=u4)
    s.case("teams-members-q", "GET", "/api/user/teams/members?q=user2", token=u4)
    s.case("teams-members-u6", "GET", "/api/user/teams/members", token=u6)
    s.case("teams-preview-global", "POST", "/api/user/teams/preview",
           token=u4, body={"line": "global", "traffic_gb": 10000, "months": 1})
    s.case("teams-preview-premium", "POST", "/api/user/teams/preview",
           token=u4, body={"line": "premium", "traffic_gb": 5000, "months": 2})
    s.case("teams-preview-belowmin", "POST", "/api/user/teams/preview",
           token=u4, body={"line": "global", "traffic_gb": 100, "months": 1})
    s.case("teams-preview-badline", "POST", "/api/user/teams/preview",
           token=u4, body={"line": "mars", "traffic_gb": 10000, "months": 1})
    s.case("teams-preview-subkid", "POST", "/api/user/teams/preview",
           token=sub, body={"line": "global", "traffic_gb": 10000, "months": 1})
    s.case("teams-preview-bool", "POST", "/api/user/teams/preview",
           token=u4, body={"line": "global", "traffic_gb": True, "months": 1})
    s.case("traffic-u4", "GET", "/api/user/traffic", token=u4)
    s.case("traffic-u5", "GET", "/api/user/traffic", token=u5)
    s.case("traffic-u6", "GET", "/api/user/traffic", token=u6)

    # ---------- 管理端经济面 ----------
    s.case("adm-invitations", "GET", "/api/admin/economy/invitations", token=adm)
    s.case("adm-invitations-f", "GET", "/api/admin/economy/invitations?inviter_id=4", token=adm)
    s.case("adm-settings-get", "GET", "/api/admin/economy/settings", token=adm)
    s.case("adm-settings-put", "PUT", "/api/admin/economy/settings", token=adm,
           body={"settings": {"wallet_topup_cny_rate": 7.5,
                              "wallet_min_topup_amount": 200,
                              "payment_partner_key": "******",
                              "unknown_key": 1}})
    s.case("adm-settings-put-bad", "PUT", "/api/admin/economy/settings", token=adm,
           body={"settings": {"wallet_topup_cny_rate": "abc"}})
    s.case("adm-settings-get2", "GET", "/api/admin/economy/settings", token=adm)
    s.case("adm-hotlink-get", "GET", "/api/admin/hotlink-config", token=adm)
    s.case("adm-hotlink-put", "PUT", "/api/admin/hotlink-config", token=adm,
           body={"allowed_referers": "b.example.com, example.com", "play_sign_ttl": 1200})
    s.case("adm-items-get", "GET", "/api/admin/items-dedup-cache-config", token=adm)
    s.case("adm-items-put-bad", "PUT", "/api/admin/items-dedup-cache-config",
           token=adm, body={"ttl_seconds": 5})
    s.case("adm-items-put", "PUT", "/api/admin/items-dedup-cache-config",
           token=adm, body={"ttl_seconds": 120, "max_entries": 3000})
    s.case("adm-transfer-get", "GET", "/api/admin/transfer-config", token=adm)
    s.case("adm-transfer-put-bad", "PUT", "/api/admin/transfer-config",
           token=adm, body={"transfer_paused_categories": "not-json"})
    s.case("adm-transfer-put", "PUT", "/api/admin/transfer-config",
           token=adm, body={"transfer_cross_lane_concurrency": 4, "transfer_fast_lane_concurrency": 16})
    s.case("adm-mount-get", "GET", "/api/admin/mount-serving-config", token=adm)
    s.case("adm-mount-put", "PUT", "/api/admin/mount-serving-config",
           token=adm, body={"mount_ids": [1, 2], "local_roots": "1=/mnt/a"})
    s.case("adm-mount-put-bad", "PUT", "/api/admin/mount-serving-config",
           token=adm, body={"mount_ids": "x"})
    s.case("adm-delivery-get", "GET", "/api/admin/delivery-plan-config", token=adm)
    s.case("adm-delivery-put", "PUT", "/api/admin/delivery-plan-config",
           token=adm, body={"ttl_sec": 60})
    s.case("adm-driveapi-get", "GET", "/api/admin/drive-api-config", token=adm)
    s.case("adm-driveapi-put", "PUT", "/api/admin/drive-api-config",
           token=adm, body={"qps": 12.5})
    s.case("adm-driveapi-put-clamp", "PUT", "/api/admin/drive-api-config",
           token=adm, body={"qps": 99})
    s.case("adm-econ-stats", "GET", "/api/admin/economy/stats", token=adm)
    s.case("adm-user-detail", "GET", "/api/admin/users/4", token=adm)
    s.case("adm-user-detail-404", "GET", "/api/admin/users/999", token=adm)
    s.case("adm-stats-trend", "GET", "/api/admin/stats/trend?days=7", token=adm)
    s.case("adm-stats-trend-clamp", "GET", "/api/admin/stats/trend?days=365", token=adm)
    s.case("adm-econ-subs", "GET", "/api/admin/economy/subscriptions", token=adm)
    s.case("adm-econ-subs-active", "GET", "/api/admin/economy/subscriptions?status=active", token=adm)
    s.case("adm-econ-subs-expiring", "GET", "/api/admin/economy/subscriptions?status=expiring", token=adm)
    s.case("adm-econ-plans", "GET", "/api/admin/economy/plans", token=adm)
    s.case("adm-econ-plans-all", "GET", "/api/admin/economy/plans?realm_id=0", token=adm)
    s.case("adm-econ-orders", "GET", "/api/admin/economy/orders", token=adm)
    s.case("adm-econ-orders-search", "GET", "/api/admin/economy/orders?search=ord-00", token=adm)
    s.case("adm-wallet-balance", "GET", "/api/admin/economy/wallet/balance?user_id=4", token=adm)
    s.case("adm-wallet-balance-missing", "GET", "/api/admin/economy/wallet/balance", token=adm)
    s.case("adm-wallet-balance-404", "GET", "/api/admin/economy/wallet/balance?user_id=999", token=adm)
    s.case("adm-wallet-ledger", "GET", "/api/admin/economy/wallet/ledger?user_id=4", token=adm)
    s.case("adm-wallet-ledger-kind", "GET", "/api/admin/economy/wallet/ledger?user_id=4&kind=topup", token=adm)
    s.case("adm-wallet-ledger-baddate", "GET", "/api/admin/economy/wallet/ledger?user_id=4&start=xx", token=adm)
    s.case("adm-wallet-settings-get", "GET", "/api/admin/economy/wallet/settings", token=adm)
    s.case("adm-wallet-settings-post", "POST", "/api/admin/economy/wallet/settings",
           token=adm, body={"settings": {"wallet_topup_fee_pct": 5}})
    s.case("adm-wallet-settings-bad", "POST", "/api/admin/economy/wallet/settings",
           token=adm, body={"settings": {"bogus_key": 1}})
    s.case("adm-rebate-reversals", "GET", "/api/admin/economy/wallet/rebate-reversals", token=adm)
    s.case("adm-rebate-reversals-owed", "GET", "/api/admin/economy/wallet/rebate-reversals?status=owed", token=adm)
    s.case("adm-coupon-settings-get", "GET", "/api/admin/economy/coupons/settings", token=adm)
    s.case("adm-coupon-settings-put", "PUT", "/api/admin/economy/coupons/settings",
           token=adm, body={"reserve_hours": 72})
    s.case("adm-coupon-settings-put-bad", "PUT", "/api/admin/economy/coupons/settings",
           token=adm, body={"reserve_hours": 721})
    s.case("adm-coupon-usages", "GET", "/api/admin/economy/coupons/usages", token=adm)
    s.case("adm-coupon-usages-byid", "GET", "/api/admin/economy/coupons/1/usages", token=adm)
    s.case("adm-coupons-list", "GET", "/api/admin/economy/coupons", token=adm)
    s.case("adm-coupons-list-f", "GET", "/api/admin/economy/coupons?kind=subscription&search=save", token=adm)
    s.case("adm-refunds", "GET", "/api/admin/economy/refunds", token=adm)
    s.case("adm-reminders", "GET", "/api/admin/economy/expiry-reminders", token=adm)

    # ---------- 邀请管理 / 福利 / 追更 ----------
    s.case("adm-invite-overview", "GET", "/api/admin/invite/overview", token=adm)
    s.case("adm-invite-rebates", "GET", "/api/admin/invite/rebates", token=adm)
    s.case("adm-invite-rebates-p", "GET", "/api/admin/invite/rebates?status=pending", token=adm)
    s.case("adm-invite-promoters", "GET", "/api/admin/invite/promoters", token=adm)
    s.case("adm-invite-promoters-sort", "GET", "/api/admin/invite/promoters?sort=invited_count&order=asc", token=adm)
    s.case("adm-invite-promoters-export", "GET", "/api/admin/invite/promoters/export", token=adm)
    s.case("adm-invite-trialcodes", "GET", "/api/admin/invite/trial-codes", token=adm)
    s.case("adm-invite-trialcodes-exp", "GET", "/api/admin/invite/trial-codes?status=expired", token=adm)
    s.case("adm-invite-trialpolicy", "GET", "/api/admin/invite/trial-policy", token=adm)
    s.case("adm-welfare-get", "GET", "/api/admin/welfare/config", token=adm)
    s.case("adm-welfare-put-bad", "PUT", "/api/admin/welfare/config", token=adm,
           body={"bot_leave_action": "kick"})
    s.case("adm-welfare-put", "PUT", "/api/admin/welfare/config", token=adm,
           body={"recharge_ratio": 2.0, "unknown_x": 1})
    s.case("adm-welfare-get2", "GET", "/api/admin/welfare/config", token=adm)
    s.case("adm-follows", "GET", "/api/admin/series-follows", token=adm)
    s.case("adm-follows-active", "GET", "/api/admin/series-follows?status=active", token=adm)
    s.case("adm-follows-q", "GET", "/api/admin/series-follows?q=" + urllib.parse.quote("剧集"), token=adm)
    s.case("adm-follows-bad", "GET", "/api/admin/series-follows?status=bogus", token=adm)

    # ---------- 管理端团队 / 代理 / 观测 ----------
    s.case("adm-teams-config", "GET", "/api/admin/teams/config", token=adm)
    s.case("adm-teams-list", "GET", "/api/admin/teams", token=adm)
    s.case("adm-teams-list-q", "GET", "/api/admin/teams?q=" + urllib.parse.quote("一队"), token=adm)
    s.case("adm-team-detail", "GET", "/api/admin/teams/1", token=adm)
    s.case("adm-team-detail-404", "GET", "/api/admin/teams/999", token=adm)
    s.case("adm-agent-levels", "GET", "/api/admin/agents/levels", token=adm)
    s.case("adm-agents-list", "GET", "/api/admin/agents", token=adm)
    s.case("adm-agent-ledger", "GET", "/api/admin/agents/1/ledger", token=adm)
    s.case("adm-agent-ledger-404", "GET", "/api/admin/agents/999/ledger", token=adm)
    s.case("adm-agent-purchases", "GET", "/api/admin/agents/1/purchases", token=adm)
    s.case("adm-agent-sales", "GET", "/api/admin/agents/1/sales", token=adm)
    s.case("adm-agents-sales-all", "GET", "/api/admin/agents/sales/all", token=adm)
    s.case("adm-agent-overview", "GET", "/api/admin/agents/overview/stats", token=adm)
    s.case("adm-quota", "GET", "/api/admin/quota-dashboard", token=adm)
    s.case("adm-stats-overview", "GET", "/api/admin/stats/overview", token=adm)
    s.case("adm-stats-playback", "GET", "/api/admin/stats/playback", token=adm)
    s.case("adm-sa-status", "GET", "/api/admin/gdrive/sa-status", token=adm,
           derive=derive_sa_status)
    s.case("adm-stats-as-user", "GET", "/api/admin/economy/stats", token=u4)

    s.cases.append({"name": "zz_snapshot", "status": 200,
                    "body": snapshot(s), "derived": None})
    with open(args.out, "w") as f:
        json.dump({"cases": s.cases}, f, ensure_ascii=False, default=str)
    print(f"driver done: {len(s.cases)} cases -> {args.out}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
