#!/usr/bin/env python3
"""Hard-compare Python vs Go janitor end states. No tolerances."""
import json
import sys


def diff(path, a, b, out):
    if type(a) is not type(b):
        out.append("%s: type %r vs %r (%r vs %r)" % (
            path, type(a).__name__, type(b).__name__, a, b))
        return
    if isinstance(a, dict):
        for k in sorted(set(a) | set(b)):
            if k not in a:
                out.append("%s.%s: missing in python (%r)" % (path, k, b[k]))
            elif k not in b:
                out.append("%s.%s: missing in go (%r)" % (path, k, a[k]))
            else:
                diff("%s.%s" % (path, k), a[k], b[k], out)
    elif isinstance(a, list):
        if len(a) != len(b):
            out.append("%s: len %d vs %d\n  py=%r\n  go=%r" % (
                path, len(a), len(b), a, b))
            return
        for i, (x, y) in enumerate(zip(a, b)):
            diff("%s[%d]" % (path, i), x, y, out)
    elif a != b:
        out.append("%s: %r vs %r" % (path, a, b))


def main():
    py_dump = json.load(open(sys.argv[1]))
    go_dump = json.load(open(sys.argv[2]))
    py_rounds = json.load(open(sys.argv[3]))
    go_rounds = json.load(open(sys.argv[4]))
    problems = []
    diff("dump", py_dump, go_dump, problems)
    diff("rounds", py_rounds, go_rounds, problems)
    if problems:
        print("PARITY FAIL (%d diffs)" % len(problems))
        for p in problems:
            print(" -", p)
        sys.exit(1)
    print("PARITY OK")


if __name__ == "__main__":
    main()
