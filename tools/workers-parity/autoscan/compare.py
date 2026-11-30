"""autoscan 对拍比对：三场景 JSON 行逐项全等 + 终态 dump 全等。

用法：compare.py <py_dump.json> <go_dump.json> <py_rounds.jsonl> <go_rounds.jsonl>
判据：
  - 三场景（round1/round2/busy）的 captures 集合与 last_run 全等；
  - round1 captures 恰为 [[1,"auto"],[2,"auto"],[5,"auto"]]；
  - busy 场景 last_run 仍被写入（占位不回滚）。
"""
import json
import sys


def load_rounds(path):
    out = {}
    with open(path) as f:
        for line in f:
            line = line.strip()
            if line.startswith("{"):
                row = json.loads(line)
                out[row["scene"]] = row
    return out


def norm_caps(caps):
    return sorted((int(c[0]), str(c[1])) for c in caps)


py_rounds = load_rounds(sys.argv[3])
go_rounds = load_rounds(sys.argv[4])
fails = []
for scene in ("round1", "round2", "busy"):
    p, g = py_rounds.get(scene), go_rounds.get(scene)
    if p is None or g is None:
        fails.append(f"scene {scene} missing: py={p is not None} go={g is not None}")
        continue
    if norm_caps(p["captures"]) != norm_caps(g["captures"]):
        fails.append(f"scene {scene} captures differ: py={p['captures']} go={g['captures']}")
    if p["last_run"] != g["last_run"]:
        fails.append(f"scene {scene} last_run differ: py={p['last_run']} go={g['last_run']}")

if norm_caps(py_rounds["round1"]["captures"]) != [(1, "auto"), (2, "auto"), (5, "auto")]:
    fails.append(f"round1 expected set wrong: {py_rounds['round1']['captures']}")
if py_rounds["busy"]["last_run"] is None:
    fails.append("busy scene: last_run should be written (placeholder)")

with open(sys.argv[1]) as f:
    py_dump = json.load(f)
with open(sys.argv[2]) as f:
    go_dump = json.load(f)
if py_dump != go_dump:
    fails.append(f"dump differ:\npy={py_dump}\ngo={go_dump}")

if fails:
    print("PARITY FAIL")
    for x in fails:
        print(" -", x)
    sys.exit(1)
print("PARITY OK (autoscan: 3 scenes + final state identical)")
