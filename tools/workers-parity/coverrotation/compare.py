"""Compare Python vs Go final states for cover daily rotation.

Usage: compare.py <py-dump.json> <go-dump.json> <py-rounds.json>
                  <go-rounds.json> <py-img-dir> <go-img-dir> <phase>

Hard checks: library rows equal (cover_path normalized), date marker
equal, image file set equal (normalized relpath), per-file
(format, w, h) equal; rounds: py enqueued == go selected, py done ==
go rendered, py failed == go failed.
Visual checks per re-rendered cover (both sides PIL-decoded): size
1920x1080 WEBP; template layout probes (panel/base pixel, title-region
luminance proves text present, card-row region differs from panel ink);
48x27 downscale mean abs diff reported, hard-fail if > 25.
Side-by-side contact sheets are written to /tmp/cr-parity/compare/<phase>/.
Exit 0 = PARITY OK, 1 = mismatch.
"""
import json
import os
import sys

from PIL import Image

SHEET_DIR = "/tmp/cr-parity/compare"


def lum(img, box):
    crop = img.crop(box).convert("L")
    px = list(crop.getdata())
    return sum(px) / len(px)


def mean_rgb(img, box):
    crop = img.crop(box).convert("RGB")
    px = list(crop.getdata())
    n = len(px)
    return tuple(sum(p[i] for p in px) / n for i in range(3))


def find_file(img_dir, normalized_rel):
    for root, _dirs, names in os.walk(img_dir):
        for name in names:
            rel = os.path.relpath(os.path.join(root, name), img_dir)
            import re
            if re.sub(r"\.[0-9a-f]{8}\.webp$", ".<VER>.webp", rel) == normalized_rel:
                return os.path.join(root, name)
    return None


def main():
    (py_dump, go_dump, py_rounds, go_rounds,
     py_dir, go_dir, phase) = sys.argv[1:8]
    py = json.load(open(py_dump))
    go = json.load(open(go_dump))
    pr = json.load(open(py_rounds))
    gr = json.load(open(go_rounds))
    bad = []

    if py["marker"] != go["marker"]:
        bad.append("marker: py=%s go=%s" % (py["marker"], go["marker"]))
    if py["libraries"] != go["libraries"]:
        for a, b in zip(py["libraries"], go["libraries"]):
            if a != b:
                bad.append("library %s differs:\n  py=%s\n  go=%s"
                           % (a["id"], a, b))

    pf = {f["rel"]: f for f in py["files"]}
    gf = {f["rel"]: f for f in go["files"]}
    for rel in sorted(set(pf) - set(gf)):
        bad.append("file only in python: %s" % rel)
    for rel in sorted(set(gf) - set(pf)):
        bad.append("file only in go: %s" % rel)
    for rel in sorted(set(pf) & set(gf)):
        a, b = pf[rel], gf[rel]
        if (a["format"], a["w"], a["h"]) != (b["format"], b["w"], b["h"]):
            bad.append("file %s: py=(%s %dx%d) go=(%s %dx%d)"
                       % (rel, a["format"], a["w"], a["h"],
                          b["format"], b["w"], b["h"]))

    py_done = sum(1 for v in pr.get("statuses", {}).values() if v == "done")
    py_failed = sum(1 for v in pr.get("statuses", {}).values() if v == "failed")
    go_sel = gr.get("selected") or 0
    go_rend = gr.get("rendered") or 0
    go_fail = gr.get("failed") or 0
    if pr.get("enqueued") != go_sel:
        bad.append("rounds selected: py enqueued=%s go selected=%s"
                   % (pr.get("enqueued"), go_sel))
    if py_done != go_rend:
        bad.append("rounds rendered: py done=%s go rendered=%s"
                   % (py_done, go_rend))
    if py_failed != go_fail:
        bad.append("rounds failed: py=%s go=%s" % (py_failed, go_fail))

    # ---- visual equivalence for every re-rendered cover ----
    sheet_dir = os.path.join(SHEET_DIR, phase)
    os.makedirs(sheet_dir, exist_ok=True)
    visual_notes = []
    for a, b in zip(py["libraries"], go["libraries"]):
        rel = a["cover_path"]
        if not rel or not rel.startswith("library-covers/"):
            continue
        if a["cover_source"] != "generated":
            continue
        ppath = find_file(py_dir, rel)
        gpath = find_file(go_dir, rel)
        if not ppath or not gpath:
            continue  # unchanged pre-existing cover; set equality already checked
        if os.path.basename(ppath) in ("old-1.webp", "old-2.webp",
                                       "old-3.webp", "old-9.webp",
                                       "old-11.webp"):
            continue  # pre-existing file, not a fresh render
        with Image.open(ppath) as pim, Image.open(gpath) as gim:
            pimg = pim.convert("RGB")
            gimg = gim.convert("RGB")
        if pimg.size != (1920, 1080) or gimg.size != (1920, 1080):
            bad.append("lib %s cover size: py=%s go=%s"
                       % (a["id"], pimg.size, gimg.size))
            continue
        small_p = pimg.resize((48, 27))
        small_g = gimg.resize((48, 27))
        diff = sum(abs(x - y) for x, y in zip(small_p.tobytes(),
                                              small_g.tobytes())) \
            / (48 * 27 * 3)
        visual_notes.append("lib %s (%s): mean abs diff %.2f"
                            % (a["id"], a["cover_template"], diff))
        if diff > 25:
            bad.append("lib %s visual diff too large: %.2f" % (a["id"], diff))
        tpl = a["cover_template"]
        for side, img in (("py", pimg), ("go", gimg)):
            if tpl == "poster":
                px = img.getpixel((30, 30))
                if any(abs(px[i] - (13, 16, 24)[i]) > 14 for i in range(3)):
                    bad.append("lib %s %s poster panel pixel=%s"
                               % (a["id"], side, px))
                if lum(img, (60, 170, 760, 340)) < 28:
                    bad.append("lib %s %s poster title region too dark "
                               "(text missing?)" % (a["id"], side))
                card_mean = mean_rgb(img, (1034, 620, 1626, 890))
                if sum(abs(card_mean[i] - (13, 16, 24)[i])
                       for i in range(3)) < 25:
                    bad.append("lib %s %s poster card row looks empty"
                               % (a["id"], side))
            elif tpl == "filmstrip":
                px = img.getpixel((10, 10))
                if any(abs(px[i] - (24, 28, 40)[i]) > 14 for i in range(3)):
                    bad.append("lib %s %s filmstrip bg pixel=%s"
                               % (a["id"], side, px))
                if lum(img, (400, 690, 1520, 810)) < 32:
                    bad.append("lib %s %s filmstrip title region too dark"
                               % (a["id"], side))
            elif tpl == "visual":
                if lum(img, (80, 780, 950, 970)) < 24:
                    bad.append("lib %s %s visual title region too dark"
                               % (a["id"], side))
        sheet = Image.new("RGB", (640, 720), (24, 24, 24))
        sheet.paste(pimg.resize((640, 360)), (0, 0))
        sheet.paste(gimg.resize((640, 360)), (0, 360))
        sheet.save(os.path.join(sheet_dir, "lib%s.png" % a["id"]))

    print("marker: py=%s go=%s" % (py["marker"], go["marker"]))
    print("libraries: py=%d go=%d; files: py=%d go=%d"
          % (len(py["libraries"]), len(go["libraries"]),
             len(pf), len(gf)))
    print("rounds: py=%s go=%s" % (pr, gr))
    for note in visual_notes:
        print("visual:", note)
    print("contact sheets:", sheet_dir)
    if bad:
        print("PARITY FAIL")
        for b in bad:
            print("  -", b)
        return 1
    print("PARITY OK")
    return 0


if __name__ == "__main__":
    sys.exit(main())
