"""mergeversions 对拍比对：轮次返回值 + 终态 dump 逐项全等。

用法：compare.py <py_dump.json> <go_dump.json> <py_round.json> <go_round.json>
关键期望（种子设计）：
  - 102 并入 101；201/202 并入 203（已绑定优先）；204 补
    tmdb=777 且 enrich=pending 且 repaired；302 并入 301 且新建
    「第 2 季」季行（guid=md5("seasonfold:301:2")）、311/312
    改挂季行；412 并入 411。
"""
import hashlib
import json
import sys

with open(sys.argv[1]) as f:
    py_dump = json.load(f)
with open(sys.argv[2]) as f:
    go_dump = json.load(f)
with open(sys.argv[3]) as f:
    py_round = json.load(f)
with open(sys.argv[4]) as f:
    go_round = json.load(f)

fails = []
if py_round != go_round:
    fails.append(f"round result differ: py={py_round} go={go_round}")
if py_dump != go_dump:
    fails.append("dump differ")
    pi = {i["guid"]: i for i in py_dump["items"]}
    gi = {i["guid"]: i for i in go_dump["items"]}
    for g in sorted(set(pi) | set(gi)):
        if pi.get(g) != gi.get(g):
            fails.append(f" item {g}:\n  py={pi.get(g)}\n  go={gi.get(g)}")
    if py_dump["version_keys"] != go_dump["version_keys"]:
        fails.append(f" version_keys: py={py_dump['version_keys']} go={go_dump['version_keys']}")

items = {i["guid"]: i for i in py_dump["items"]}


def g(n):
    return hashlib.md5(("fixture:mv:%s" % n).encode()).hexdigest()


season_guid = hashlib.md5(b"seasonfold:301:2").hexdigest()
checks = [
    (items[g("102")]["merged_into"] == g("101"), "102 merged into 101"),
    (items[g("201")]["merged_into"] == g("203"), "201 merged into 203"),
    (items[g("202")]["merged_into"] == g("203"), "202 merged into 203"),
    (items[g("204")]["tmdb_id"] == "777" and items[g("204")]["enrich_status"] == "pending"
     and items[g("204")]["repaired"], "204 repaired via twin"),
    (items[g("302")]["merged_into"] == g("301"), "302 folded into 301"),
    (season_guid in items and items[season_guid]["name"] == "第 2 季",
     "season row created"),
    (items[g("311")]["parent"] == season_guid and items[g("311")]["series"] == g("301"),
     "311 reparented to season"),
    (items[g("312")]["parent"] == season_guid, "312 reparented to season"),
    (items[g("412")]["merged_into"] == g("411"), "412 merged into 411"),
]
for ok, label in checks:
    if not ok:
        fails.append("expectation failed: " + label)

if fails:
    print("PARITY FAIL")
    for x in fails:
        print(" -", x)
    sys.exit(1)
print("PARITY OK (mergeversions: round result + final state identical)")
