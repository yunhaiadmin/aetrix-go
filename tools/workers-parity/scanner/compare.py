"""Step-4 S4 scanner parity compare.

Usage: compare.py <py_db_url> <go_db_url> <py_tree> <go_tree>
       [--stats-py FILE --stats-go FILE]

双库终态逐项对账：emby_items（路径归一化 + guid 按相对路径身份
对齐）、emby_media_streams、emby_people、emby_scan_dirs、
directory_scan_snapshots、emby_scan_runs、emby_libraries。
易变列（自增 id、墙钟时间、duration/walk 毫秒）只验存在性/空否，
不比值；file_fingerprint 按 md5(归一路径|size|mtime_ns) 重算验。
"""
import hashlib
import json
import os
import sys

import psycopg2
import psycopg2.extras

ITEM_COLS = [
    "item_type", "name", "sort_name", "original_title", "production_year",
    "scan_title", "scan_year", "file_path", "container", "size",
    "duration_ticks", "bitrate", "width", "height", "video_codec",
    "audio_codec", "audio_languages", "subtitle_languages", "tmdb_id",
    "imdb_id", "overview", "genres", "studios", "official_rating",
    "community_rating", "poster_path", "backdrop_path", "primary_image_url",
    "backdrop_image_url", "probe_status", "enrich_status", "season_number",
    "episode_number", "missing_count", "drive_file_id", "provider_file_id",
    "platforms", "metadata_source", "moov_position", "metadata_runtime_ticks",
]
STREAM_COLS = [
    "stream_index", "stream_type", "codec", "language", "display_title",
    "title", "is_default", "is_forced", "is_external", "external_path",
    "channels", "bit_rate", "frame_rate", "video_range", "profile",
    "level", "pixel_format", "aspect_ratio", "bit_depth", "sample_rate",
    "channel_layout", "sample_format",
]
STATS_KEYS = [
    "added", "updated", "removed", "probed", "probe_queued", "scraped",
    "repaired", "unchanged", "resurrected", "duplicate_files",
    "dirs_new", "dirs_changed", "dirs_due", "dirs_not_due",
]


def item_guid(path):
    return hashlib.md5(("rb:item:" + path.lower()).encode()).hexdigest()


def rel_identities(tree):
    """树内全部候选路径（文件/目录/多集后缀）→ 相对身份。"""
    out = {}
    for dirpath, dirs, files in os.walk(tree):
        for d in dirs:
            full = os.path.join(dirpath, d)
            out[item_guid(full)] = os.path.relpath(full, tree)
        for f in files:
            full = os.path.join(dirpath, f)
            rel = os.path.relpath(full, tree)
            out[item_guid(full)] = rel
            for ep in range(1, 30):
                out[item_guid(f"{full}#E{ep:03d}")] = f"{rel}#E{ep:03d}"
    return out


def norm_path(value, tree):
    if value is None:
        return None
    return value.replace(tree, "$TREE")


def load_side(db_url, tree):
    conn = psycopg2.connect(db_url)
    conn.set_session(readonly=True)
    cur = conn.cursor(cursor_factory=psycopg2.extras.RealDictCursor)
    ident = rel_identities(tree)

    def key_of(guid):
        return ident.get(guid, f"guid:{guid}")

    cur.execute("SELECT id, guid, parent_id, series_id, source_id, item_type, "
                "deleted_at IS NOT NULL AS is_deleted, "
                "merged_into_id IS NOT NULL AS is_merged, "
                "last_scraped_at IS NOT NULL AS has_scraped, "
                "file_fingerprint, size AS fp_size, "
                + ", ".join(ITEM_COLS) + " FROM emby_items ORDER BY guid")
    items = {}
    id2key = {}
    rows = cur.fetchall()
    # 季 guid = md5("rb:item:" + 剧guid + ":S%02d")，链自剧 guid（含树
    # 路径），两侧必然不同：按「剧相对身份 + 季号」补进身份表。
    for r in rows:
        if r["item_type"] == "series":
            skey = key_of(r["guid"])
            for n in range(0, 31):
                ident[item_guid(f"{r['guid']}:S{n:02d}")] = f"season-of:{skey}:S{n:02d}"

    def item_key(r):
        fp = norm_path(r["file_path"], tree)
        if fp:
            if r["guid"] == item_guid(r["file_path"]):
                return fp
            # 多集兄弟行：guid 派生自 path#E%03d
            return f"{fp}#E{r['episode_number']:03d}"
        return key_of(r["guid"])

    for r in rows:
        id2key[r["id"]] = item_key(r)
    for r in rows:
        k = item_key(r)
        doc = {c: r[c] for c in ITEM_COLS}
        doc["file_path"] = norm_path(doc["file_path"], tree)
        doc["poster_path"] = norm_path(doc["poster_path"], tree)
        doc["backdrop_path"] = norm_path(doc["backdrop_path"], tree)
        doc["parent_key"] = id2key.get(r["parent_id"])
        doc["series_key"] = id2key.get(r["series_id"])
        doc["has_source"] = r["source_id"] is not None
        doc["is_deleted"] = r["is_deleted"]
        doc["is_merged"] = r["is_merged"]
        doc["has_scraped"] = r["has_scraped"]
        # 指纹重算验：路径归一后 md5(path|size|mtime_ns)
        fp = r["file_fingerprint"]
        if fp and doc["file_path"]:
            full = doc["file_path"].replace("$TREE", tree)
            try:
                st = os.stat(full)
                expect = hashlib.md5(
                    f"{full}|{r['fp_size']}|{st.st_mtime_ns}".encode()).hexdigest()
                doc["fingerprint_ok"] = (fp == expect)
            except OSError:
                doc["fingerprint_ok"] = None
        else:
            doc["fingerprint_ok"] = None
        items[k] = doc

    cur.execute("SELECT i.id AS item_id, s.* FROM emby_media_streams s "
                "JOIN emby_items i ON i.id = s.item_id ORDER BY i.guid, s.stream_index")
    streams = {}
    for r in cur.fetchall():
        k = id2key[r["item_id"]]
        doc = {c: r[c] for c in STREAM_COLS}
        doc["external_path"] = norm_path(doc["external_path"], tree)
        streams.setdefault(k, []).append(doc)

    cur.execute("SELECT i.id AS item_id, p.name, p.role, p.image, p.sort_order, "
                "p.person_tmdb_id FROM emby_people p "
                "JOIN emby_items i ON i.id = p.item_id "
                "ORDER BY i.guid, p.sort_order, p.name")
    people = {}
    for r in cur.fetchall():
        people.setdefault(id2key[r["item_id"]], []).append(
            {c: r[c] for c in ("name", "role", "image", "sort_order", "person_tmdb_id")})

    cur.execute("SELECT dir_key, fingerprint, next_due_at IS NOT NULL AS has_due, "
                "last_decision FROM emby_scan_dirs ORDER BY dir_key")
    dirs = {norm_path(r["dir_key"], tree): {
        "fingerprint": r["fingerprint"], "has_due": r["has_due"],
        "last_decision": r["last_decision"]} for r in cur.fetchall()}

    cur.execute("SELECT directory_path, listing_fingerprint, entry_count, "
                "next_due_at IS NOT NULL AS has_due "
                "FROM directory_scan_snapshots ORDER BY directory_path")
    snaps = {norm_path(r["directory_path"], tree): {
        "listing_fingerprint": r["listing_fingerprint"],
        "entry_count": r["entry_count"], "has_due": r["has_due"]}
        for r in cur.fetchall()}

    cur.execute("SELECT library_id, status, trigger_kind AS trigger, stats FROM emby_scan_runs "
                "ORDER BY library_id, id")
    runs = []
    for r in cur.fetchall():
        st = json.loads(r["stats"]) if r["stats"] else {}
        runs.append({"library_id": r["library_id"], "status": r["status"],
                     "trigger": r["trigger"],
                     "stats": norm_stats(st),
                     "sources": norm_sources(st.get("sources"), tree)})

    cur.execute("SELECT id, scan_status, item_count, scan_stats FROM emby_libraries ORDER BY id")
    libs = {}
    for r in cur.fetchall():
        st = json.loads(r["scan_stats"]) if r["scan_stats"] else {}
        libs[r["id"]] = {"scan_status": r["scan_status"],
                         "item_count": r["item_count"],
                         "stats": norm_stats(st)}
    conn.close()
    return {"items": items, "streams": streams, "people": people,
            "dirs": dirs, "snaps": snaps, "runs": runs, "libs": libs}


def diff(path, a, b, out):
    if a != b:
        out.append(f"{path}: py={a!r} go={b!r}")


def norm_stats(st):
    return {k: (st.get(k) or 0) for k in STATS_KEYS}


def norm_sources(sources, tree):
    return [
        {"label": norm_path(s.get("label"), tree),
         **{kk: s.get(kk) for kk in
            ("files", "added", "updated", "probed", "scraped",
             "repaired", "unchanged", "error")}}
        for s in (sources or [])]


def compare_maps(name, a, b, out):
    for k in sorted(set(a) | set(b)):
        if k not in a:
            out.append(f"{name}[{k}]: 只在 go 侧")
        elif k not in b:
            out.append(f"{name}[{k}]: 只在 py 侧")
        else:
            diff(f"{name}[{k}]", a[k], b[k], out)


def main():
    py_db, go_db, py_tree, go_tree = sys.argv[1:5]
    py = load_side(py_db, py_tree)
    go = load_side(go_db, go_tree)
    problems = []
    compare_maps("items", py["items"], go["items"], problems)
    compare_maps("streams", py["streams"], go["streams"], problems)
    compare_maps("people", py["people"], go["people"], problems)
    compare_maps("dirs", py["dirs"], go["dirs"], problems)
    compare_maps("snaps", py["snaps"], go["snaps"], problems)
    diff("runs", py["runs"], go["runs"], problems)
    diff("libs", py["libs"], go["libs"], problems)

    args = sys.argv[5:]
    if "--stats-py" in args:
        py_stats = [json.loads(l) for l in open(args[args.index("--stats-py") + 1]) if l.strip()]
        go_stats = [json.loads(l) for l in open(args[args.index("--stats-go") + 1]) if l.strip()]
        for a, b in zip(py_stats, go_stats):
            sa = norm_stats(a.get("stats") or {})
            sb = norm_stats(b.get("stats") or {})
            diff(f"round-stats lib={a.get('library_id')}", sa, sb, problems)
            diff(f"round-sources lib={a.get('library_id')}",
                 norm_sources((a.get("stats") or {}).get("sources"), py_tree),
                 norm_sources((b.get("stats") or {}).get("sources"), go_tree),
                 problems)

    if problems:
        print(f"PARITY FAIL ({len(problems)} diffs)")
        for p in problems[:60]:
            print(" -", p)
        sys.exit(1)
    print(f"PARITY PASS items={len(py['items'])} streams={sum(len(v) for v in py['streams'].values())} "
          f"dirs={len(py['dirs'])} snaps={len(py['snaps'])} runs={len(py['runs'])}")


if __name__ == "__main__":
    main()
