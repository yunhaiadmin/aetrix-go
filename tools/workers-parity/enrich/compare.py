"""Compare enrich parity dumps. Usage: compare.py <py.json> <go.json>.
Exit 0 PARITY OK, else 1 with per-field diffs.
"""
import json
import sys

with open(sys.argv[1]) as fh:
    py = json.load(fh)
with open(sys.argv[2]) as fh:
    go = json.load(fh)

diffs = []


def cmp_rows(section, keyfn, fields):
    pr = {keyfn(r): r for r in py[section]}
    gr = {keyfn(r): r for r in go[section]}
    print("%s: py=%d go=%d" % (section, len(pr), len(gr)))
    for k in sorted(set(pr) | set(gr), key=str):
        if k not in pr:
            diffs.append("%s %s: missing on py side" % (section, k))
            continue
        if k not in gr:
            diffs.append("%s %s: missing on go side" % (section, k))
            continue
        for f in fields:
            if pr[k].get(f) != gr[k].get(f):
                diffs.append("%s %s %s: py=%r go=%r"
                             % (section, k, f, pr[k].get(f), gr[k].get(f)))


ITEM_FIELDS = (
    "item_type", "name", "production_year", "overview", "genres",
    "community_rating", "tmdb_id", "imdb_id", "external_ids",
    "metadata_source", "primary_image_url", "poster_path",
    "backdrop_path", "backdrop_image_url", "enrich_status", "enrich_attempts",
    "enrich_priority", "enrich_next_retry_at", "enrich_last_error",
    "enrich_none_reschedules", "enrich_failed_reschedules",
    "enrich_field_refill_done", "metadata_locked", "manual_unbound",
    "series_id", "season_number", "episode_number", "last_scraped_at",
    "poster_blur_hash", "backdrop_blur_hash", "metadata_runtime_ticks",
)
cmp_rows("items", lambda r: r["id"], ITEM_FIELDS)
cmp_rows("people", lambda r: (r["item_id"], r["sort_order"], r["name"]),
         ("role", "image", "person_tmdb_id"))
cmp_rows("streams", lambda r: (r["item_id"], r["stream_index"]),
         ("stream_type", "codec", "language", "display_title",
          "is_default", "is_forced", "is_external"))
cmp_rows("stages", lambda r: r["item_id"],
         ("stage", "provider", "external_id", "confidence",
          "rule_pack_version", "rule_pack_hash"))

if diffs:
    print("PARITY FAIL (%d diffs)" % len(diffs))
    for d in diffs:
        print("  - " + d)
    sys.exit(1)
print("PARITY OK")
