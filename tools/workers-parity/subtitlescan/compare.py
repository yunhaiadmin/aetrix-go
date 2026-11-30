"""Compare Python vs Go subtitlescan final states.
Usage: compare.py <py-dump.json> <go-dump.json> <py-rounds.json> <go-rounds.json>
Hard checks: cursor equal; tracks keyed (item_id, stream_index) with
every field equal (stream_type, codec, language, is_external,
is_default, display_title, title, external_path); per-item
subtitle_languages equal; per-round {checked, updated} sequence equal.
Exit 0 = PARITY OK, 1 = mismatch (diffs printed).
"""
import json
import sys

STREAM_FIELDS = ("stream_type", "codec", "language", "is_external",
                 "is_default", "display_title", "title", "external_path")


def main():
    py_dump, go_dump, py_rounds, go_rounds = sys.argv[1:5]
    py = json.load(open(py_dump))
    go = json.load(open(go_dump))
    pr = json.load(open(py_rounds))
    gr = json.load(open(go_rounds))
    bad = []

    if py["cursor"] != go["cursor"]:
        bad.append("cursor: py=%s go=%s" % (py["cursor"], go["cursor"]))

    ps = {(s["item_id"], s["stream_index"]): s for s in py["streams"]}
    gs = {(s["item_id"], s["stream_index"]): s for s in go["streams"]}
    only_py = sorted(set(ps) - set(gs))
    only_go = sorted(set(gs) - set(ps))
    if only_py:
        bad.append("streams only in python: %s" % only_py)
    if only_go:
        bad.append("streams only in go: %s" % only_go)
    for key in sorted(set(ps) & set(gs)):
        a, b = ps[key], gs[key]
        for f in STREAM_FIELDS:
            if a[f] != b[f]:
                bad.append("stream %s field %s: py=%r go=%r" % (key, f, a[f], b[f]))

    pi = {i["id"]: i["subtitle_languages"] for i in py["items"]}
    gi = {i["id"]: i["subtitle_languages"] for i in go["items"]}
    if set(pi) != set(gi):
        bad.append("item id sets differ: py=%s go=%s" % (sorted(pi), sorted(gi)))
    for iid in sorted(set(pi) & set(gi)):
        if pi[iid] != gi[iid]:
            bad.append("item %d subtitle_languages: py=%r go=%r" % (iid, pi[iid], gi[iid]))

    if pr != gr:
        bad.append("rounds differ:\n  py=%s\n  go=%s" % (pr, gr))

    print("cursor: py=%s go=%s" % (py["cursor"], go["cursor"]))
    print("streams: py=%d go=%d" % (len(ps), len(gs)))
    print("items: py=%d go=%d" % (len(pi), len(gi)))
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
