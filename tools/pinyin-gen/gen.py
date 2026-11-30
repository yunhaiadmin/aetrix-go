#!/usr/bin/env python3
"""Generate compact pypinyin first-reading data for the Go pinyin port.

Reads pypinyin 0.55.0 (the version pinned by cedar-stack) and emits:
  singles.json: {char: NORMAL first reading} for every PINYIN_DICT entry
  phrases.json: {phrase: concatenated NORMAL first readings} for every PHRASES_DICT entry

The NORMAL form is produced by pypinyin's own style converter, so the data
matches production pypinyin output exactly. Only the first reading of each
character is kept: that is all pinyin_full (Style.NORMAL, heteronym=False)
ever consumes.

Run from the worktree root:
  python3 tools/pinyin-gen/gen.py
"""
import json
import os

from pypinyin import pinyin_dict, phrases_dict
from pypinyin import Style
from pypinyin.style import convert as convert_style


def normal(reading, han):
    out = convert_style(reading, Style.NORMAL, strict=True, default=reading, han=han)
    return out


def main():
    out_dir = os.path.join(
        os.path.dirname(os.path.abspath(__file__)), "..", "..",
        "internal", "workers", "pinyin", "data",
    )
    os.makedirs(out_dir, exist_ok=True)

    singles = {}
    inventory = set()
    for codepoint, readings in pinyin_dict.pinyin_dict.items():
        first = readings.split(",")[0]
        assert first, f"empty first reading for U+{codepoint:04X}"
        han = chr(codepoint)
        n = normal(first, han)
        assert n, f"empty NORMAL form for U+{codepoint:04X} ({first!r})"
        singles[han] = n
        inventory.update(n)

    phrases = {}
    max_len = 0
    for phrase, per_char in phrases_dict.phrases_dict.items():
        assert len(phrase) == len(per_char), f"phrase/reading length mismatch: {phrase!r}"
        parts = []
        for han, readings in zip(phrase, per_char):
            assert readings, f"empty readings for {han!r} in phrase {phrase!r}"
            parts.append(normal(readings[0], han))
        phrases[phrase] = "".join(parts)
        max_len = max(max_len, len(phrase))

    print(f"singles: {len(singles)} entries, NORMAL char inventory: {sorted(inventory)!r}")
    print(f"phrases: {len(phrases)} entries, max phrase length: {max_len} chars")
    assert inventory <= set("abcdefghijklmnopqrstuvwxyzü"), f"unexpected chars: {sorted(inventory)}"

    with open(os.path.join(out_dir, "singles.json"), "w", encoding="utf-8") as f:
        json.dump(singles, f, ensure_ascii=False, sort_keys=True, separators=(",", ":"))
    with open(os.path.join(out_dir, "phrases.json"), "w", encoding="utf-8") as f:
        json.dump(phrases, f, ensure_ascii=False, sort_keys=True, separators=(",", ":"))
    print("wrote", out_dir)


if __name__ == "__main__":
    main()
