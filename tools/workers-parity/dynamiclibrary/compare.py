"""dynamiclibrary 对拍比对：终态 dump 逐项全等 + 种子期望断言。

用法：compare.py <py_dump.json> <go_dump.json>
期望：lib2 status=ok、成员恰 [[2,101,0,"local",1],[2,102,1,
"local",1]]、stats total=2；lib3 status=failed、error=
「榜单源暂不可用：未配置 TMDB API Key」、next="lease"。
"""
import json
import sys

with open(sys.argv[1]) as f:
    py_dump = json.load(f)
with open(sys.argv[2]) as f:
    go_dump = json.load(f)

fails = []
if py_dump != go_dump:
    fails.append(f"dump differ:\npy={json.dumps(py_dump, ensure_ascii=False, sort_keys=True)}\n"
                 f"go={json.dumps(go_dump, ensure_ascii=False, sort_keys=True)}")

libs = py_dump["libraries"]
if libs["2"]["status"] != "ok":
    fails.append(f"lib2 status: {libs['2']['status']}")
if py_dump["members"] != [[2, 101, 0, "local", 1], [2, 102, 1, "local", 1]]:
    fails.append(f"members: {py_dump['members']}")
if libs["2"]["stats"]["total"] != 2 or libs["2"]["stats"]["after_filters"] != 2:
    fails.append(f"lib2 stats: {libs['2']['stats']}")
if libs["3"]["status"] != "failed":
    fails.append(f"lib3 status: {libs['3']['status']}")
if libs["3"]["error"] != "榜单源暂不可用：未配置 TMDB API Key":
    fails.append(f"lib3 error: {libs['3']['error']}")
if libs["3"]["next"] != "lease":
    fails.append(f"lib3 next should stay lease, got {libs['3']['next']}")

if fails:
    print("PARITY FAIL")
    for x in fails:
        print(" -", x)
    sys.exit(1)
print("PARITY OK (dynamiclibrary: members + refresh state identical)")
