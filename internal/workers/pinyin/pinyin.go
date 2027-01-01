// Package pinyin is a faithful Go port of the one pypinyin call the
// item-sort projection needs: backend/emby_server/pinyin_sort.py
// pinyin_full, used by item_sort_projection.compute_keys to build title_key.
//
// pinyin_full is NOT a bare pypinyin call; its exact shape is:
//
//	if the name has no character in U+4E00..U+9FFF (_has_cjk guard):
//	    return compact(name)               // pypinyin never runs
//	else:
//	    full = join(pypinyin.pinyin(name, style=Style.NORMAL) per char)
//	    return compact(full) or compact(name)
//
// where compact lowercases and drops everything outside [a-z0-9]. The guard
// matters: characters pypinyin knows but that sit outside U+4E00..U+9FFF
// (e.g. 〇 U+3007, CJK Extension A 㐀 U+3400) take the compact path, so
// pinyin_full("〇") == "" while pypinyin alone would say "ling".
//
// The pypinyin half is ported from pypinyin 0.55.0 (the version pinned by
// cedar-stack):
//   - simple_seg: split the string into maximal runs of Han / non-Han
//     characters (RE_HANS in pypinyin/constants.py).
//   - Han runs are segmented by mmseg with no_non_phrases=True: take the
//     longest phrase (PHRASES_DICT key) starting at the current position;
//     if no phrase starts there, emit a single character.
//   - A segment found in PHRASES_DICT contributes its per-character first
//     readings; otherwise each character contributes its first reading from
//     PINYIN_DICT; a Han character with no entry is kept as-is.
//   - Readings are converted to Style.NORMAL (tone marks stripped, ü -> v).
//   - Non-Han runs pass through unchanged; the final compact step lowercases
//     and drops everything outside [a-z0-9].
//
// Data: only first readings are vendored, generated from pypinyin 0.55.0 by
// tools/pinyin-gen/gen.py (which uses pypinyin's own style converter, so the
// stored NORMAL forms match production exactly):
//   - data/singles.json: char -> NORMAL first reading (41,923 entries)
//   - data/phrases.json: phrase -> concatenated NORMAL first readings
//     (47,111 entries, max phrase length 10 runes)
//
// Equivalence is verified against pypinyin 0.55.0 on the 256-title golden
// set in testdata/titles_golden.txt plus a large sampled verification run
// (see README.md). go-pinyin was measured and rejected: 113/256 titles
// differed (44%) because it lacks phrase-level readings.
package pinyin

import (
	_ "embed"
	"encoding/json"
	"strings"
	"sync"
	"unicode/utf8"
)

//go:embed data/singles.json
var singlesJSON []byte

//go:embed data/phrases.json
var phrasesJSON []byte

//go:embed data/heteronym_initials.json
var heteronymInitialsJSON []byte

var (
	loadOnce     sync.Once
	singles      map[rune]string
	phrases      map[string]string
	maxPhraseLen int
	// heteronymInitials: 多音字 → 全部异读首字母（pypinyin 0.55.0
	// heteronym，distinct 首字母按读音序，如 长→"zc"、重→"zct"；
	// 只收首字母不止一种的字，生成脚本 tools/pinyin-gen/
	// gen_heteronym.py）。InitialsVariants 用。
	heteronymInitials map[rune]string
)

func load() {
	loadOnce.Do(func() {
		var rawSingles map[string]string
		if err := json.Unmarshal(singlesJSON, &rawSingles); err != nil {
			panic("pinyin: corrupt embedded singles.json: " + err.Error())
		}
		singles = make(map[rune]string, len(rawSingles))
		for k, v := range rawSingles {
			r, _ := utf8.DecodeRuneInString(k)
			singles[r] = v
		}
		if err := json.Unmarshal(phrasesJSON, &phrases); err != nil {
			panic("pinyin: corrupt embedded phrases.json: " + err.Error())
		}
		for k := range phrases {
			if n := utf8.RuneCountInString(k); n > maxPhraseLen {
				maxPhraseLen = n
			}
		}
		var rawHetero map[string]string
		if err := json.Unmarshal(heteronymInitialsJSON, &rawHetero); err != nil {
			panic("pinyin: corrupt embedded heteronym_initials.json: " + err.Error())
		}
		heteronymInitials = make(map[rune]string, len(rawHetero))
		for k, v := range rawHetero {
			r, _ := utf8.DecodeRuneInString(k)
			heteronymInitials[r] = v
		}
	})
}

// hanRanges is pypinyin.constants.RE_HANS (UCS4 build): the character ranges
// that count as "has pinyin" characters for segmentation purposes.
var hanRanges = [][2]rune{
	{0x3007, 0x3007}, // 〇
	{0xE815, 0xE864},
	{0xFA18, 0xFA18},
	{0x3400, 0x4DBF},   // CJK Extension A
	{0x4E00, 0x9FFF},   // CJK Unified
	{0xF900, 0xFAFF},   // CJK Compatibility
	{0x20000, 0x2A6DF}, // CJK Extension B
	{0x2A703, 0x2B73F}, // CJK Extension C
	{0x2B740, 0x2B81D}, // CJK Extension D
	{0x2B825, 0x2BF6E}, // CJK Extension E
	{0x2C029, 0x2CE93}, // CJK Extension F
	{0x2D016, 0x2D016},
	{0x2D11B, 0x2EBD9},
	{0x2F80A, 0x2FA1F}, // CJK Compatibility Supplement
	{0x30000, 0x3134A}, // CJK Extension G
	{0x300F7, 0x31288},
	{0x30EDD, 0x30EDD},
	{0x30EDE, 0x30EDE},
	{0x31350, 0x32389},
}

func isHan(r rune) bool {
	for _, rg := range hanRanges {
		if r >= rg[0] && r <= rg[1] {
			return true
		}
	}
	return false
}

// hasBasicCJK replicates pinyin_sort._has_cjk: any rune in U+4E00..U+9FFF.
// Note the range is much narrower than RE_HANS above.
func hasBasicCJK(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}

// Full returns pinyin_full(name): the Style.NORMAL pinyin of name with every
// non [a-z0-9] character removed and the result lowercased. An empty or
// whitespace-only name yields "". Names without a basic CJK character never
// reach pypinyin: they are compacted directly.
func Full(name string) string {
	load()
	if strings.TrimSpace(name) == "" {
		return ""
	}
	if !hasBasicCJK(name) {
		return compact(name)
	}
	var b strings.Builder
	b.Grow(len(name))
	rs := []rune(name)
	for i := 0; i < len(rs); {
		if isHan(rs[i]) {
			j := i
			for j < len(rs) && isHan(rs[j]) {
				j++
			}
			convertHanRun(&b, rs[i:j])
			i = j
		} else {
			// Non-Han run: pypinyin keeps it as a single item, unchanged.
			j := i
			for j < len(rs) && !isHan(rs[j]) {
				j++
			}
			b.WriteString(string(rs[i:j]))
			i = j
		}
	}
	if out := compact(b.String()); out != "" {
		return out
	}
	return compact(name)
}

// convertHanRun segments one Han run with mmseg (no_non_phrases=True) and
// appends the first readings.
func convertHanRun(b *strings.Builder, rs []rune) {
	for len(rs) > 0 {
		n := len(rs)
		if n > maxPhraseLen {
			n = maxPhraseLen
		}
		hit := 0
		for l := n; l >= 1; l-- {
			if _, ok := phrases[string(rs[:l])]; ok {
				hit = l
				break
			}
		}
		if hit > 0 {
			b.WriteString(phrases[string(rs[:hit])])
			rs = rs[hit:]
			continue
		}
		r := rs[0]
		if p, ok := singles[r]; ok {
			b.WriteString(p)
		} else {
			// Han character with no pinyin entry: pypinyin keeps the
			// character; compact() below drops it as non [a-z0-9].
			b.WriteRune(r)
		}
		rs = rs[1:]
	}
}

// compact replicates pinyin_sort._compact_key: lowercase, keep [a-z0-9].
func compact(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}
