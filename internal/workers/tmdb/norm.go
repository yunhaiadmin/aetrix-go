// TMDB 标题归一化与置信打分管线：逐项复刻 cedar-stack
// backend/emby_server/tmdb.py 的模块级纯函数（_fold_punct /
// _norm_text_base / _norm_text / _clean_query / _search_candidates /
// _query_variants / _hit_score 及 Tier 1.2/1.5/2 口径），外加
// dedup.normalize_name_loose（Q3 宽松候选）。全仓只许这一套归一化
// 口径（横切纪律），繁简表由 zh_t2s.py/zh_s2t.py 机械生成。
package tmdb

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// punctFold 全角标点折半角（_PUNCT_FOLD）。
var punctFold = map[rune]string{
	'：': ":", '，': ",", '。': ".", '！': "!", '？': "?",
	'（': "(", '）': ")", '［': "[", '］': "]", '｛': "{", '｝': "}",
	'、': ",", '；': ";", '／': "/", '＼': "\\", '｜': "|", '％': "%",
	'＃': "#", '＠': "@", '＆': "&", '＊': "*", '＋': "+", '－': "-",
	'＝': "=", '～': "~", '＄': "$", '＾': "^", '｀': "`", '　': " ",
}

func foldPunct(s string) string {
	if s == "" {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if v, ok := punctFold[r]; ok {
			b.WriteString(v)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// normStripRunes _NORM_STRIP_RE 的字符集（空白另由 unicode.IsSpace 覆盖）。
var normStripRunes = map[rune]bool{}

func init() {
	for _, r := range "・·･—-–_.,;:!?()（）《》\"'’‘“”/\\|&+*~^$#@%…‰「」『』〈〉＜＞★☆×″′©®™‖§" {
		normStripRunes[r] = true
	}
}

// normTextBase 归一化基底：全角标点折半角、小写、去全部空白与标点。
// 搜索缓存键只许用这一份（不做繁简/数字折叠）。
func normTextBase(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ToLower(foldPunct(s))
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsSpace(r) || normStripRunes[r] {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func toSimplified(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if v, ok := zhT2S[r]; ok {
			b.WriteRune(v)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func toTraditional(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if v, ok := zhS2T[r]; ok {
			b.WriteRune(v)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var romanDigits = map[rune]string{
	'Ⅰ': "1", 'Ⅱ': "2", 'Ⅲ': "3", 'Ⅳ': "4", 'Ⅴ': "5", 'Ⅵ': "6",
	'Ⅶ': "7", 'Ⅷ': "8", 'Ⅸ': "9", 'Ⅹ': "10", 'Ⅺ': "11", 'Ⅻ': "12",
	'ⅰ': "1", 'ⅱ': "2", 'ⅲ': "3", 'ⅳ': "4", 'ⅴ': "5", 'ⅵ': "6",
	'ⅶ': "7", 'ⅷ': "8", 'ⅸ': "9", 'ⅹ': "10", 'ⅺ': "11", 'ⅻ': "12",
}

var cnDigits = map[rune]int{
	'零': 0, '〇': 0, '一': 1, '二': 2, '三': 3, '四': 4,
	'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
}

func isCNNumeralRune(r rune) bool {
	if _, ok := cnDigits[r]; ok {
		return true
	}
	return r == '十' || r == '百'
}

// parseCNNumeral 中文数字串 → 阿拉伯数字串；解析不了返回 ""（原文保留）。
func parseCNNumeral(run string) string {
	if run == "" {
		return ""
	}
	allDigit := true
	for _, ch := range run {
		if _, ok := cnDigits[ch]; !ok {
			allDigit = false
			break
		}
	}
	if allDigit {
		var b strings.Builder
		for _, ch := range run {
			b.WriteString(strconv.Itoa(cnDigits[ch]))
		}
		return b.String()
	}
	if !strings.ContainsRune(run, '十') && !strings.ContainsRune(run, '百') {
		return ""
	}
	if run == "十" {
		return "10"
	}
	hasReal := false
	for _, ch := range run {
		if d, ok := cnDigits[ch]; ok && d > 0 {
			hasReal = true
			break
		}
	}
	if !hasReal {
		return ""
	}
	val := 0
	pending := -1
	for _, ch := range run {
		if d, ok := cnDigits[ch]; ok {
			pending = d
		} else if ch == '十' {
			p := pending
			if p < 0 {
				p = 1
			}
			val += p * 10
			pending = -1
		} else if ch == '百' {
			p := pending
			if p < 0 {
				p = 1
			}
			val += p * 100
			pending = -1
		} else {
			return ""
		}
	}
	if pending >= 0 {
		val += pending
	}
	return strconv.Itoa(val)
}

// foldNumerals 数字写法归一：罗马数字/中文数字 → 阿拉伯数字。
func foldNumerals(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	runes := []rune(s)
	for i := 0; i < len(runes); {
		r := runes[i]
		if v, ok := romanDigits[r]; ok {
			b.WriteString(v)
			i++
			continue
		}
		if isCNNumeralRune(r) {
			j := i
			for j < len(runes) && isCNNumeralRune(runes[j]) {
				j++
			}
			run := string(runes[i:j])
			if parsed := parseCNNumeral(run); parsed != "" {
				b.WriteString(parsed)
			} else {
				b.WriteString(run)
			}
			i = j
			continue
		}
		b.WriteRune(r)
		i++
	}
	return b.String()
}

// foldFullwidthAlnum 全角字母/数字 → 半角（str.translate 表）。
func foldFullwidthAlnum(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 0xFF10 && r <= 0xFF19:
			b.WriteRune('0' + (r - 0xFF10))
		case r >= 0xFF21 && r <= 0xFF3A:
			b.WriteRune('A' + (r - 0xFF21))
		case r >= 0xFF41 && r <= 0xFF5A:
			b.WriteRune('a' + (r - 0xFF41))
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// NormText 标题比对归一化（全仓唯一口径）：基底 + 繁→简 + 数字折叠
// + 尾部无实义后缀（篇/之）剥离。导出供 metasources 等包共用同一套。
func NormText(s string) string {
	if s == "" {
		return ""
	}
	s = foldFullwidthAlnum(s)
	s = normTextBase(s)
	s = toSimplified(s)
	s = foldNumerals(s)
	runes := []rune(s)
	for i := 0; i < 2; i++ {
		if len(runes) > 2 && (runes[len(runes)-1] == '篇' || runes[len(runes)-1] == '之') {
			runes = runes[:len(runes)-1]
		} else {
			break
		}
	}
	return string(runes)
}

// ---- dedup.normalize_name / normalize_name_loose ----

var trailingBrokenYearRe = regexp.MustCompile(`[(（\[【［]\s*(?:19|20)\d{2}\s*$`)
var trailingYearDigitsRe = regexp.MustCompile(`(?:19|20)\d{2}$`)

// NormalizeNameDedup 复刻 dedup.normalize_name：NFKC、全小写、剥行尾
// 残缺年份后缀、只留字母数字。
func NormalizeNameDedup(name string) string {
	if name == "" {
		return ""
	}
	s := norm.NFKC.String(name)
	s = strings.ToLower(s)
	s = trailingBrokenYearRe.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

const looseParticles = "的之和与特·-＆&・･•"

// NormalizeNameLoose 复刻 dedup.normalize_name_loose（Q3 宽松归一）。
func NormalizeNameLoose(name string) string {
	s := NormalizeNameDedup(name)
	s = trailingYearDigitsRe.ReplaceAllString(s, "")
	extra := strings.ToLower(os.Getenv("SERIES_LOOSE_PARTICLES"))
	particles := map[rune]bool{}
	for _, r := range looseParticles + extra {
		particles[r] = true
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if !particles[r] {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ---- 查询清洗与候选 ----

var (
	junkLatinRe    = regexp.MustCompile(`(?i)(dual|ddp?\s?5\s?1|dd\s?5\s?1|dts\s?hd|dtshd|atmos|truehd|dts(-hd)?|ac3|aac|flac|[234]audios?|[hx]?\s?264|[hx]?\s?265|hevc|avc|bdc|bluray|blu-ray|web-?dl|webrip|hdtv|dvdrip|bdrip|bdmv|remux|1080[ip]|720p|480p|2160p|4k|8k|10bit|s\d{1,2}e\d{1,3}|e\d{1,3}|ep\d{1,3}|d[12]|disc\s?\d|cd[12])`)
	junkCJKRe      = regexp.MustCompile(`(原盘|中字|简繁[\p{L}\p{N}_]{0,3}|繁中|简中|粤语|国语|双语|高码率|重制版|蓝光|特效|花絮|熟肉|生肉)`)
	sepRe          = regexp.MustCompile(`[._\-+]+`)
	spaceRe        = regexp.MustCompile(`\s+`)
	yearTailRe     = regexp.MustCompile(`(?i)[(（\[【]?\s*(?:19|20)\d{2}\s*(?:[-–—~]\s*\d{0,4})?\s*[)）\]】]?\s*(?:年|Season\s*\d{1,2}?)?\s*$`)
	titleRunRe     = regexp.MustCompile(`[\p{Han}\p{Hiragana}\p{Katakana}ーa-zA-Z0-9]+`)
	latinWordRe    = regexp.MustCompile(`[a-zA-Z]{4,}`)
	latinAnyRe     = regexp.MustCompile(`[a-z]`)
	latinAnyCaseRe = regexp.MustCompile(`[a-zA-Z]`)
)

// isPyWordRune 近似 Python 正则 \w（unicode 字母/数字/下划线），
// 用于复刻 \b 边界判定（CJK 字在 Python 里也是 \w）。
func isPyWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// stripJunkTags 去发行标签：拉丁标签按 Python \b 口径过滤，
// CJK 标签无边界直接替换（_QUERY_JUNK_RE）。
func stripJunkTags(s string) string {
	locs := junkLatinRe.FindAllStringIndex(s, -1)
	if len(locs) > 0 {
		runes := []rune(s)
		byteToRune := make(map[int]int, len(runes)+1)
		ri := 0
		for bi := range s {
			byteToRune[bi] = ri
			ri++
		}
		byteToRune[len(s)] = ri
		var b strings.Builder
		last := 0
		for _, loc := range locs {
			rs, re_ := byteToRune[loc[0]], byteToRune[loc[1]]
			prevOK := rs == 0 || !isPyWordRune(runes[rs-1])
			nextOK := re_ >= len(runes) || !isPyWordRune(runes[re_])
			if prevOK && nextOK {
				b.WriteString(s[last:loc[0]])
				b.WriteString(" ")
				last = loc[1]
			}
		}
		b.WriteString(s[last:])
		s = b.String()
	}
	return junkCJKRe.ReplaceAllString(s, " ")
}

// CleanQuery 去发行标签与分隔符，返回可用于搜索的干净查询。
func CleanQuery(name string) string {
	s := stripJunkTags(foldPunct(name))
	s = sepRe.ReplaceAllString(s, " ")
	s = spaceRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func isCJKRune(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) || r == 'ー'
}

func cjkRuns(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, string(cur))
			cur = nil
		}
	}
	for _, r := range s {
		if isCJKRune(r) {
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

// firstRun 首个含 CJK 的标题式词段（_first_run）。
func firstRun(query string) string {
	for _, w := range titleRunRe.FindAllString(query, -1) {
		if len([]rune(w)) >= 2 {
			for _, r := range w {
				if isCJKRune(r) {
					return w
				}
			}
		}
	}
	return ""
}

type searchCand struct {
	Query   string
	FuzzyOK bool
}

// SearchCandidatesQueries 按优先级返回候选查询（_search_candidates）。
func SearchCandidatesQueries(name string, year *int) []searchCand {
	raw := foldPunct(strings.TrimSpace(name))
	cleaned := CleanQuery(name)
	var cands []searchCand
	seen := map[string]bool{}
	add := func(c string, fuzzy bool) {
		if c != "" && !seen[c] {
			seen[c] = true
			cands = append(cands, searchCand{Query: c, FuzzyOK: fuzzy})
		}
	}
	add(cleaned, true)
	add(raw, true)
	add(firstRun(cleaned), true)
	add(toTraditional(cleaned), true)
	add(toTraditional(firstRun(cleaned)), true)
	noYear := yearTailRe.ReplaceAllString(cleaned, " ")
	noYear = strings.Trim(spaceRe.ReplaceAllString(noYear, " "), " -_.()（）")
	if noYear != cleaned {
		add(noYear, true)
	}
	add(strings.Join(cjkRuns(cleaned), " "), false)
	if year != nil && *year != 0 {
		add(strings.TrimSpace(cleaned+" "+strconv.Itoa(*year)), true)
	}
	return cands
}

// queryVariants 一个候选查询的归一化变体：全串、中日韩部分。
func queryVariants(query string) []string {
	var out []string
	if nq := NormText(query); nq != "" {
		out = append(out, nq)
	}
	cjk := NormText(strings.Join(cjkRuns(query), " "))
	if cjk != "" && (len(out) == 0 || out[0] != cjk) {
		out = append(out, cjk)
	}
	return out
}

// lcsLen 最长公共子串长度（按 rune）。
func lcsLen(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 || len(rb) == 0 {
		return 0
	}
	if len(ra) > len(rb) {
		ra, rb = rb, ra
	}
	prev := make([]int, len(ra)+1)
	best := 0
	for _, cb := range rb {
		cur := make([]int, len(ra)+1)
		for i, ca := range ra {
			if ca == cb {
				cur[i+1] = prev[i] + 1
				if cur[i+1] > best {
					best = cur[i+1]
				}
			}
		}
		prev = cur
	}
	return best
}

// latinWords 查询里的拉丁单词（长度≥4，小写）。
func latinWords(query string) []string {
	words := latinWordRe.FindAllString(query, -1)
	for i := range words {
		words[i] = strings.ToLower(words[i])
	}
	return words
}

// ---- hit 字段读取 ----

func hitStr(hit map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := hit[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func hitYearStr(hit map[string]any) string {
	d := hitStr(hit, "first_air_date", "release_date")
	if len(d) > 4 {
		return d[:4]
	}
	return d
}

// hitAliasNames hit 携带的 TMDB 别名标题（alternative_titles）。
func hitAliasNames(hit map[string]any) []string {
	at, _ := hit["alternative_titles"].(map[string]any)
	if at == nil {
		return nil
	}
	var out []string
	for _, key := range []string{"titles", "results"} {
		entries, _ := at[key].([]any)
		for _, e := range entries {
			m, _ := e.(map[string]any)
			if m == nil {
				continue
			}
			if t := hitStr(m, "title", "name"); t != "" {
				out = append(out, t)
			}
		}
	}
	return out
}

// score 置信分数：tier 大者优先，同 tier 比 rank。
type score struct {
	Tier float64
	Rank int
}

func (s score) greater(o score) bool {
	if s.Tier != o.Tier {
		return s.Tier > o.Tier
	}
	return s.Rank > o.Rank
}

// confirmYear 年份二次确认：年份对不上降一级 rank。
func confirmYear(sc score, year *int, hit map[string]any) score {
	if year == nil || *year == 0 {
		return sc
	}
	hy := hitYearStr(hit)
	if hy != "" && hy != strconv.Itoa(*year) {
		sc.Rank--
	}
	return sc
}

// cjkContainRank Tier 1.5（CJK 包含式）：不达标返回 (0,false)。
func cjkContainRank(variants, names []string, hit map[string]any) (int, bool) {
	cjkOK := false
	switch hitStr(hit, "original_language") {
	case "zh", "ja", "ko", "cn", "tw", "hk":
		cjkOK = true
	}
	if !cjkOK {
		if oc, ok := hit["origin_country"].([]any); ok {
			for _, c := range oc {
				if cs, ok := c.(string); ok {
					switch cs {
					case "CN", "TW", "HK", "JP", "KR":
						cjkOK = true
					}
				}
			}
		}
	}
	if !cjkOK {
		for _, r := range hitStr(hit, "original_name") {
			if isCJKRune(r) {
				cjkOK = true
				break
			}
		}
	}
	if !cjkOK {
		return 0, false
	}
	for _, v := range variants {
		vr := []rune(v)
		if latinAnyRe.MatchString(v) || len(vr) < 3 {
			continue
		}
		for _, hn := range names {
			hr := []rune(hn)
			if strings.Contains(hn, v) {
				return -(len(hr) - len(vr)), true
			}
			subset := true
			for _, r := range vr {
				if !strings.ContainsRune(hn, r) {
					subset = false
					break
				}
			}
			if subset && len(hr) <= len(vr)+2 {
				return -(len(hr) - len(vr)), true
			}
		}
	}
	return 0, false
}

// cjkAliasRank Tier 1.2（别名命中兜底）：不达标返回 (0,false)。
func cjkAliasRank(query string, variants []string, year *int, hit map[string]any) (int, bool) {
	if year == nil || *year == 0 {
		return 0, false
	}
	hy := hitYearStr(hit)
	if hy == "" || hy != strconv.Itoa(*year) {
		return 0, false
	}
	if latinAnyCaseRe.MatchString(query) {
		return 0, false
	}
	pure := false
	for _, v := range variants {
		vr := []rune(v)
		if len(vr) < 3 {
			continue
		}
		all := true
		for _, r := range vr {
			if !isCJKRune(r) {
				all = false
				break
			}
		}
		if all {
			pure = true
			break
		}
	}
	if !pure {
		return 0, false
	}
	pop, _ := hit["popularity"].(float64)
	return int(pop), true
}

// HitScore 置信度打分（_hit_score）：nil 表拒绝。
func HitScore(rawName, query string, hit map[string]any, fuzzyOK bool, year *int) *score {
	variants := queryVariants(query)
	var names []string
	for _, k := range []string{"name", "title", "original_name", "original_title"} {
		if v, ok := hit[k].(string); ok {
			if n := NormText(v); n != "" {
				names = append(names, n)
			}
		}
	}
	for _, t := range hitAliasNames(hit) {
		if n := NormText(t); n != "" {
			names = append(names, n)
		}
	}
	if len(variants) == 0 || len(names) == 0 {
		return nil
	}
	nameSet := map[string]bool{}
	for _, n := range names {
		nameSet[n] = true
	}
	for _, v := range variants {
		if nameSet[v] {
			sc := confirmYear(score{Tier: 2, Rank: len([]rune(v))}, year, hit)
			return &sc
		}
	}
	if !fuzzyOK {
		return nil
	}
	for _, w := range latinWords(query) {
		found := false
		for _, hn := range names {
			if strings.Contains(hn, w) {
				found = true
				break
			}
		}
		if !found {
			return nil
		}
	}
	rawNorm := NormText(rawName)
	bestRank := -1
	found := false
	for _, v := range variants {
		if latinAnyRe.MatchString(v) {
			continue
		}
		vr := []rune(v)
		for _, hn := range names {
			hr := []rune(hn)
			lcs := lcsLen(v, hn)
			short := len(vr)
			if len(hr) < short {
				short = len(hr)
			}
			if lcs >= 6 && short > 0 && float64(lcs)/float64(short) >= 0.5 {
				rank := lcsLen(rawNorm, hn)
				if !found || rank > bestRank {
					bestRank = rank
					found = true
				}
			}
		}
	}
	if found {
		sc := confirmYear(score{Tier: 1, Rank: bestRank}, year, hit)
		return &sc
	}
	if rank, ok := cjkContainRank(variants, names, hit); ok {
		sc := confirmYear(score{Tier: 1.5, Rank: rank}, year, hit)
		return &sc
	}
	if rank, ok := cjkAliasRank(query, variants, year, hit); ok {
		sc := confirmYear(score{Tier: 1.2, Rank: rank}, year, hit)
		return &sc
	}
	return nil
}
