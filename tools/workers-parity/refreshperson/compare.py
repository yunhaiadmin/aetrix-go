"""Compare refreshperson parity dumps + round stats.
Usage: compare.py <py-dump.json> <go-dump.json> <py-rounds.json> <go-rounds.json>
- emby_people: same id set; per id exact (item_id, name, role, image,
  person_tmdb_id). A row deleted on one side only is a diff.
- stats: deduplicated + images_fixed must match (elapsed_sec ignored).
Exit 0 PARITY OK, else 1 PARITY FAIL with per-field diffs.
"""
import json
import sys

py_dump, go_dump, py_rounds, go_rounds = sys.argv[1:5]
with open(py_dump) as fh:
    py = json.load(fh)
with open(go_dump) as fh:
    go = json.load(fh)
with open(py_rounds) as fh:
    py_r = json.load(fh)[0]
with open(go_rounds) as fh:
    go_r = json.load(fh)[0]

FIELDS = ("item_id", "name", "role", "image", "person_tmdb_id")
py_rows = {r["id"]: r for r in py["people"]}
go_rows = {r["id"]: r for r in go["people"]}
print("people: py=%d go=%d" % (len(py_rows), len(go_rows)))
diffs = []
for pid in sorted(set(py_rows) | set(go_rows)):
    if pid not in py_rows:
        diffs.append("person %s: missing on py side" % pid)
        continue
    if pid not in go_rows:
        diffs.append("person %s: missing on go side" % pid)
        continue
    for f in FIELDS:
        if py_rows[pid][f] != go_rows[pid][f]:
            diffs.append("person %s %s: py=%r go=%r"
                         % (pid, f, py_rows[pid][f], go_rows[pid][f]))
print("rounds: py=%s" % (py_r,))
print("rounds: go=%s" % (go_r,))
for k in ("deduplicated", "images_fixed"):
    if py_r.get(k) != go_r.get(k):
        diffs.append("round %s: py=%r go=%r" % (k, py_r.get(k), go_r.get(k)))
if diffs:
    print("PARITY FAIL")
    for d in diffs:
        print("  - " + d)
    sys.exit(1)
print("PARITY OK")
