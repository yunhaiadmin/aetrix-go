"""比对两侧终态 JSON。用法：compare.py <py.json> <go.json>

判据：逐字段全等（dump.py 已归一化易变字段）。retry 窗口类别须
一致；last_error 逐字比对。退出码 0 = 全等。
"""
import json
import sys


def main():
    with open(sys.argv[1], encoding="utf-8") as f:
        a = json.load(f)
    with open(sys.argv[2], encoding="utf-8") as f:
        b = json.load(f)
    diffs = []
    for section in ("items", "streams", "segments", "variants"):
        keys = sorted(set(a[section]) | set(b[section]))
        for k in keys:
            va, vb = a[section].get(k), b[section].get(k)
            if va != vb:
                diffs.append((section, k, va, vb))
    if not diffs:
        print("PARITY OK: items=%d streams=%d segments=%d variants=%d" % (
            len(a["items"]), len(a["streams"]), len(a["segments"]),
            len(a["variants"])))
        return 0
    print("PARITY DIFFS: %d" % len(diffs))
    for section, k, va, vb in diffs:
        print("--- %s %s\n  py: %r\n  go: %r" % (section, k, va, vb))
    return 1


if __name__ == "__main__":
    sys.exit(main())
