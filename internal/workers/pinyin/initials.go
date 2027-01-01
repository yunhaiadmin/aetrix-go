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

// MaxInitialsVariants 是 InitialsVariants 的组合上限（不含主串
// Initials 本身）：多音字多的长标题组合爆炸封顶，超限按「替换位
// 数从少到多」截断——单字异读全保留的概率最高，用户按另一读音
// 打首字母通常只差一两位。
const MaxInitialsVariants = 32

// InitialsVariants 返回 name 的多音字异读首字母变体串（空格分隔，
// 不含 Initials 主串；无多音字/无基本 CJK/主串走回退时返回 ""）。
//
// 背景：Initials 只取每字第一读音，《长津湖》存 "zjh"、用户按
// chang 打 "cjh" 搜不到；《重庆森林》存 "zqsl"、应 "cqsl"。变体
// 列 pinyin_initials_variants 存全部有界组合供搜索 ILIKE/打分命中，
// 主列与投影口径不动。
//
// 组合口径与 Initials 逐字对齐：同一套逐字贡献（Han 取读音首
// 字母、非 Han 过 compact 留 [a-z0-9]），仅多音字位可换异读首
// 字母。生成顺序：先全部单字替换、再双字替换……同替换数内按
// 位置序、异读字母序；总量封顶 MaxInitialsVariants。
func InitialsVariants(name string) string {
	load()
	name = strings.TrimSpace(name)
	if name == "" || !hasBasicCJK(name) {
		return ""
	}
	// primary[i] 是第 i 个保留位的主字母；alts[i] 是该位可换的
	// 异读字母（无多音字为空）。
	var primary []byte
	var alts [][]byte
	for _, r := range name {
		if isHan(r) {
			p, ok := singles[r]
			if !ok || p == "" {
				continue // Initials 里该字过 compact 被丢弃
			}
			primary = append(primary, p[0])
			var alt []byte
			for i := 0; i < len(heteronymInitials[r]); i++ {
				if c := heteronymInitials[r][i]; c != p[0] {
					alt = append(alt, c)
				}
			}
			alts = append(alts, alt)
		} else if c := lowerASCIIAlnum(r); c != 0 {
			primary = append(primary, c)
			alts = append(alts, nil)
		}
	}
	if len(primary) == 0 {
		return "" // Initials 走 lower(name) 回退，无变体可言
	}
	var poly []int
	for i, alt := range alts {
		if len(alt) > 0 {
			poly = append(poly, i)
		}
	}
	if len(poly) == 0 {
		return ""
	}
	out := make([]string, 0, MaxInitialsVariants)
	buf := make([]byte, len(primary))
	copy(buf, primary)
	// 按替换位数 k=1..len(poly) 枚举位置组合，封顶即停。
	var walk func(start, depth, k int)
	walk = func(start, depth, k int) {
		if len(out) >= MaxInitialsVariants {
			return
		}
		if depth == k {
			out = append(out, string(buf))
			return
		}
		for i := start; i < len(poly); i++ {
			pos := poly[i]
			for _, c := range alts[pos] {
				buf[pos] = c
				walk(i+1, depth+1, k)
				if len(out) >= MaxInitialsVariants {
					buf[pos] = primary[pos]
					return
				}
			}
			buf[pos] = primary[pos]
		}
	}
	for k := 1; k <= len(poly) && len(out) < MaxInitialsVariants; k++ {
		walk(0, 0, k)
	}
	return strings.Join(out, " ")
}

// lowerASCIIAlnum 是 compact 对单个非 Han 字符的保留口径：
// 小写后落在 [a-z0-9] 才保留，返回该字节，否则 0。
func lowerASCIIAlnum(r rune) byte {
	switch {
	case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		return byte(r)
	case r >= 'A' && r <= 'Z':
		return byte(r - 'A' + 'a')
	}
	return 0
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
