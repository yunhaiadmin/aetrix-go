"""Compare Python vs Go list-projection final states.
Usage: compare.py <py-dump.json> <go-dump.json> <py-rounds.json> <go-rounds.json>
Checks (hard): live rows equal field-by-field (library_id,
child_count, earliest_added, cover_tag; computed_at only present+date);
staging rows equal the same way; rounds (libraries/updated/deleted) equal.
Exit 0 = PARITY OK, 1 = mismatch (diffs printed).
"""
import json
import sys


def _check_rows(py_rows, go_rows, label, bad):
    pm = {r["library_id"]: r for r in py_rows}
    gm = {r["library_id"]: r for r in go_rows}
    only_py = sorted(set(pm) - set(gm))
    only_go = sorted(set(gm) - set(pm))
    if only_py:
        bad.append("%s rows only in python: %s" % (label, only_py))
    if only_go:
        bad.append("%s rows only in go: %s" % (label, only_go))
    for lid in sorted(set(pm) & set(gm)):
        a, b = pm[lid], gm[lid]
        for field in ("child_count", "earliest_added", "cover_tag"):
            if a[field] != b[field]:
                bad.append("%s lib %s %s: py=%r go=%r" % (label, lid, field, a[field], b[field]))
        if a["computed_at"] != b["computed_at"]:
            bad.append("%s lib %s computed_at: py=%r go=%r" % (label, lid, a["computed_at"], b["computed_at"]))


def main():
    py_dump, go_dump, py_rounds, go_rounds = sys.argv[1:5]
    py = json.load(open(py_dump))
    go = json.load(open(go_dump))
    pr = json.load(open(py_rounds))
    gr = json.load(open(go_rounds))
    bad = []

    _check_rows(py["live"], go["live"], "live", bad)
    _check_rows(py["staging"], go["staging"], "staging", bad)

    if pr != gr:
        bad.append("rounds differ:\n  py=%s\n  go=%s" % (pr, gr))

    print("live: py=%d go=%d" % (len(py["live"]), len(go["live"])))
    print("staging: py=%d go=%d" % (len(py["staging"]), len(go["staging"])))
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
