"""G9c 自动续费影子验证比对器（灰度设计稿 §4.6）。

双库终态逐表快照比对（金额/哈希/文案逐字，时间戳 ±180s 容差——
两边履约内部都取墙钟、双跑相差数秒），叠加逐格断言（扣款额、
订单号形态、幂等键、订阅到期推进、失败通知文案、未触发格零
变化），以及两边引擎统计与待发通知清单的逐字比对。

用法：compare.py --go-db postgresql://... --py-db postgresql://... \
  --go-out go.json --py-out py.json --now 2026-12-02T12:00:00
退出码 0 = 全部 PASS。
"""
import argparse
import json
import sys
from datetime import datetime, timedelta
from decimal import Decimal

import psycopg2
import psycopg2.extras

DT_FIELDS = {"start_date", "end_date", "created_at", "updated_at",
             "paid_at", "closed_at", "refunded_at", "sent_at", "read_at"}
DT_TOL = 180  # 秒

TABLES = {
    "user_subscriptions": ["id", "user_id", "plan_id", "realm_id",
                           "start_date", "end_date", "status",
                           "auto_renew", "created_at", "updated_at"],
    "subscription_orders": ["id", "order_id", "user_id", "plan_id",
                            "item_name", "amount", "list_price",
                            "discount_amount", "payment_method", "status",
                            "payment_url", "paid_at", "created_at",
                            "subscription_id", "days_granted", "closed_at",
                            "refunded_at", "refund_reason",
                            "coupon_usage_id"],
    "user_wallet_balances": ["user_id", "balance", "updated_at"],
    "wallet_ledger": ["id", "user_id", "kind", "amount", "balance_after",
                      "ref_id", "note", "operator_id", "idempotency_key",
                      "prev_hash", "record_hash", "created_at"],
    "station_messages": ["id", "from_user_id", "to_user_id", "title",
                         "content", "message_type", "related_id",
                         "is_read", "read_at", "created_at"],
    "subscription_reminders": ["id", "subscription_id", "user_id",
                               "realm_id", "kind", "sent_at"],
    "system_configs": ["key", "value"],
}
ORDER_BY = {t: ("key" if t == "system_configs" else
                "user_id" if t == "user_wallet_balances" else "id")
            for t in TABLES}

failures = []
checks = 0


def check(label, cond, detail=""):
    global checks
    checks += 1
    mark = "PASS" if cond else "FAIL"
    if not cond:
        failures.append(f"{label}: {detail}")
    print(f"[{mark}] {label}" + (f" — {detail}" if detail and not cond
                                  else ""))


def snap(db_url, table):
    conn = psycopg2.connect(db_url)
    try:
        cur = conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor)
        cols = ", ".join(TABLES[table])
        cur.execute(f"SELECT {cols} FROM {table} ORDER BY {ORDER_BY[table]}")
        return [dict(r) for r in cur.fetchall()]
    finally:
        conn.close()


def norm(v):
    if isinstance(v, Decimal):
        return str(v.quantize(Decimal("0.01")))
    return v


def rows_equal(a, b, table):
    diffs = []
    if len(a) != len(b):
        return [f"行数 {len(a)} != {len(b)}"]
    for i, (ra, rb) in enumerate(zip(a, b)):
        for col in TABLES[table]:
            va, vb = ra[col], rb[col]
            if col in DT_FIELDS:
                if (va is None) != (vb is None):
                    diffs.append(f"行{i} {col}: {va} != {vb}")
                elif va is not None and abs((va - vb).total_seconds()) > DT_TOL:
                    diffs.append(f"行{i} {col}: {va} != {vb}（超容差）")
            elif norm(va) != norm(vb):
                diffs.append(f"行{i} {col}: {va!r} != {vb!r}")
    return diffs


def ar_id(sub_id, end_dt):
    return f"AR{sub_id}-{end_dt.strftime('%Y%m%d%H%M')}"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--go-db", required=True)
    ap.add_argument("--py-db", required=True)
    ap.add_argument("--go-out", required=True)
    ap.add_argument("--py-out", required=True)
    ap.add_argument("--now", required=True)
    args = ap.parse_args()
    now = datetime.fromisoformat(args.now)
    D, H = timedelta(days=1), timedelta(hours=1)

    go = {t: snap(args.go_db, t) for t in TABLES}
    py = {t: snap(args.py_db, t) for t in TABLES}

    print("== 逐表终态比对（Go vs Python）==")
    for t in TABLES:
        d = rows_equal(go[t], py[t], t)
        check(f"表 {t} 全等（{len(go[t])} 行）", not d, "; ".join(d[:4]))

    def one(rows, **kw):
        for r in rows:
            if all(r[k] == v for k, v in kw.items()):
                return r
        return None

    for side_name, side in (("Go", go), ("Python", py)):
        subs = {r["id"]: r for r in side["user_subscriptions"]}
        orders = {r["order_id"]: r for r in side["subscription_orders"]}
        bals = {r["user_id"]: r for r in side["user_wallet_balances"]}
        led = side["wallet_ledger"]
        msgs = side["station_messages"]
        p = f"{side_name} "

        # case1：年付续 12 个月
        oid = ar_id(101, now + 12 * H)
        o = orders.get(oid)
        check(p + "case1 订单存在且 paid", o is not None and o["status"] == "paid",
              f"{oid} -> {o}")
        if o:
            check(p + "case1 金额/年付天数/归属",
                  norm(o["amount"]) == "36.30" and o["days_granted"] == 365
                  and o["subscription_id"] == 101
                  and o["payment_method"] == "auto_renew",
                  f"{o['amount']} {o['days_granted']} {o['subscription_id']}")
        check(p + "case1 到期顺延 +365d",
              subs[101]["end_date"] == now + 12 * H + 365 * D,
              f"{subs[101]['end_date']}")
        l1 = [r for r in led if r["user_id"] == 11]
        check(p + "case1 流水一笔·幂等键·备注",
              len(l1) == 1 and norm(l1[0]["amount"]) == "-36.30"
              and norm(l1[0]["balance_after"]) == "63.70"
              and l1[0]["kind"] == "subscription_purchase"
              and l1[0]["ref_id"] == oid
              and l1[0]["idempotency_key"] == f"auto-renew-{oid}"
              and l1[0]["note"] == "自动续费「Global 家庭版」12 个月",
              f"{l1}")
        check(p + "case1 余额 63.70", norm(bals[11]["balance"]) == "63.70")
        check(p + "case1 提醒去重行已清",
              not [r for r in side["subscription_reminders"]
                   if r["subscription_id"] == 101])

        # case2：月付续 1 个月
        oid2 = ar_id(102, now + 6 * H)
        o2 = orders.get(oid2)
        check(p + "case2 订单 paid·1.20·30 天",
              o2 is not None and o2["status"] == "paid"
              and norm(o2["amount"]) == "1.20" and o2["days_granted"] == 30
              and o2["subscription_id"] == 102, f"{oid2} -> {o2}")
        check(p + "case2 到期顺延 +30d",
              subs[102]["end_date"] == now + 6 * H + 30 * D,
              f"{subs[102]['end_date']}")
        check(p + "case2 余额 3.80", norm(bals[12]["balance"]) == "3.80")

        # case3：余额不足 → closed 单 + 失败信，订阅与余额不动
        oid3 = ar_id(103, now + 3 * H)
        o3 = orders.get(oid3)
        check(p + "case3 closed 单留痕",
              o3 is not None and o3["status"] == "closed"
              and norm(o3["amount"]) == "1.20" and o3["days_granted"] == 30,
              f"{oid3} -> {o3}")
        check(p + "case3 无流水·余额不动·订阅不动·开关保持",
              not [r for r in led if r["user_id"] == 13]
              and norm(bals[13]["balance"]) == "0.50"
              and subs[103]["end_date"] == now + 3 * H
              and subs[103]["auto_renew"] is True)
        m3 = [m for m in msgs if m["to_user_id"] == 13]
        check(p + "case3 失败站内信文案",
              len(m3) == 1 and m3[0]["title"] == "⚠️ 自动续费失败：余额不足"
              and m3[0]["content"] == (
                  "「Global 国际版」自动续费需要 $1.20，当前余额 $0.50，"
                  "请充值后等待下一次自动续费或手动续费。")
              and m3[0]["message_type"] == "economy"
              and m3[0]["related_id"] == 103, f"{m3}")

        # case4/5/7：未触发格零变化
        for sid, uid, end in ((104, 14, now + 2 * H), (105, 15, now + 10 * D),
                              (107, 17, now - 4 * D)):
            check(p + f"case sub{sid} 零变化",
                  subs[sid]["end_date"] == end
                  and not [o for o in side["subscription_orders"]
                           if o["order_id"].startswith(f"AR{sid}-")]
                  and not [r for r in led if r["user_id"] == uid]
                  and not [m for m in msgs if m["to_user_id"] == uid])

        # case6：宽限内过期 → 新建行续费，开关跟随新行
        oid6 = ar_id(106, now - 1 * D)
        o6 = orders.get(oid6)
        check(p + "case6 订单 paid·归属新行 108",
              o6 is not None and o6["status"] == "paid"
              and o6["subscription_id"] == 108, f"{oid6} -> {o6}")
        new_sub = subs.get(108)
        check(p + "case6 新行生效·开关跟随·到期≈+30d",
              new_sub is not None and new_sub["user_id"] == 16
              and new_sub["status"] == "active"
              and new_sub["auto_renew"] is True
              and abs((new_sub["end_date"] - (now + 30 * D)).total_seconds()) <= DT_TOL,
              f"{new_sub}")
        check(p + "case6 旧行不动·余额 8.80",
              subs[106]["end_date"] == now - 1 * D
              and norm(bals[16]["balance"]) == "8.80")

    print("== 引擎统计与待发通知比对 ==")
    go_out = json.load(open(args.go_out, encoding="utf-8"))
    py_out = json.load(open(args.py_out, encoding="utf-8"))
    for side_name, out in (("Go", go_out), ("Python", py_out)):
        check(f"{side_name} 统计 renewed=3 failed=1 skipped=0",
              (out["renewed"], out["failed"], out["skipped"]) == (3, 1, 0),
              f"{out['renewed']}/{out['failed']}/{out['skipped']}")
    key = lambda p: (p["user_id"], p["event_type"])  # noqa: E731
    gp = sorted(go_out["pending"], key=key)
    pp = sorted(py_out["pending"], key=key)
    check("待发通知清单逐字全等（4 条）", gp == pp and len(gp) == 4,
          f"go={gp} py={pp}")

    print(f"\n{checks - len(failures)}/{checks} PASS")
    if failures:
        print("FAILURES:")
        for f in failures:
            print(" -", f)
        return 1
    print("AUTORENEW PARITY OK: 四格+全表终态全等")
    return 0


if __name__ == "__main__":
    sys.exit(main())
