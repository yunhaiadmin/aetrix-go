#!/usr/bin/env python3
"""逐项比对两侧事件日志（JSON lines）：步骤序列与每个事件的全部
字段必须全等。用法: compare.py <py.jsonl> <go.jsonl>"""
import json
import sys


def load(path):
    with open(path, encoding="utf-8") as f:
        return [json.loads(line) for line in f if line.strip()]


def main() -> int:
    py, go = load(sys.argv[1]), load(sys.argv[2])
    if len(py) != len(go):
        print(f"FAIL: event count {len(py)} vs {len(go)}")
        print("py:", py)
        print("go:", go)
        return 1
    bad = 0
    for p, g in zip(py, go):
        if p != g:
            print(f"FAIL [{p.get('step')}]:\n  py={p}\n  go={g}")
            bad += 1
    if bad:
        print(f"FAIL: {bad} mismatches")
        return 1
    print(f"OK: {len(py)} events all equal")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
