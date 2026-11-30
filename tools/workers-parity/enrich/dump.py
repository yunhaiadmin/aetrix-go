"""Dump enrich end state to JSON. Usage: dump.py <DATABASE_URL> <outjson>.

Normalization (see README): timestamps -> "set"/null; local image
paths -> "LOCAL"/""; blur hashes -> "set"/null; last_error -> "set"/null;
external_ids parsed to a dict. Everything else exact.
"""
import json
import sys

import psycopg2

url, out_path = sys.argv[1], sys.argv[2]
conn = psycopg2.connect(url)
try:
    cur = conn.cursor()

    def q(sql, args=()):
        cur.execute(sql, args)
        cols = [d[0] for d in cur.description]
        return [dict(zip(cols, r)) for r in cur.fetchall()]

    items = q("""
        SELECT id, item_type, name, production_year, overview, genres,
               community_rating, tmdb_id, imdb_id, external_ids,
               metadata_source, primary_image_url, poster_path,
               backdrop_path, backdrop_image_url, enrich_status, enrich_attempts,
               enrich_priority, enrich_next_retry_at, enrich_last_error,
               enrich_none_reschedules, enrich_failed_reschedules,
               enrich_field_refill_done, metadata_locked, manual_unbound,
               series_id, season_number, episode_number, last_scraped_at,
               poster_blur_hash, backdrop_blur_hash, metadata_runtime_ticks
        FROM emby_items ORDER BY id""")
    for it in items:
        it["poster_path"] = "LOCAL" if it["poster_path"] else ""
        it["backdrop_path"] = "LOCAL" if it["backdrop_path"] else ""
        it["enrich_next_retry_at"] = "set" if it["enrich_next_retry_at"] else None
        it["last_scraped_at"] = "set" if it["last_scraped_at"] else None
        it["enrich_last_error"] = "set" if it["enrich_last_error"] else None
        it["poster_blur_hash"] = "set" if it["poster_blur_hash"] else None
        it["backdrop_blur_hash"] = "set" if it["backdrop_blur_hash"] else None
        raw = it["external_ids"]
        if raw:
            try:
                it["external_ids"] = json.loads(raw)
            except Exception:
                it["external_ids"] = {"__raw__": raw}
        if it["community_rating"] is not None:
            it["community_rating"] = float(it["community_rating"])

    people = q("""
        SELECT item_id, name, role, image, sort_order, person_tmdb_id
        FROM emby_people ORDER BY item_id, sort_order, name""")

    streams = q("""
        SELECT item_id, stream_index, stream_type, codec, language,
               display_title, is_default, is_forced, is_external
        FROM emby_media_streams WHERE item_id = 10 ORDER BY stream_index""")

    stages = q("""
        SELECT item_id, stage, provider, external_id, confidence,
               rule_pack_version, rule_pack_hash
        FROM enrich_stage_records ORDER BY item_id""")
    for st in stages:
        if st["rule_pack_hash"]:
            st["rule_pack_hash"] = "set"
finally:
    conn.close()
with open(out_path, "w") as fh:
    json.dump({"items": items, "people": people,
               "streams": streams, "stages": stages}, fh, ensure_ascii=False)
print("DUMPED items=%d people=%d streams=%d stages=%d -> %s"
      % (len(items), len(people), len(streams), len(stages), out_path))
