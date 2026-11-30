"""Compare Python vs Go item-sort-projection final states.
Usage: compare.py <py-dump.json> <go-dump.json> <py-rounds.json> <go-rounds.json>
Checks (hard): rows equal field-by-field (item_id, library_id,
title_key, year_key; computed_at only present+date); rounds
(libraries/updated/deleted) equal.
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

    pm = {r["item_id"]: r for r in py["rows"]}
    gm = {r["item_id"]: r for r in go["rows"]}
    only_py = sorted(set(pm) - set(gm))
    only_go = sorted(set(gm) - set(pm))
    if only_py:
        bad.append("rows only in python: %s" % only_py)
    if only_go:
        bad.append("rows only in go: %s" % only_go)
    for iid in sorted(set(pm) & set(gm)):
        a, b = pm[iid], gm[iid]
        for field in ("library_id", "title_key", "year_key"):
            if a[field] != b[field]:
                bad.append("item %s %s: py=%r go=%r" % (iid, field, a[field], b[field]))
        if a["computed_at"] != b["computed_at"]:
            bad.append("item %s computed_at: py=%r go=%r" % (iid, a["computed_at"], b["computed_at"]))

    if pr != gr:
        bad.append("rounds differ:\n  py=%s\n  go=%s" % (pr, gr))

    print("rows: py=%d go=%d" % (len(pm), len(gm)))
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
