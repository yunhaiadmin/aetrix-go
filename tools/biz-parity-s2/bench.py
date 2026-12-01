"""S2 基准（business-spec §7 口径）：同机同夹具、预热后串行计时。

测两端点（双侧同种子库）：
- POST /api/user/auth/login（alice 密码登录：校验+签发+落会话）
- GET  /api/user/auth/me（Bearer 会话校验热路径）

用法：bench.py <base_url> <label>
输出一行 JSON：{label, login:{mean,p50,p95}, me:{...}}（毫秒）。
"""
import json
import statistics
import sys
import time
import urllib.request

BASE = sys.argv[1]
LABEL = sys.argv[2]
N_LOGIN = 60
N_ME = 300
WARM = 10


_ip_counter = [0]


def req(method, path, token=None, body=None):
    r = urllib.request.Request(BASE + path, method=method)
    data = None
    if body is not None:
        data = json.dumps(body).encode()
        r.add_header("Content-Type", "application/json")
    if token:
        r.add_header("Authorization", "Bearer " + token)
    # 登录限流/锁定按 IP 计数：逐请求轮换 XFF（夹具开
    # TRUSTED_PROXIES=127.0.0.1，与 driver 同口径），只测延迟
    # 不测限流本身。
    _ip_counter[0] += 1
    n = _ip_counter[0]
    r.add_header("X-Forwarded-For", f"10.9.{n // 250 % 250}.{n % 250 + 1}")
    try:
        with urllib.request.urlopen(r, data=data, timeout=30) as resp:
            return resp.status, json.loads(resp.read() or b"{}")
    except urllib.error.HTTPError as e:
        return e.code, json.loads(e.read() or b"{}")


def timeit(fn, n):
    xs = []
    for _ in range(n):
        t0 = time.perf_counter()
        fn()
        xs.append((time.perf_counter() - t0) * 1000)
    xs.sort()
    return {"mean": round(statistics.mean(xs), 3),
            "p50": round(xs[len(xs) // 2], 3),
            "p95": round(xs[int(len(xs) * 0.95)], 3)}


def login():
    st, _ = req("POST", "/api/user/auth/login",
                body={"username": "alice", "password": "alice-pass-1"})
    assert st == 200, st


for _ in range(WARM):
    login()
login_stats = timeit(login, N_LOGIN)

st, body = req("POST", "/api/user/auth/login",
               body={"username": "alice", "password": "alice-pass-1"})
assert st == 200, st
tok = body["access_token"]


def me():
    st, _ = req("GET", "/api/user/auth/me", token=tok)
    assert st == 200, st


for _ in range(WARM):
    me()
me_stats = timeit(me, N_ME)

print(json.dumps({"label": LABEL, "login": login_stats, "me": me_stats}))
