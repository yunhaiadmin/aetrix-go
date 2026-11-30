"""Compare Python vs Go final states + round stats.
Usage: compare.py <py-dump.json> <go-dump.json> <py-rounds.json> <go-rounds.json>
Hard checks: ledger rows field-by-field (timestamps: null-ness + date only),
movie_requests status + snapshot structure (checked_at: date only),
proactive notices as a set, round stats key counts.
Exit 0 = PARITY OK, 1 = mismatch.
"""
import json
import sys
from datetime import datetime

STAT_KEYS = ("checked", "opened", "kept_open", "resolved", "clean",
             "tmdb_skipped", "skipped_no_tmdb", "invalidated",
             "requests_closed", "tmdb_calls")
TS_FIELDS = ("first_detected_at", "last_checked_at", "resolved_at")


def ts_date(v):
    """(is_null, date-part): only null-ness + date are asserted."""
    if v is None:
        return (True, None)
    try:
        return (False, datetime.fromisoformat(v).date().isoformat())
    except ValueError:
        return (False, str(v)[:10])


def parse_detail(raw):
    if raw is None:
        return {}
    if isinstance(raw, dict):
        return raw
    try:
        return json.loads(raw)
    except (TypeError, ValueError):
        return {"__unparsable__": raw}


def main():
    py_dump, go_dump, py_rounds, go_rounds = sys.argv[1:5]
    py = json.load(open(py_dump))
    go = json.load(open(go_dump))
    pr = json.load(open(py_rounds))
    gr = json.load(open(go_rounds))
    bad = []

    prec = {r["series_item_id"]: r for r in py["records"]}
    grec = {r["series_item_id"]: r for r in go["records"]}
    if set(prec) != set(grec):
        bad.append("record series ids differ: only-py=%s only-go=%s" % (
            sorted(set(prec) - set(grec)), sorted(set(grec) - set(prec))))
    for sid in sorted(set(prec) & set(grec)):
        a, b = prec[sid], grec[sid]
        for f in ("tmdb_id", "series_name", "library_id",
                  "missing_count", "status"):
            if a[f] != b[f]:
                bad.append("record %s field %s: py=%r go=%r" % (sid, f, a[f], b[f]))
        if parse_detail(a["missing_detail"]) != parse_detail(b["missing_detail"]):
            bad.append("record %s missing_detail: py=%s go=%s" % (
                sid, a["missing_detail"], b["missing_detail"]))
        for f in TS_FIELDS:
            if ts_date(a[f]) != ts_date(b[f]):
                bad.append("record %s %s: py=%s go=%s" % (sid, f, a[f], b[f]))

    preq = {r["id"]: r for r in py["requests"]}
    greq = {r["id"]: r for r in go["requests"]}
    if set(preq) != set(greq):
        bad.append("request ids differ: only-py=%s only-go=%s" % (
            sorted(set(preq) - set(greq)), sorted(set(greq) - set(preq))))
    for rid in sorted(set(preq) & set(greq)):
        a, b = preq[rid], greq[rid]
        if a["status"] != b["status"]:
            bad.append("request %s status: py=%s go=%s" % (rid, a["status"], b["status"]))
        da, db = parse_detail(a["request_detail"]), parse_detail(b["request_detail"])
        for f in ("series_item_id", "missing", "missing_count"):
            if da.get(f) != db.get(f):
                bad.append("request %s snapshot %s: py=%r go=%r" % (rid, f, da.get(f), db.get(f)))
        if ts_date(da.get("checked_at")) != ts_date(db.get("checked_at")):
            bad.append("request %s snapshot checked_at: py=%s go=%s" % (
                rid, da.get("checked_at"), db.get("checked_at")))

    pnot = {(n["kind"], n["subject_id"], n["user_id"], n["title"], n["status"])
            for n in py["notices"]}
    gnot = {(n["kind"], n["subject_id"], n["user_id"], n["title"], n["status"])
            for n in go["notices"]}
    if pnot != gnot:
        bad.append("notices differ: only-py=%s only-go=%s" % (
            sorted(pnot - gnot), sorted(gnot - pnot)))

    ps, gs = (pr[0] if pr else {}), (gr[0] if gr else {})
    for f in ("ran", "reason", "stopped"):
        if (ps.get(f) or "") != (gs.get(f) or ""):
            bad.append("round %s: py=%r go=%r" % (f, ps.get(f), gs.get(f)))
    for f in STAT_KEYS:
        if ps.get(f) != gs.get(f):
            bad.append("round %s: py=%r go=%r" % (f, ps.get(f), gs.get(f)))

    print("records: py=%d go=%d" % (len(prec), len(grec)))
    print("requests: py=%d go=%d" % (len(preq), len(greq)))
    print("notices: py=%d go=%d" % (len(pnot), len(gnot)))
    print("rounds: py=%s" % (ps,))
    print("rounds: go=%s" % (gs,))
    if bad:
        print("PARITY FAIL")
        for b in bad:
            print("  -", b)
        return 1
    print("PARITY OK")
    return 0


if __name__ == "__main__":
    sys.exit(main())
