"""changewatcher 对拍比对：两轮 captures + 终态 dump 逐项全等。

用法：compare.py <py_dump.json> <go_dump.json> <py_rounds.jsonl>
      <go_rounds.jsonl> <media_dir>
期望：首轮零捕获（全基线）；次轮三库各一次定向入队——
lib1 前缀 [MEDIA/libA]、lib2 前缀 [mount://1/剧集/新剧集]、
lib3 前缀 [mount://2/电影]，trigger 均为 chase-new；
chase_run 两行 (3,2,0,0,ok) 与 (3,5,3,3,ok)。
"""
import json
import sys

with open(sys.argv[1]) as f:
    py_dump = json.load(f)
with open(sys.argv[2]) as f:
    go_dump = json.load(f)


def load_rounds(path):
    out = {}
    with open(path) as f:
        for line in f:
            line = line.strip()
            if line.startswith("{"):
                row = json.loads(line)
                out[row["round"]] = row["captures"]
    return out


def norm(caps):
    return sorted(
        (int(c["library_id"]), str(c["trigger"]),
         tuple(sorted(c["prefixes"]))) for c in caps)


py_rounds = load_rounds(sys.argv[3])
go_rounds = load_rounds(sys.argv[4])
media = sys.argv[5]

fails = []
for rnd in (1, 2):
    if norm(py_rounds.get(rnd, [])) != norm(go_rounds.get(rnd, [])):
        fails.append(f"round {rnd} captures differ:\npy={py_rounds.get(rnd)}\ngo={go_rounds.get(rnd)}")
if py_rounds.get(1):
    fails.append(f"round1 should be empty (baseline): {py_rounds[1]}")
expected2 = sorted([
    (1, "chase-new", (media + "/libA",)),
    (2, "chase-new", ("mount://1/剧集/新剧集",)),
    (3, "chase-new", ("mount://2/电影",)),
])
if norm(py_rounds.get(2, [])) != expected2:
    fails.append(f"round2 expected set wrong: {py_rounds.get(2)}")
if py_dump != go_dump:
    fails.append(f"dump differ:\npy={json.dumps(py_dump, ensure_ascii=False, sort_keys=True)}\n"
                 f"go={json.dumps(go_dump, ensure_ascii=False, sort_keys=True)}")
runs = py_dump["runs"]
if len(runs) != 2 or runs[0][:5] != [3, 2, 0, 0, "ok"] or runs[1][:5] != [3, 5, 3, 3, "ok"]:
    fails.append(f"chase_run rows unexpected: {runs}")

if fails:
    print("PARITY FAIL")
    for x in fails:
        print(" -", x)
    sys.exit(1)
print("PARITY OK (changewatcher: 2 rounds captures + chase state identical)")
