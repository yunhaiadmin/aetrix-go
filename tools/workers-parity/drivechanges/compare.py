"""drivechanges 对拍比对。

用法：compare.py <py_dump.json> <go_dump.json> <py_rounds.jsonl> <go_rounds.jsonl>

硬判（全等）：
  - 两轮 stats（drives/changes/libraries/errors/removed_marked）
  - page token 终态、心跳（除 last_poll_at）、chase_run 行、软删集
  - 入队对账：每轮 Go 的 Redis 载荷集合 == Python 捕获里「每库首个」
    捕获的集合（library_id + trigger + 排序前缀集逐项相等）

登记差异（D-S1-2，Redis 桥 dedup）：Python 同轮内同库的后续捕获
（来自其它盘）在 Go 侧被 dedup 挡下、不产生载荷。本夹具断言这些
「多余捕获」恰好是种子里设计好的两例（lib1 的个人盘前缀、lib6 的
DRIVE_F 前缀），不多不少——差异被钉在预期集合里，集合外一律算失败。
"""
import json
import sys

failures = []


def check(cond, msg):
    if not cond:
        failures.append(msg)
    return cond


def load_jsonl(path):
    with open(path) as f:
        return [json.loads(line) for line in f if line.strip()]


py_dump = json.load(open(sys.argv[1]))
go_dump = json.load(open(sys.argv[2]))
py_rounds = load_jsonl(sys.argv[3])
go_rounds = load_jsonl(sys.argv[4])

for key in ("page_tokens", "heartbeat", "chase_run", "deleted_item_ids"):
    check(py_dump[key] == go_dump[key],
          "dump %s differs:\n  py=%s\n  go=%s" % (key, py_dump[key], go_dump[key]))

check(len(py_rounds) == len(go_rounds) == 2, "rounds count")

STAT_KEYS = ["drives", "changes", "libraries", "errors", "removed_marked"]
GO_STAT_KEYS = {"drives": "Drives", "changes": "Changes",
                "libraries": "Libraries", "errors": "Errors",
                "removed_marked": "RemovedMarked"}

# D-S1-2 预期多余捕获（round, library_id, prefixes 排序元组）
EXPECTED_EXTRA = {
    (1, 1, ("mount://2/动画",)),
    (1, 6, ("mount://6/电影/续作",)),
}

for py_r, go_r in zip(py_rounds, go_rounds):
    rnd = py_r["round"]
    for k in STAT_KEYS:
        pv = py_r["stats"][k]
        gv = go_r["stats"][GO_STAT_KEYS[k]]
        check(pv == gv, "round %d stats %s: py=%s go=%s" % (rnd, k, pv, gv))
    # 入队对账
    first = {}
    extras = set()
    for cap in py_r["captures"]:
        key = cap["library_id"]
        entry = (cap["library_id"], tuple(cap["prefixes"]))
        if key in first:
            extras.add((rnd,) + entry)
        else:
            first[key] = entry
    go_payloads = {(p["library_id"], tuple(p["limit_prefixes"]))
                   for p in go_r["payloads"]}
    want = set(first.values())
    check(go_payloads == want,
          "round %d payloads differ:\n  want(py first)=%s\n  go=%s"
          % (rnd, sorted(want), sorted(go_payloads)))
    for p in go_r["payloads"]:
        check(p["trigger"] == "drive-changes" and p["targeted"] is True
              and p["force_full"] is False,
              "round %d payload shape: %s" % (rnd, p))
    want_extras = {e for e in EXPECTED_EXTRA if e[0] == rnd}
    check(extras == want_extras,
          "round %d dedup extras differ:\n  want=%s\n  got=%s"
          % (rnd, sorted(want_extras), sorted(extras)))

if failures:
    print("PARITY FAIL")
    for f_ in failures:
        print(" -", f_)
    sys.exit(1)
print("PARITY OK")
