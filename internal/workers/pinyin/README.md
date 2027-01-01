# pinyin — pypinyin-compatible pinyin_full for Go

`Full(name)` replicates `backend/emby_server/pinyin_sort.py::pinyin_full`
exactly, including its `_has_cjk` guard (see below). It feeds `title_key`
in the item-sort projection.

## Why a port, not go-pinyin

go-pinyin was measured against pypinyin 0.55.0 on 256 real titles and
disagreed on **113/256 (44%)**: it only has per-character default readings,
while pypinyin resolves polyphones phrase-level (重庆 chongqing not
zhongqing, 朝阳 zhaoyang not chaoyang, 长津湖 zhangjinhu not changjinhu).
A 44% title_key fork would fail parity, so pypinyin's data and algorithm
are ported instead.

## Exact shape of pinyin_full

```python
if the name has no character in U+4E00..U+9FFF (_has_cjk guard):
    return compact(name)               # pypinyin never runs
else:
    full = join(pypinyin.pinyin(name, style=Style.NORMAL) per char)
    return compact(full) or compact(name)
```

`compact` lowercases and drops everything outside `[a-z0-9]`. The guard
matters: characters pypinyin knows but that sit outside U+4E00..U+9FFF
(e.g. 〇 U+3007, CJK Extension A 㐀 U+3400) take the compact path, so
`pinyin_full("〇") == ""` while pypinyin alone would say `"ling"`. This was
caught by an edge-case test, not by the golden set.

## Algorithm (pypinyin 0.55.0)

1. `simple_seg`: split into maximal Han / non-Han runs (`RE_HANS` ranges).
2. Han runs: mmseg with `no_non_phrases=True` — repeatedly take the longest
   phrase (a `PHRASES_DICT` key) starting at the current position; if no
   phrase starts there, emit one character.
3. Phrase hit → per-character first readings; otherwise per-character first
   reading from `PINYIN_DICT`; a Han character with no entry is kept as-is.
4. Readings are Style.NORMAL (tone marks stripped, ü → v).
5. Non-Han runs pass through unchanged; final compact lowercases and drops
   everything outside `[a-z0-9]`.

Only first readings are needed, so the vendored data is compact:

- `data/singles.json` — char → NORMAL first reading (41,923 entries)
- `data/phrases.json` — phrase → concatenated NORMAL first readings
  (47,111 entries, max phrase length 10 runes)

## Regeneration

If cedar-stack upgrades pypinyin, regenerate from the pinned version:

```sh
python3 tools/pinyin-gen/gen.py
```

The generator uses pypinyin's own style converter, so stored NORMAL forms
match production output by construction. Source: pypinyin 0.55.0 (MIT).

## Verification

- `testdata/titles_golden.txt`: 256 real titles with pypinyin 0.55.0
  `pinyin_full` output (tab-separated `title<TAB>full`).
- Edge cases in `pinyin_test.go` (empty, ASCII, polyphone phrases,
  ü → v, the `_has_cjk` guard cases 〇 / 㐀 / 〇二, mixed scripts,
  roman numerals).
- Large sampled verification against pypinyin 0.55.0, run during
  development (2026-11-30): **46,169 cases, 0 mismatches** — all 41,923
  single characters, 3,000 sampled phrases, 1,000 random concatenations
  of phrases/chars/ASCII/digits/punctuation, and the 256 golden titles.
  The harness scripts live in `/tmp/pinyin-verify/` on the test machine,
  not in this repo.
- `pinyin_initials` (Style.FIRST_LETTER) is intentionally not ported:
  nothing in this batch uses it.

## Heteronym initials variants (2027-01-01)

`Initials` takes each character's first reading only, so 长津湖 is
stored as `zjh` and a user typing `cjh` (chang) finds nothing;
重庆森林 is `zqsl`, not `cqsl`. `InitialsVariants(name)` returns the
space-separated alternative initials strings (excluding the primary),
bounded to `MaxInitialsVariants` (32) combinations, fewest
substitutions first. It feeds the `pinyin_initials_variants` column;
search ILIKE and scoring match per variant string. The primary
columns and projection keys are unchanged.

Data: `data/heteronym_initials.json` — char → distinct first letters
of all heteronym readings (Style.NORMAL, reading order; 5,721 chars
with more than one distinct first letter), generated from pypinyin
0.55.0 by `tools/pinyin-gen/gen_heteronym.py`.
