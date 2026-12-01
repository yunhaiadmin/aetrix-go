import os
import sys

for k in ("http_proxy", "https_proxy", "ALL_PROXY", "all_proxy", "no_proxy"):
    os.environ.pop(k, None)

import httpx

BASE = "http://127.0.0.1:18112"
c = httpx.Client(base_url=BASE, timeout=15, trust_env=False)


def login(u, p):
    r = c.post("/api/user/auth/login", json={"username": u, "password": p})
    assert r.status_code == 200, (u, r.status_code, r.text[:200])
    return {"Authorization": "Bearer " + r.json()["access_token"]}


alice = login("alice", "alice-pass-1")
admin = login("admin1", "admin-pass-1")
fails = []


def check(name, cond, extra=""):
    print(("PASS " if cond else "FAIL ") + name, extra[:160])
    if not cond:
        fails.append(name)


P = "/api/plugins/aetrix.seek-center"
A = "/api/admin/plugins/aetrix.seek-center/ext"

r = c.get(P + "/media-seek", headers=alice)
check("dispatch my-list", r.status_code == 200 and "requests" in r.json()["data"],
      r.text[:120])
r = c.get(P + "/media-seek/hot", headers=alice)
check("dispatch hot", r.status_code == 200 and "requests" in r.json()["data"],
      r.text[:120])
r = c.get(P + "/media-seek/plaza", headers=alice)
check("dispatch plaza", r.status_code == 200 and "groups" in r.json()["data"],
      r.text[:120])
r = c.get(P + "/media-seek", headers=admin)
check("dispatch my-list as admin ok", r.status_code == 200, r.text[:120])
r = c.get(A + "/media-seek", headers=admin)
check("dispatch admin list", r.status_code == 200 and isinstance(r.json()["data"], list),
      r.text[:120])
r = c.get(A + "/media-seek/user-quota/2", headers=admin)
check("dispatch admin quota", r.status_code == 200 and "monthly_used" in r.json()["data"],
      r.text[:160])
r = c.get(A + "/media-seek", headers=alice)
check("dispatch admin face as user denied", r.status_code in (401, 403, 404),
      str(r.status_code))
# /vote 是 toggle 语义（与规范面同一实现）；种子里 alice 已投 req2
r = c.post(P + "/media-seek/2/vote", headers=alice, json={})
check("dispatch vote toggle off", r.status_code == 200 and r.json()["data"].get("voted") is False,
      r.text[:160])
r = c.post(P + "/media-seek/2/vote", headers=alice, json={})
check("dispatch vote toggle on", r.status_code == 200 and r.json()["data"].get("voted") is True,
      r.text[:160])
r = c.post("/api/admin/plugins/aetrix.seek-center/disable", headers=admin)
check("plugin disable", r.status_code == 200, r.text[:120])
r = c.get(P + "/media-seek", headers=alice)
check("dispatch face 404 when disabled", r.status_code == 404,
      str(r.status_code) + " " + r.text[:100])
r = c.post("/api/admin/plugins/aetrix.seek-center/enable", headers=admin)
check("plugin enable", r.status_code == 200, r.text[:120])
r = c.get(P + "/media-seek", headers=alice)
check("dispatch face back after enable", r.status_code == 200,
      str(r.status_code))

print("SMOKE", "FAIL" if fails else "OK", fails if fails else "")
sys.exit(1 if fails else 0)
