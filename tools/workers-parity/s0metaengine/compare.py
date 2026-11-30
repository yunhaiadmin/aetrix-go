#!/usr/bin/env python3
"""逐字段比对两侧归并结果：fields 与 external_ids 必须全等。
用法: compare.py <python.json> <go.json>"""
import json
import sys


def main() -> int:
    with open(sys.argv[1], encoding="utf-8") as f:
        py = json.load(f)
    with open(sys.argv[2], encoding="utf-8") as f:
        go = json.load(f)
    if len(py) != len(go):
        print(f"FAIL: case count {len(py)} vs {len(go)}")
        return 1
    bad = 0
    for p, g in zip(py, go):
        if p["name"] != g["name"]:
            print(f"FAIL: case order {p['name']} vs {g['name']}")
            bad += 1
            continue
        for key in ("fields", "external_ids"):
            if p[key] != g[key]:
                print(f"FAIL [{p['name']}] {key}:\n  py={p[key]}\n  go={g[key]}")
                bad += 1
    if bad:
        print(f"FAIL: {bad} mismatches")
        return 1
    print(f"OK: {len(py)} cases, fields+external_ids all equal")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
