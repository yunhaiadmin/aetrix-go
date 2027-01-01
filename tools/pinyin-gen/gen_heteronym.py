#!/usr/bin/env python3
"""Generate internal/workers/pinyin/data/heteronym_initials.json.

Source: pypinyin 0.55.0 (pinned version, same as singles/phrases).
For every character in PINYIN_DICT, take all heteronym readings in
Style.NORMAL, keep the distinct first letters in reading order, and
emit only characters with more than one distinct first letter
(char -> letters, e.g. "长" -> "zc", "重" -> "zct").

Run from the repo root with a python that has pypinyin==0.55.0:

    python3 tools/pinyin-gen/gen_heteronym.py
"""
import json

from pypinyin import Style, pinyin
from pypinyin.constants import PINYIN_DICT

OUT = "internal/workers/pinyin/data/heteronym_initials.json"


def main() -> None:
    out = {}
    for code in PINYIN_DICT:
        ch = chr(code)
        readings = pinyin(ch, style=Style.NORMAL, heteronym=True)[0]
        letters = []
        for r in readings:
            if r and r[0].isalpha() and r[0] not in letters:
                letters.append(r[0])
        if len(letters) > 1:
            out[ch] = "".join(letters)
    with open(OUT, "w", encoding="utf-8") as f:
        json.dump(out, f, ensure_ascii=False, sort_keys=True,
                  separators=(",", ":"))
    print(f"{OUT}: {len(out)} heteronym chars")


if __name__ == "__main__":
    main()
