"""S7 对拍 driver：账本核心写面同一用例序列双跑 py harness
（18121）与 Go cmd/biz（18122），每例收集 {status, body, derived}。
支付回调签名在 driver 内按易支付口径现算（密钥为种子夹具值）。
随机输出（订单号/生成码）按形状对拍，终态以 DB 快照逐行核。

用法：driver.py --base http://127.0.0.1:18121 \
  --db postgresql://.../biz_parity7_py --out result.json
环境：SA_FIX_DIR（sa-rotate 夹具目录，读 conf/state 做 derived）。
"""
import argparse
import hashlib
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request

import psycopg2
import psycopg2.extras

PAY_KEY = "secretkey123"
PAY_PID = "2088"


def yipay_sign(params):
    items = [(k, v) for k, v in params.items()
             if k not in ("sign", "sign_type") and v not in (None, "")]
    items.sort(key=lambda kv: kv[0])
    raw = "&".join(f"{k}={v}" for k, v in items) + PAY_KEY
    return hashlib.md5(raw.encode()).hexdigest()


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
                    return resp.status, _norm500(resp.status,
                                                 json.loads(raw))
                except ValueError:
                    return resp.status, _norm500(resp.status,
                                                 {"__raw__": raw})
        except urllib.error.HTTPError as e:
            raw = e.read().decode()
            try:
                return e.code, _norm500(e.code, json.loads(raw))
            except ValueError:
                return e.code, _norm500(e.code, {"__raw__": raw})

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
        "admin_logs": "SELECT admin_user_id, action, target_type, target_id, CASE WHEN action = 'economy_create_coupons' THEN (details::jsonb - 'codes')::json ELSE details END AS details FROM admin_logs ORDER BY id",
        "system_configs": "SELECT key, value FROM system_configs WHERE key <> 'wallet_topup_rate_fetched_at' ORDER BY key",
        "web_users": "SELECT id, username, is_active, parent_user_id FROM web_users ORDER BY id",
        "user_wallet_balances": "SELECT user_id, balance FROM user_wallet_balances ORDER BY user_id",
        "wallet_ledger": "SELECT id, user_id, kind, amount, balance_after, CASE WHEN ref_id IS NULL THEN NULL ELSE regexp_replace(ref_id, '(RB|WT)[0-9A-F]{8,}', '<gen>', 'g') END AS ref_id, note, operator_id, CASE WHEN idempotency_key IS NULL THEN NULL ELSE regexp_replace(idempotency_key, '(RB|WT)[0-9A-F]{8,}', '<gen>', 'g') END AS idempotency_key, CASE WHEN id <= 4 THEN prev_hash ELSE '<hash>' END AS prev_hash, CASE WHEN id <= 4 THEN record_hash ELSE '<hash>' END AS record_hash FROM wallet_ledger ORDER BY id",
        "user_subscriptions": "SELECT id, user_id, plan_id, realm_id, status, auto_renew, start_date, end_date FROM user_subscriptions ORDER BY id",
        "subscription_orders": "SELECT id, CASE WHEN order_id LIKE 'RB%' THEN '<gen>' ELSE order_id END AS order_id, user_id, plan_id, item_name, amount, list_price, discount_amount, payment_method, status, subscription_id, days_granted, coupon_usage_id, refund_reason FROM subscription_orders ORDER BY id",
        "wallet_topup_orders": "SELECT id, CASE WHEN order_no LIKE 'WT%' THEN '<gen>' ELSE order_no END AS order_no, user_id, amount_usd_fen, amount_cny_fen, credit_usd_fen, rate_snapshot, fee_pct_snapshot, payment_method, status, trade_no FROM wallet_topup_orders ORDER BY id",
        "registration_codes": "SELECT id, CASE WHEN id <= 413 THEN code ELSE '<gen>' END AS code, code_type, source, reward_type, balance_value, discount_pct, days, target_username, CASE WHEN id <= 413 THEN batch_id ELSE '<gen>' END AS batch_id, agent_id, agent_purchase_id, max_uses, use_count, is_active, used_by, created_by FROM registration_codes ORDER BY id",
        "code_redemptions": "SELECT id, code_kind, code_id, user_id FROM code_redemptions ORDER BY id",
        "code_batch_claims": "SELECT id, batch_id, user_id, code_id FROM code_batch_claims ORDER BY id",
        "coupon_codes": "SELECT id, CASE WHEN id <= 4 THEN code ELSE '<gen>' END AS code, kind, discount_type, value, min_amount, max_discount, realm_id, plan_id, max_uses, use_count, per_user_limit, is_active, note FROM coupon_codes ORDER BY id",
        "coupon_usages": "SELECT id, coupon_id, user_id, order_id, kind, status, list_price, discount_amount, paid_amount FROM coupon_usages ORDER BY id",
        "exchange_discount_credits": "SELECT id, user_id, exchange_code_id, discount_pct, status, used_order_id FROM exchange_discount_credits ORDER BY id",
        "invite_rebate_accruals": "SELECT id, inviter_id, invitee_id, source, CASE WHEN source_ref LIKE 'RB%' OR source_ref LIKE 'WT%' THEN '<gen>' ELSE source_ref END AS source_ref, paid_amount, rebate_amount, percent, status, reversal_owed FROM invite_rebate_accruals ORDER BY id",
        "invite_promoter_profiles": "SELECT user_id, rebate_percent_override, is_disabled, note, updated_by FROM invite_promoter_profiles ORDER BY user_id",
        "agents": "SELECT id, user_id, level_id, balance, is_active, note FROM agents ORDER BY id",
        "agent_levels": "SELECT id, name, discount_rate, sort_order, is_active FROM agent_levels ORDER BY id",
        "agent_balance_logs": "SELECT id, agent_id, kind, amount, balance_after, note, operator_id, ref_id FROM agent_balance_logs ORDER BY id",
        "agent_purchases": "SELECT id, agent_id, plan_id, plan_name, realm_id, code_type, quantity, face_value, discount_rate, unit_cost, total_cost FROM agent_purchases ORDER BY id",
        "agent_sales": "SELECT id, agent_id, code_id, purchase_id, buyer_user_id, face_value, unit_cost FROM agent_sales ORDER BY id",
        "teams": "SELECT id, name, owner_id, status, plan_line, plan_traffic_gb, plan_member_limit, plan_streams, plan_price_fen, plan_period_anchor_day FROM teams ORDER BY id",
        "team_members": "SELECT id, team_id, user_id, role FROM team_members ORDER BY id",
        "team_orders": "SELECT id, order_id, user_id, team_id, line, traffic_gb, months, streams, list_price_fen, credit_fen, amount_fen, status, idempotency_key FROM team_orders ORDER BY id",
        "invite_trial_codes": "SELECT id, CASE WHEN id <= 4 THEN code ELSE '<gen>' END AS code, creator_id, plan_id, days, status, used_by FROM invite_trial_codes ORDER BY id",
        "invite_trial_grants": "SELECT id, inviter_id, invitee_id, days, realm_id, code_id FROM invite_trial_grants ORDER BY id",
        "invitation_codes": "SELECT id, user_id, CASE WHEN id <= 2 THEN code ELSE '<gen>' END AS code, is_active, use_count FROM invitation_codes ORDER BY id",
        "user_traffic_exchange_logs": "SELECT id, user_id, kind, days_deducted, bytes_credited, quota_base_bytes, quota_pct, subscription_id, idempotency_key FROM user_traffic_exchange_logs ORDER BY id",
        "emby_series_follows": "SELECT id, user_id, series_item_id, status FROM emby_series_follows ORDER BY id",
        "subscription_reminders": "SELECT id, subscription_id, user_id, realm_id, kind FROM subscription_reminders ORDER BY id",
        "station_messages": "SELECT id, from_user_id, to_user_id, title, content, message_type, related_id FROM station_messages ORDER BY id",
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


GEN_CODE = re.compile(r"^[A-Z0-9\-]{4,64}$")


def _norm500(status, body):
    # 两侧框架的 500 响应体形态不同（FastAPI 纯文本 vs Go JSON），
    # 只对「确实 500 了」这一行为事实对拍，状态由快照兜底。
    if status >= 500:
        return {"__error__": status}
    return body


def shape_code(resp, key="code"):
    if isinstance(resp, dict) and isinstance(resp.get(key), str):
        resp = dict(resp)
        resp[key] = "<gen>" if GEN_CODE.match(resp[key]) else resp[key]
    return resp


def derive_order_row(side, st, resp):
    oid = resp.get("order_id") if isinstance(resp, dict) else None
    rows = side.q("SELECT status, amount, list_price, discount_amount, "
                  "days_granted FROM subscription_orders WHERE order_id=%s",
                  (oid,))
    return {"order": rows[0] if rows else None}


def derive_sa_rotate(side, st, resp):
    fix = os.environ.get("SA_FIX_DIR", "")
    out = {}
    for label, path in (("conf", os.path.join(fix, "rclone.conf")),
                        ("state", os.path.join(fix, ".sa_rotation.json"))):
        try:
            with open(path) as f:
                out[label] = f.read()
        except OSError as e:
            out[label] = f"<error {e}>"
    if isinstance(resp, dict) and isinstance(resp.get("sa_file"), str):
        resp["sa_file"] = "<sa-path>" if resp["sa_file"].endswith(
            "sa-001.json") else resp["sa_file"]
    return out


def shape_agent_purchase(r):
    if not isinstance(r, dict):
        return r
    r = dict(r)
    codes = []
    for c in r.get("codes") or []:
        c = dict(c)
        if isinstance(c.get("code"), str):
            c["code"] = "<gen>" if GEN_CODE.match(c["code"]) else c["code"]
        codes.append(c)
    r["codes"] = codes
    return r


def shape_trial_generate(r):
    if not isinstance(r, dict):
        return r
    r = dict(r)
    code = r.get("code")
    if isinstance(code, dict):
        code = dict(code)
        if isinstance(code.get("code"), str):
            code["code"] = "<gen>" if GEN_CODE.match(
                code["code"]) else code["code"]
        if isinstance(code.get("link_path"), str):
            code["link_path"] = "/login?trial=<gen>"
        r["code"] = code
    return r


def shape_member_create(r):
    if not isinstance(r, dict):
        return r
    r = dict(r)
    if isinstance(r.get("public_id"), str):
        r["public_id"] = "<gen>"
    return r


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True)
    ap.add_argument("--db", required=True)
    ap.add_argument("--out", required=True)
    args = ap.parse_args()

    s = Side(args.base, args.db)
    adm = s.login("admin1", "admin-pass-1")
    u4 = s.login("user1", "user-pass-1")
    u5 = s.login("user2", "user-pass-2")
    u6 = s.login("user3", "user-pass-3")
    sub = s.login("subkid", "sub-pass-1")

    # ---------- 管理调账（先行，后续用例依赖余额） ----------
    s.case("adm-adjust-u5", "POST", "/api/admin/economy/wallet/adjust",
           token=adm, body={"user_id": 5, "amount": "200.00",
                            "reason": "对拍充值"})
    s.case("adm-adjust-u6", "POST", "/api/admin/economy/wallet/adjust",
           token=adm, body={"user_id": 6, "amount": "150.00",
                            "reason": "对拍充值"})
    s.case("adm-adjust-bad", "POST", "/api/admin/economy/wallet/adjust",
           token=adm, body={"user_id": 5, "amount": "xx", "reason": "坏"})
    s.case("adm-adjust-nouser", "POST", "/api/admin/economy/wallet/adjust",
           token=adm, body={"user_id": 999, "amount": "1.00",
                            "reason": "无此人"})

    # ---------- 我的订阅 ----------
    s.case("plans-public", "GET", "/api/user/subscription-plans")
    s.case("plans-public-realm0", "GET",
           "/api/user/subscription-plans?realm_id=0")
    s.case("my-subs", "GET", "/api/user/subscriptions", token=u4)
    s.case("my-subs-records", "GET", "/api/user/subscriptions/records",
           token=u4)
    s.case("my-sub-autorenew-on", "POST",
           "/api/user/subscriptions/1/auto-renew", token=u4,
           body={"enabled": True})
    s.case("my-sub-cancel", "POST", "/api/user/subscriptions/4/cancel",
           token=u4)
    s.case("my-sub-cancel-again", "POST",
           "/api/user/subscriptions/4/cancel", token=u4)
    s.case("my-sub-autorenew-cancelled", "POST",
           "/api/user/subscriptions/4/auto-renew", token=u4,
           body={"enabled": True})
    s.case("my-sub-cancel-other", "POST",
           "/api/user/subscriptions/2/cancel", token=u4)

    # ---------- 易支付下单 + 回调 ----------
    st, raw_created = s.req("POST", "/api/user/economy/payment/order",
                            token=u5, body={"kind": "subscription",
                                            "item_id": 1, "months": 1,
                                            "payment_method": "alipay"})
    order_id = raw_created.get("order_id")
    picked = {k: raw_created.get(k) for k in (
        "success", "amount", "list_price", "discount_amount",
        "member_discount_pct", "member_discount_amount", "coupon_code",
        "exchange_discount_pct", "message")}
    s.cases.append({"name": "pay-create", "status": st, "body": picked,
                    "derived": derive_order_row(s, st, raw_created)})
    s.case("pay-create-badkind", "POST",
           "/api/user/economy/payment/order", token=u5,
           body={"kind": "recharge", "item_id": 1})
    s.case("pay-create-plan404", "POST",
           "/api/user/economy/payment/order", token=u5,
           body={"kind": "subscription", "item_id": 999})

    def notify_params(oid, money, status="TRADE_SUCCESS", sign=None):
        p = {"pid": PAY_PID, "trade_no": "T20260101001",
             "out_trade_no": oid, "type": "alipay",
             "name": "订阅购买 - Global 国际版", "money": money,
             "trade_status": status, "sign_type": "MD5"}
        p["sign"] = sign if sign is not None else yipay_sign(p)
        return "/api/user/economy/payment/notify?" + urllib.parse.urlencode(p)

    s.case("pay-notify-forged", "GET",
           notify_params(order_id, "120.00", sign="0" * 32))
    s.case("pay-notify-ok", "GET", notify_params(order_id, "120.00"))
    s.case("pay-notify-replay", "GET", notify_params(order_id, "120.00"))
    _, raw2 = s.req("POST", "/api/user/economy/payment/order", token=u5,
                    body={"kind": "subscription", "item_id": 2,
                          "months": 1, "payment_method": "alipay"})
    order2 = raw2.get("order_id")
    s.case("pay-notify-wrongmoney", "GET",
           notify_params(order2, "999.00"))
    s.case("pay-notify-notsuccess", "GET",
           notify_params(order2, "360.00", status="WAIT_BUYER_PAY"))
    s.case("pay-return", "GET",
           "/api/user/economy/payment/return?order_id=" + str(order_id))

    # ---------- 充值下单 + 回调 ----------
    st, raw_top = s.req("POST", "/api/user/wallet/topup/orders",
                        token=u5, body={"amount_usd": "10.00",
                                        "payment_method": "alipay"})
    top_no = raw_top.get("order_no")
    top_cny = raw_top.get("amount_cny")
    picked = {k: raw_top.get(k) for k in (
        "ok", "amount_usd", "amount_usd_fen", "amount_cny",
        "amount_cny_fen", "credit_usd", "rate", "fee_pct", "message")}
    s.cases.append({"name": "topup-create", "status": st, "body": picked,
                    "derived": None})
    s.case("topup-create-small", "POST", "/api/user/wallet/topup/orders",
           token=u5, body={"amount_usd": "0.50"})
    s.case("topup-create-badfmt", "POST", "/api/user/wallet/topup/orders",
           token=u5, body={"amount_usd": "abc"})
    s.case("topup-create-3dp", "POST", "/api/user/wallet/topup/orders",
           token=u5, body={"amount_usd": "1.005"})

    def topup_notify_params(oid, money, sign=None):
        p = {"pid": PAY_PID, "trade_no": "T20260101002",
             "out_trade_no": oid, "type": "alipay", "name": "钱包充值",
             "money": money, "trade_status": "TRADE_SUCCESS",
             "sign_type": "MD5"}
        p["sign"] = sign if sign is not None else yipay_sign(p)
        return "/api/user/wallet/topup/notify?" + urllib.parse.urlencode(p)

    s.case("topup-notify-forged", "GET",
           topup_notify_params(top_no, top_cny, sign="f" * 32))
    s.case("topup-notify-ok", "GET", topup_notify_params(top_no, top_cny))
    s.case("topup-notify-replay", "GET",
           topup_notify_params(top_no, top_cny))

    # ---------- 钱包余额购订阅 ----------
    s.case("paysub-insufficient", "POST",
           "/api/user/wallet/pay-subscription", token=u6,
           body={"plan_id": 1, "idempotency_key": "ps-ins-1"})
    s.case("paysub-free", "POST", "/api/user/wallet/pay-subscription",
           token=u5, body={"plan_id": 4, "idempotency_key": "ps-free-1"})
    s.case("paysub-free-replay", "POST",
           "/api/user/wallet/pay-subscription", token=u5,
           body={"plan_id": 4, "idempotency_key": "ps-free-1"})
    s.case("paysub-u5-plan1", "POST", "/api/user/wallet/pay-subscription",
           token=u5, body={"plan_id": 1, "months": 1,
                           "idempotency_key": "ps-u5-1"})
    s.case("paysub-u5-replay", "POST", "/api/user/wallet/pay-subscription",
           token=u5, body={"plan_id": 1, "months": 1,
                           "idempotency_key": "ps-u5-1"})
    s.case("paysub-coupon-limit", "POST",
           "/api/user/wallet/pay-subscription", token=u4,
           body={"plan_id": 1, "coupon_code": "SAVE10",
                 "idempotency_key": "ps-u4-c1"})
    s.case("paysub-plan404", "POST", "/api/user/wallet/pay-subscription",
           token=u5, body={"plan_id": 999, "idempotency_key": "ps-404"})
    s.case("paysub-subkid", "POST", "/api/user/wallet/pay-subscription",
           token=sub, body={"plan_id": 1, "idempotency_key": "ps-sub-1"})

    # ---------- 兑换码 ----------
    s.case("preview-balance", "POST",
           "/api/user/membership/redeem/preview", token=u5,
           body={"code": "BALCODE10"})
    s.case("preview-discount", "POST",
           "/api/user/membership/redeem/preview", token=u5,
           body={"code": "DISC85"})
    s.case("preview-unknown", "POST",
           "/api/user/membership/redeem/preview", token=u5,
           body={"code": "NOPE123"})
    s.case("preview-invite", "POST",
           "/api/user/membership/redeem/preview", token=u5,
           body={"code": "INVU4X"})
    s.case("preview-coupon", "POST",
           "/api/user/membership/redeem/preview", token=u5,
           body={"code": "SAVE10"})
    s.case("redeem-balance", "POST", "/api/user/membership/redeem",
           token=u5, body={"code": "BALCODE10"})
    s.case("redeem-sub", "POST", "/api/user/membership/redeem",
           token=u5, body={"code": "SUBCODE30"})
    s.case("redeem-discount", "POST", "/api/user/membership/redeem",
           token=u5, body={"code": "DISC85"})
    s.case("redeem-named-other", "POST", "/api/user/membership/redeem",
           token=u4, body={"code": "NAMEDU2"})
    s.case("redeem-named-ok", "POST", "/api/user/membership/redeem",
           token=u5, body={"code": "NAMEDU2"})
    s.case("redeem-regonly", "POST", "/api/user/membership/redeem",
           token=u5, body={"code": "REGONLY1"})
    s.case("redeem-batch-a", "POST", "/api/user/membership/redeem",
           token=u5, body={"code": "BATCHA1"})
    s.case("redeem-batch-b", "POST", "/api/user/membership/redeem",
           token=u5, body={"code": "BATCHB1"})
    s.case("redeem-whitelist", "POST", "/api/user/membership/redeem",
           token=u5, body={"code": "WHITE1"})
    s.case("redeem-balance-again", "POST", "/api/user/membership/redeem",
           token=u5, body={"code": "BALCODE10"})
    s.case("redeem-expired", "POST", "/api/user/membership/redeem",
           token=u5, body={"code": "EXPCODE1"})
    s.case("redeem-usedup", "POST", "/api/user/membership/redeem",
           token=u5, body={"code": "USEDUP1"})
    s.case("wallet-redeem-notbalance", "POST", "/api/user/wallet/redeem",
           token=u5, body={"code": "SUBFORWALLET"})
    s.case("wallet-redeem-ok", "POST", "/api/user/wallet/redeem",
           token=u5, body={"code": "WALLETC1"})
    s.case("gift-create", "POST", "/api/user/wallet/gift-codes",
           token=u4, body={"amount": "5.00", "valid_days": 3},
           pick=lambda r: shape_code(r))
    s.case("gift-create-baddays", "POST", "/api/user/wallet/gift-codes",
           token=u4, body={"amount": "5.00", "valid_days": 9})
    s.case("gift-create-over", "POST", "/api/user/wallet/gift-codes",
           token=u6, body={"amount": "9999.00", "valid_days": 3})

    # ---------- 流量 ----------
    s.case("traffic-exchange", "POST", "/api/user/traffic/exchange",
           token=u4, body={"package": "half",
                           "idempotency_key": "tx-half-1"})
    s.case("traffic-exchange-replay", "POST",
           "/api/user/traffic/exchange", token=u4,
           body={"package": "half", "idempotency_key": "tx-half-1"})
    s.case("traffic-exchange-badpkg", "POST",
           "/api/user/traffic/exchange", token=u4,
           body={"package": "nope", "idempotency_key": "tx-nope-1"})
    s.case("traffic-buy", "POST", "/api/user/traffic/buy-balance",
           token=u5, body={"gb": 100, "idempotency_key": "tb-100-1"})
    s.case("traffic-buy-replay", "POST", "/api/user/traffic/buy-balance",
           token=u5, body={"gb": 100, "idempotency_key": "tb-100-1"})
    s.case("traffic-buy-small", "POST", "/api/user/traffic/buy-balance",
           token=u5, body={"gb": 50, "idempotency_key": "tb-50-1"})

    # ---------- 邀请（用户面） ----------
    s.case("trial-generate", "POST", "/api/user/invite/trial-codes",
           token=u4, body={}, pick=shape_trial_generate)
    s.case("trial-claim-self", "POST", "/api/user/invite/trial-codes/claim",
           token=u4, body={"code": "TRIAL1"})
    s.case("trial-claim", "POST", "/api/user/invite/trial-codes/claim",
           token=u6, body={"code": "TRIAL1"})
    s.case("trial-claim-again", "POST",
           "/api/user/invite/trial-codes/claim", token=u6,
           body={"code": "TRIAL1"})
    s.case("trial-claim-404", "POST", "/api/user/invite/trial-codes/claim",
           token=u6, body={"code": "TRIALZZZ"})
    s.case("mycode-regenerate", "POST",
           "/api/user/invite/my-code/regenerate", token=u5,
           pick=lambda r: shape_code(r))

    # ---------- 代理进货 ----------
    s.case("agent-purchase", "POST", "/api/user/agent/purchase",
           token=u5, body={"plan_id": 1, "quantity": 2},
           pick=shape_agent_purchase)
    s.case("agent-purchase-notagent", "POST", "/api/user/agent/purchase",
           token=u4, body={"plan_id": 1, "quantity": 1})
    s.case("agent-purchase-badqty", "POST", "/api/user/agent/purchase",
           token=u5, body={"plan_id": 1, "quantity": 0})

    # ---------- 团队（用户面） ----------
    s.case("teams-member-create", "POST", "/api/user/teams/members",
           pick=shape_member_create,
           token=u4, body={"username": "teammate1",
                           "password": "team-pass-1"})
    s.case("teams-member-dup", "POST", "/api/user/teams/members",
           token=u4, body={"username": "teammate1",
                           "password": "team-pass-1"})
    s.case("teams-member-badname", "POST", "/api/user/teams/members",
           token=u4, body={"username": "ab", "password": "team-pass-1"})
    s.case("teams-member-weakpw", "POST", "/api/user/teams/members",
           token=u4, body={"username": "teammate2", "password": "123"})
    s.case("teams-purchase-u5", "POST",
           "/api/user/teams/purchase", token=u5,
           body={"line": "global", "traffic_gb": 10000, "months": 1,
                 "idempotency_key": "tm-u5-1"})
    s.case("teams-purchase-u6", "POST", "/api/user/teams/purchase",
           token=u6, body={"line": "global", "traffic_gb": 10000,
                           "months": 1, "idempotency_key": "tm-u6-1"})
    s.case("teams-purchase-replay", "POST", "/api/user/teams/purchase",
           token=u6, body={"line": "global", "traffic_gb": 10000,
                           "months": 1, "idempotency_key": "tm-u6-1"})
    s.case("teams-purchase-badline", "POST", "/api/user/teams/purchase",
           token=u6, body={"line": "mars", "traffic_gb": 10000,
                           "months": 1, "idempotency_key": "tm-u6-2"})
    s.case("teams-rename", "PUT", "/api/user/teams/name", token=u4,
           body={"name": "王牌一队"})
    s.case("teams-member-remove", "DELETE", "/api/user/teams/members/9",
           token=u4)
    s.case("teams-member-remove-404", "DELETE",
           "/api/user/teams/members/999", token=u4)

    # ---------- 追剧订阅（用户面） ----------
    s.case("follows-list", "GET", "/api/user/series-follows", token=u4)
    s.case("follows-subscribe-again", "POST", "/api/user/series-follows",
           token=u4, body={"series_item_id": 2})
    s.case("follows-subscribe-movie", "POST", "/api/user/series-follows",
           token=u4, body={"series_item_id": 1})
    s.case("follows-subscribe-404", "POST", "/api/user/series-follows",
           token=u4, body={"series_item_id": 999})
    s.case("follows-unsubscribe", "DELETE", "/api/user/series-follows/2",
           token=u4)
    s.case("follows-unsubscribe-again", "DELETE",
           "/api/user/series-follows/2", token=u4)

    # ---------- 管理端订单 / 返利 ----------
    s.case("adm-order-close", "POST",
           "/api/admin/economy/orders/ord-003/close", token=adm)
    s.case("adm-order-close-again", "POST",
           "/api/admin/economy/orders/ord-003/close", token=adm)
    s.case("adm-order-close-paid", "POST",
           "/api/admin/economy/orders/ord-001/close", token=adm)
    s.case("adm-order-markpaid", "POST",
           "/api/admin/economy/orders/ord-007/mark-paid", token=adm)
    s.case("adm-order-markpaid-again", "POST",
           "/api/admin/economy/orders/ord-007/mark-paid", token=adm)
    s.case("adm-order-refund", "POST",
           "/api/admin/economy/orders/ord-002/refund", token=adm,
           body={"reason": "对拍退款"})
    s.case("adm-order-refund-again", "POST",
           "/api/admin/economy/orders/ord-002/refund", token=adm,
           body={"reason": "对拍退款"})
    s.case("adm-order-refund-pending", "POST",
           "/api/admin/economy/orders/ord-005/refund", token=adm, body={})
    s.case("adm-rebate-retry", "POST",
           "/api/admin/economy/wallet/rebate-reversals/3/retry",
           token=adm, body={})
    s.case("adm-rebate-retry-again", "POST",
           "/api/admin/economy/wallet/rebate-reversals/3/retry",
           token=adm, body={})
    s.case("adm-rebate-waive", "POST",
           "/api/admin/economy/wallet/rebate-reversals/5/waive",
           token=adm)
    s.case("adm-rebates-settle", "POST", "/api/admin/invite/rebates/settle",
           token=adm)

    # ---------- 管理端套餐 / 优惠券 ----------
    _, newplan = s.case("adm-plan-create", "POST",
                        "/api/admin/economy/plans", token=adm,
                        body={"name": "对拍套餐", "price": 9.99,
                              "duration_days": 30,
                              "entitlements": {
                                  "monthly_traffic_bytes": 1000}})
    newplan_id = newplan.get("id") if isinstance(newplan, dict) else None
    s.case("adm-plan-create-badent", "POST", "/api/admin/economy/plans",
           token=adm, body={"name": "坏权益套餐", "price": 1,
                            "duration_days": 30,
                            "entitlements": {"bogus_key": 1}})
    s.case("adm-plan-update", "PUT", "/api/admin/economy/plans/3",
           token=adm, body={"name": "下架套餐", "price": 999,
                            "duration_days": 30, "is_active": True})
    s.case("adm-plan-delete-soft", "DELETE", "/api/admin/economy/plans/1",
           token=adm)
    s.case("adm-plan-delete-hard", "DELETE",
           f"/api/admin/economy/plans/{newplan_id}", token=adm)
    _, newcoupon = s.case("adm-coupon-create", "POST",
                          "/api/admin/economy/coupons", token=adm,
                          body={"code": "NEWCODE7",
                                "discount_type": "percent", "value": 50,
                                "count": 1})
    newcoupon_id = None
    if isinstance(newcoupon, dict) and newcoupon.get("coupons"):
        newcoupon_id = newcoupon["coupons"][0].get("id")
    s.case("adm-coupon-create-random", "POST",
           "/api/admin/economy/coupons", token=adm,
           body={"count": 2, "discount_type": "fixed", "value": 5},
           pick=lambda r: {"success": r.get("success"),
                           "count": r.get("count"),
                           "codes_shape": all(
                               GEN_CODE.match(c.get("code", ""))
                               for c in r.get("coupons", []))})
    s.case("adm-coupon-create-recharge", "POST",
           "/api/admin/economy/coupons", token=adm,
           body={"kind": "recharge", "discount_type": "percent",
                 "value": 50})
    s.case("adm-coupon-create-dup", "POST", "/api/admin/economy/coupons",
           token=adm, body={"code": "NEWCODE7",
                            "discount_type": "percent", "value": 50})
    s.case("adm-coupon-update", "PUT",
           f"/api/admin/economy/coupons/{newcoupon_id}", token=adm,
           body={"min_amount": 20})
    s.case("adm-coupon-delete-used", "DELETE",
           "/api/admin/economy/coupons/1", token=adm)
    s.case("adm-coupon-delete-ok", "DELETE",
           "/api/admin/economy/coupons/4", token=adm)

    # ---------- 管理端订阅直发 / 延长 ----------
    s.case("adm-grant", "POST", "/api/admin/users/6/subscriptions",
           token=adm, body={"plan_id": 2, "duration_days": 10})
    s.case("adm-grant-nouser", "POST", "/api/admin/users/999/subscriptions",
           token=adm, body={"plan_id": 2, "duration_days": 10})
    s.case("adm-extend", "POST", "/api/admin/subscriptions/2/extend",
           token=adm, body={"days": 5})
    s.case("adm-extend-404", "POST", "/api/admin/subscriptions/999/extend",
           token=adm, body={"days": 5})

    # ---------- 管理端代理 ----------
    _, newlevel = s.case("adm-level-create", "POST",
                         "/api/admin/agents/levels", token=adm,
                         body={"name": "铜牌代理", "discount_rate": 0.95})
    newlevel_id = newlevel.get("level", {}).get("id") \
        if isinstance(newlevel, dict) else None
    s.case("adm-level-dup", "POST", "/api/admin/agents/levels", token=adm,
           body={"name": "铜牌代理", "discount_rate": 0.9})
    s.case("adm-level-badrate", "POST", "/api/admin/agents/levels",
           token=adm, body={"name": "坏率代理", "discount_rate": 1.5})
    s.case("adm-agent-assign", "POST", "/api/admin/agents", token=adm,
           body={"user_id": 3, "level_id": 1})
    s.case("adm-agent-assign-update", "POST", "/api/admin/agents",
           token=adm, body={"user_id": 6, "level_id": 1})
    s.case("adm-agent-assign-nouser", "POST", "/api/admin/agents",
           token=adm, body={"username": "ghost", "level_id": 1})
    s.case("adm-agent-update", "PATCH", "/api/admin/agents/2", token=adm,
           body={"is_active": False})
    s.case("adm-agent-balance", "POST", "/api/admin/agents/1/balance",
           token=adm, body={"amount": "100.25", "note": "对拍补仓"})
    s.case("adm-agent-balance-over", "POST", "/api/admin/agents/1/balance",
           token=adm, body={"amount": "-99999", "note": "扣爆"})
    s.case("adm-level-delete-inuse", "DELETE", "/api/admin/agents/levels/1",
           token=adm)
    s.case("adm-level-delete-ok", "DELETE",
           f"/api/admin/agents/levels/{newlevel_id}", token=adm)

    # ---------- 边界五件 ----------
    s.case("adm-teams-config-put", "PUT", "/api/admin/teams/config",
           token=adm, body={"team_global_min_gb": 10000})
    s.case("adm-teams-config-unknown", "PUT", "/api/admin/teams/config",
           token=adm, body={"bogus_key": 1})
    s.case("adm-teams-config-anchors", "PUT", "/api/admin/teams/config",
           token=adm, body={"team_global_anchors": [
               {"gb": 10000, "per_1000gb_fen": 100},
               {"gb": 20000, "per_1000gb_fen": 98},
               {"gb": 1000000, "per_1000gb_fen": 90}]})
    s.case("adm-team-activate", "POST", "/api/admin/teams/2/activate",
           token=adm)
    s.case("adm-team-activate-again", "POST", "/api/admin/teams/2/activate",
           token=adm)
    s.case("adm-promoter-put", "PUT", "/api/admin/invite/promoters/5",
           token=adm, body={"rebate_percent_override": 12,
                            "is_disabled": False, "note": "对拍推广"})
    s.case("adm-promoter-put-bad", "PUT", "/api/admin/invite/promoters/5",
           token=adm, body={"rebate_percent_override": 101})
    s.case("adm-promoter-put-nouser", "PUT",
           "/api/admin/invite/promoters/999", token=adm,
           body={"rebate_percent_override": 10})
    s.case("adm-trialpolicy-put", "PUT", "/api/admin/invite/trial-policy",
           token=adm, body={"invite_trial_days": 14})
    s.case("adm-reminder-settings", "PUT",
           "/api/admin/economy/expiry-reminders/settings", token=adm,
           body={"settings": {"expiry_reminder_days": "5,2"}})
    s.case("adm-reminder-run-dry", "POST",
           "/api/admin/economy/expiry-reminders/run?dry_run=true",
           token=adm)
    s.case("adm-reminder-run", "POST",
           "/api/admin/economy/expiry-reminders/run", token=adm)
    s.case("adm-reminder-run-again", "POST",
           "/api/admin/economy/expiry-reminders/run", token=adm)
    s.case("adm-follow-cancel", "POST",
           "/api/admin/series-follows/3/cancel", token=adm)
    s.case("adm-follow-cancel-again", "POST",
           "/api/admin/series-follows/3/cancel", token=adm)
    s.case("adm-follow-cancel-404", "POST",
           "/api/admin/series-follows/999/cancel", token=adm)
    s.case("adm-sa-rotate", "POST", "/api/admin/gdrive/sa-rotate",
           token=adm, derive=derive_sa_rotate)

    # ---------- 蜜罐（最后：会封号） ----------
    s.case("redeem-honeypot", "POST", "/api/user/membership/redeem",
           token=u6, body={"code": "HONEY-TRAP1"})

    s.cases.append({"name": "zz_snapshot", "status": 200,
                    "body": snapshot(s), "derived": None})
    with open(args.out, "w") as f:
        json.dump({"cases": s.cases}, f, ensure_ascii=False, default=str)
    print(f"driver done: {len(s.cases)} cases -> {args.out}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
