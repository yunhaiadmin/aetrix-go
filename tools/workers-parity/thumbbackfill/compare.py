"""Compare Python vs Go final states.
Usage: compare.py <py-dump.json> <go-dump.json> <py-rounds.json> <go-rounds.json>
Checks (hard): watermark equal; variant file set equal (relpath);
per-file (format, w, h) equal; per-round (processed,generated,skipped,
last_id,done) sequence equal.
Reports only: byte sizes per file (encoding bytes are NOT asserted).
Exit 0 = PARITY OK, 1 = mismatch (diffs printed).
"""
import json
import sys


def main():
    py_dump, go_dump, py_rounds, go_rounds = sys.argv[1:5]
    py = json.load(open(py_dump))
    go = json.load(open(go_dump))
    pr = json.load(open(py_rounds))
    gr = json.load(open(go_rounds))
    bad = []

    if py["watermark"] != go["watermark"]:
        bad.append("watermark: py=%s go=%s" % (py["watermark"], go["watermark"]))

    pf = {f["rel"]: f for f in py["files"]}
    gf = {f["rel"]: f for f in go["files"]}
    only_py = sorted(set(pf) - set(gf))
    only_go = sorted(set(gf) - set(pf))
    if only_py:
        bad.append("files only in python: %s" % only_py)
    if only_go:
        bad.append("files only in go: %s" % only_go)
    for rel in sorted(set(pf) & set(gf)):
        a, b = pf[rel], gf[rel]
        if (a["format"], a["w"], a["h"]) != (b["format"], b["w"], b["h"]):
            bad.append("file %s: py=(%s %dx%d) go=(%s %dx%d)" % (
                rel, a["format"], a["w"], a["h"], b["format"], b["w"], b["h"]))

    if pr != gr:
        bad.append("rounds differ:\n  py=%s\n  go=%s" % (pr, gr))

    print("watermark: py=%d go=%d" % (py["watermark"], go["watermark"]))
    print("files: py=%d go=%d (bytes not asserted)" % (len(pf), len(gf)))
    print("rounds: py=%s" % (pr,))
    print("rounds: go=%s" % (gr,))
    if bad:
        print("PARITY FAIL")
        for b in bad:
            print("  -", b)
        return 1
    print("PARITY OK")
    return 0


if __name__ == "__main__":
    sys.exit(main())
