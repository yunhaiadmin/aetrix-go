#!/usr/bin/env python3
"""双向核对：Python 密封 → Go 解开、Go 密封 → Python 解开，
明文必须逐条全等。
用法: compare.py <samples.json> <py_opened.json> <go_samples.json> <go_opened.json>"""
import json
import sys


def load(path):
    with open(path, encoding="utf-8") as f:
        return json.load(f)


def main() -> int:
    samples, py_opened = load(sys.argv[1]), load(sys.argv[2])
    go_samples, go_opened = load(sys.argv[3]), load(sys.argv[4])
    bad = 0
    expect = {s["name"]: s["plaintext"] for s in samples}
    if set(expect) != {s["name"] for s in go_samples}:
        print("FAIL: sample name sets differ")
        bad += 1
    for name, text in expect.items():
        if py_opened.get(name) != text:
            print(f"FAIL go-open[{name}]: {py_opened.get(name)!r} != {text!r}")
            bad += 1
        if go_opened.get(name) != text:
            print(f"FAIL py-open[{name}]: {go_opened.get(name)!r} != {text!r}")
            bad += 1
    if bad:
        print(f"FAIL: {bad} mismatches")
        return 1
    print(f"OK: {len(expect)} samples x2 formats, both directions equal")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
