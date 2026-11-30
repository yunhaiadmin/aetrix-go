"""fswatcher 对拍比对：两驱动输出的 captures/watched/degraded/
计数逐项对账。

用法：compare.py <py_out.json> <go_out.json>
判据：captures 集合 == {(1,"fs-event"),(2,"fs-event")}；
watched == [1,2]；degraded 键 == {"3","4"} 且原因含关键子串；
triggers == 2、errors == 0、events > 0（两侧）。
事件原始计数不比（watchdog 与 inotify 的事件粒度不同）。
"""
import json
import sys

with open(sys.argv[1]) as f:
    py = json.load(f)
with open(sys.argv[2]) as f:
    go = json.load(f)

fails = []
for name, d in (("py", py), ("go", go)):
    caps = sorted((int(c[0]), str(c[1])) for c in d["captures"])
    if caps != [(1, "fs-event"), (2, "fs-event")]:
        fails.append(f"{name} captures: {caps}")
    if sorted(int(x) for x in d["watched"]) != [1, 2]:
        fails.append(f"{name} watched: {d['watched']}")
    deg = d["degraded"]
    if sorted(deg.keys()) != ["3", "4"]:
        fails.append(f"{name} degraded keys: {sorted(deg.keys())}")
    else:
        if "目录不存在或不可读" not in deg["3"]:
            fails.append(f"{name} degraded[3]: {deg['3']}")
        if "子目录过多（>100）" not in deg["4"]:
            fails.append(f"{name} degraded[4]: {deg['4']}")
    if d["triggers"] != 2:
        fails.append(f"{name} triggers: {d['triggers']}")
    if d["errors"] != 0:
        fails.append(f"{name} errors: {d['errors']}")
    if not d["events_positive"]:
        fails.append(f"{name} events should be > 0")

if fails:
    print("PARITY FAIL")
    for x in fails:
        print(" -", x)
    sys.exit(1)
print("PARITY OK (fswatcher: captures + watched/degraded + counters identical)")
