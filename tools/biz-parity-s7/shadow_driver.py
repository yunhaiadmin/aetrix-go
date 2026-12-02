"""S7 影子模式证明 driver：精选确定性写账操作先在 Python
harness 上执行，同时把每个请求原样记进 ops.jsonl（方法/路径/
请求体/鉴权头）；随后 cmd/ledger-shadow 把 ops 重放到影子库
的 Go 服务并逐行 diff 两库。本 driver 只负责执行 + 记录。

用法：shadow_driver.py --base http://127.0.0.1:18121 \
  --ops ops.jsonl
"""
import argparse
import hashlib
import json
import sys
import urllib.error
import urllib.parse
import urllib.request

PAY_KEY = "secretkey123"
PAY_PID = "2088"


def yipay_sign(params):
    items = [(k, v) for k, v in params.items()
             if k not in ("sign", "sign_type") and v not in (None, "")]
    items.sort(key=lambda kv: kv[0])
    raw = "&".join(f"{k}={v}" for k, v in items) + PAY_KEY
    return hashlib.md5(raw.encode()).hexdigest()


class Recorder:
    def __init__(self, base, ops_path):
        self.base = base
        self.ops = open(ops_path, "w")
        self.tokens = {}

    def login(self, username, password):
        st, body = self.raw("POST", "/api/user/auth/login", None,
                            {"username": username, "password": password},
                            record=False)
        assert st == 200, (username, st, body)
        self.tokens[username] = body["access_token"]
        return body["access_token"]

    def raw(self, method, path, token, body=None, record=True):
        data = None
        headers = {}
        if body is not None:
            data = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        if token:
            headers["Authorization"] = "Bearer " + token
        req = urllib.request.Request(self.base + path, data=data,
                                     headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=60) as resp:
                raw = resp.read().decode()
                st = resp.status
        except urllib.error.HTTPError as e:
            raw = e.read().decode()
            st = e.code
        if record:
            self.ops.write(json.dumps({
                "method": method, "path": path,
                "body": data.decode() if data else "",
                "authorization": headers.get("Authorization", ""),
                "content_type": headers.get("Content-Type", ""),
            }) + "\n")
            self.ops.flush()
        try:
            return st, json.loads(raw)
        except ValueError:
            return st, {"__raw__": raw}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True)
    ap.add_argument("--ops", required=True)
    args = ap.parse_args()

    r = Recorder(args.base, args.ops)
    adm = r.login("admin1", "admin-pass-1")
    u4 = r.login("user1", "user-pass-1")
    u5 = r.login("user2", "user-pass-2")
    u6 = r.login("user3", "user-pass-3")

    steps = []
    def do(name, method, path, token, body=None):
        st, resp = r.raw(method, path, token, body)
        steps.append((name, st))
        print(f"shadow op {name}: {st}")
        return st, resp

    do("adjust-u5", "POST", "/api/admin/economy/wallet/adjust", adm,
       {"user_id": 5, "amount": "200.00", "reason": "影子调账"})
    do("adjust-u6", "POST", "/api/admin/economy/wallet/adjust", adm,
       {"user_id": 6, "amount": "150.00", "reason": "影子调账"})
    do("paysub-u5", "POST", "/api/user/wallet/pay-subscription", u5,
       {"plan_id": 1, "months": 1, "idempotency_key": "shadow-ps-1"})
    do("traffic-buy", "POST", "/api/user/traffic/buy-balance", u5,
       {"gb": 100, "idempotency_key": "shadow-tb-1"})
    do("traffic-exchange", "POST", "/api/user/traffic/exchange", u4,
       {"package": "half", "idempotency_key": "shadow-tx-1"})
    do("redeem-balance", "POST", "/api/user/membership/redeem", u5,
       {"code": "BALCODE10"})
    do("redeem-sub", "POST", "/api/user/membership/redeem", u5,
       {"code": "SUBCODE30"})
    p = {"pid": PAY_PID, "trade_no": "TSHADOW001",
         "out_trade_no": "ord-007", "type": "alipay",
         "name": "订阅购买 - Global 国际版", "money": "120.00",
         "trade_status": "TRADE_SUCCESS", "sign_type": "MD5"}
    p["sign"] = yipay_sign(p)
    do("pay-notify-ord007", "GET",
       "/api/user/economy/payment/notify?" + urllib.parse.urlencode(p),
       None)
    do("trial-claim", "POST", "/api/user/invite/trial-codes/claim", u6,
       {"code": "TRIAL1"})
    do("teams-purchase", "POST", "/api/user/teams/purchase", u6,
       {"line": "global", "traffic_gb": 10000, "months": 1,
        "idempotency_key": "shadow-tm-1"})
    do("follow-unsubscribe", "DELETE", "/api/user/series-follows/2", u4)
    do("order-close", "POST", "/api/admin/economy/orders/ord-003/close",
       adm)
    do("rebates-settle", "POST", "/api/admin/invite/rebates/settle", adm)
    do("reminder-run", "POST", "/api/admin/economy/expiry-reminders/run",
       adm)
    r.ops.close()
    print(f"shadow driver done: {len(steps)} ops")
    return 0


if __name__ == "__main__":
    sys.exit(main())
