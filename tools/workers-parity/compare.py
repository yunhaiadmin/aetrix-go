"""Compare parity outcomes between the Python run and the Go run.
Usage: compare.py <py_db> <py_dir> <go_db> <go_dir>
Prints per-item decision table + file inventory diff + verdict."""
import os
import subprocess
import sys

from PIL import Image


def psql(db, sql):
    out = subprocess.run(
        ["docker", "exec", "pg-repro", "psql", "-U", "repro", "-d", db,
         "-At", "-F", "|", "-c", sql],
        capture_output=True, text=True)
    if out.returncode != 0:
        raise RuntimeError(out.stderr)
    return [ln for ln in out.stdout.splitlines() if ln.strip()]


def dump(db, img_dir):
    rows = psql(db, "SELECT id, coalesce(poster_path,chr(1)), coalesce(backdrop_path,chr(1)) FROM emby_items ORDER BY id")
    items = {}
    for ln in rows:
        iid, poster, backdrop = ln.split("|")
        norm = lambda p: p.replace(img_dir, "<IMG>") if p != "\x01" else None
        items[int(iid)] = (norm(poster), norm(backdrop))
    wm = psql(db, "SELECT value FROM system_configs WHERE key=" + chr(39) + "webp_backfill_last_id" + chr(39))
    files = {}
    for root, _dirs, names in os.walk(img_dir):
        for name in names:
            full = os.path.join(root, name)
            rel = os.path.relpath(full, img_dir)
            try:
                with Image.open(full) as im:
                    files[rel] = (im.format, im.size[0], im.size[1], os.path.getsize(full))
            except Exception:
                files[rel] = ("UNDECODABLE", 0, 0, os.path.getsize(full))
    return items, (wm[0] if wm else None), files


def main():
    py_items, py_wm, py_files = dump(sys.argv[1], sys.argv[2])
    go_items, go_wm, go_files = dump(sys.argv[3], sys.argv[4])
    print("watermark: py=%s go=%s %s" % (py_wm, go_wm, "OK" if py_wm == go_wm else "DIFF"))
    bad = 0
    for iid in sorted(py_items):
        a, b = py_items[iid], go_items.get(iid)
        same = a == b
        if not same:
            bad += 1
        print("item %2d: %s py=%s go=%s" % (iid, "OK " if same else "DIFF", a, b))
    # file inventory: compare relpath -> (format, w, h); sizes reported separately
    allf = sorted(set(py_files) | set(go_files))
    fbad = 0
    for rel in allf:
        a, b = py_files.get(rel), go_files.get(rel)
        ka = a[:3] if a else None
        kb = b[:3] if b else None
        if ka != kb:
            fbad += 1
            print("file %s: DIFF py=%s go=%s" % (rel, a, b))
        elif a and b and a[3] != b[3]:
            print("file %s: dims OK, size py=%d go=%d (encoder bytes may differ)" % (rel, a[3], b[3]))
    print("VERDICT items_diff=%d files_diff=%d" % (bad, fbad))


if __name__ == "__main__":
    main()
