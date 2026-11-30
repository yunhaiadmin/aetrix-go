package pinyin

import (
	"strings"
)

// Initials replicates pinyin_sort.pinyin_initials (Style.FIRST_LETTER):
// the name is trimmed; without a basic CJK character it is simply
// lowercased; otherwise every character contributes the first letter of
// its first reading and non-Han characters pass through, after which
// everything outside [a-z0-9] is dropped (falling back to the lowercased
// name when nothing survives).
//
// Porting note: readings come from the per-character singles table
// only — pypinyin additionally adjusts polyphonic characters inside
// known phrases, so initials of a polyphone inside a phrase may differ
// from pypinyin's phrase-adjusted first letter (registered deviation
// D-S2-13 in the scan-scrape spec; sort keys only, no identity impact).
func Initials(name string) string {
	load()
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if !hasBasicCJK(name) {
		return strings.ToLower(name)
	}
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		if isHan(r) {
			if p, ok := singles[r]; ok && p != "" {
				b.WriteByte(p[0])
			} else {
				b.WriteRune(r)
			}
		} else {
			b.WriteRune(r)
		}
	}
	if out := compact(b.String()); out != "" {
		return out
	}
	return strings.ToLower(name)
}

// MakeSortName replicates pinyin_sort.make_sort_name: pinyin initials
// when PINYIN_SORT_ENABLED is on (the caller supplies the flag, which
// Python reads once at import from the environment) and the name has a
// basic CJK character; the lowercased name otherwise.
func MakeSortName(name string, enabled bool) string {
	if name == "" {
		return ""
	}
	if enabled && hasBasicCJK(name) {
		return Initials(name)
	}
	return strings.ToLower(name)
}
