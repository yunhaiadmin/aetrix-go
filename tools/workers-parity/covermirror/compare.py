"""Compare Python vs Go covermirror final states.
Usage: compare.py <py-dump.json> <go-dump.json> <py-rounds.json> <go-rounds.json>
Hard checks: rows keyed by source_hash with every dumped field equal
(next_attempt_at only set/unset; created_at/updated_at excluded);
mirrored file set equal with sha256 equal per file (bytes informational);
per-round {claimed, success, failed} sequence equal.
Exit 0 = PARITY OK, 1 = mismatch (diffs printed).
"""
import json
import sys

ROW_FIELDS = ("source_url", "source", "backend", "status", "mirror_rel",
              "content_type", "local_path_hint", "attempts",
              "last_error_kind", "next_attempt_at_set")


def main():
    py_dump, go_dump, py_rounds, go_rounds = sys.argv[1:5]
    py = json.load(open(py_dump))
    go = json.load(open(go_dump))
    pr = json.load(open(py_rounds))
    gr = json.load(open(go_rounds))
    bad = []

    prr = {r["source_hash"]: r for r in py["rows"]}
    grr = {r["source_hash"]: r for r in go["rows"]}
    only_py = sorted(set(prr) - set(grr))
    only_go = sorted(set(grr) - set(prr))
    if only_py:
        bad.append("rows only in python: %s" % only_py)
    if only_go:
        bad.append("rows only in go: %s" % only_go)
    for h in sorted(set(prr) & set(grr)):
        a, b = prr[h], grr[h]
        for f in ROW_FIELDS:
            if a[f] != b[f]:
                bad.append("row %s.. field %s: py=%r go=%r" % (h[:12], f, a[f], b[f]))

    pf = {f["rel"]: f for f in py["files"]}
    gf = {f["rel"]: f for f in go["files"]}
    only_py = sorted(set(pf) - set(gf))
    only_go = sorted(set(gf) - set(pf))
    if only_py:
        bad.append("mirror files only in python: %s" % only_py)
    if only_go:
        bad.append("mirror files only in go: %s" % only_go)
    for rel in sorted(set(pf) & set(gf)):
        if pf[rel]["sha256"] != gf[rel]["sha256"]:
            bad.append("mirror file %s sha256 differs: py=%s go=%s" % (
                rel, pf[rel]["sha256"][:16], gf[rel]["sha256"][:16]))

    if pr != gr:
        bad.append("rounds differ:\n  py=%s\n  go=%s" % (pr, gr))

    print("rows: py=%d go=%d" % (len(prr), len(grr)))
    print("mirror files: py=%d go=%d" % (len(pf), len(gf)))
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
