// parse.go — 文件名解析与标题清洗，与 Python scanner.py 的
// parse_media_filename / clean_name / _tidy_name 等纯函数逐项对齐
// （第 4 步 S4 对拍总门：入库字段终态全等，解析口径是核心）。
//
// 移植要点（与 Python re 的已知差异，见 scan-scrape-spec §5.2 D-S4-7）：
//   - Python re 的 \d / \s / \b 是 Unicode 语义，Go RE2 是 ASCII 语义；
//     词边界判定改用手工 rune 检查（wordChar），\d / \s 按 ASCII 走。
//   - Python 的 lookbehind/lookahead 在 RE2 不可用，相关模式改为
//     「裸模式 + 前后字符守卫」的等价实现。
//   - 正则交替的优先级：Go regexp 非 POSIX 模式与 Python 同为
//     leftmost-first，词表顺序逐字照搬。
package scan

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// ---------------------------------------------------------------- 中文数字

var cnDigits = map[rune]int{
	'一': 1, '二': 2, '两': 2, '三': 3, '四': 4, '五': 5,
	'六': 6, '七': 7, '八': 8, '九': 9, '十': 10,
}

var cnUnits = map[rune]int{'十': 10, '百': 100, '千': 1000}

// CnToInt 中文数字 → 整数（scanner.cn_to_int）：支持到千位。
// 解析不了返回 (0, false)（Python 返回 None）。
func CnToInt(text string) (int, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, false
	}
	if isAllDigits(text) {
		n, err := strconv.Atoi(text)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	total, num := 0, 0
	for _, ch := range text {
		if unit, ok := cnUnits[ch]; ok {
			if num == 0 {
				num = 1
			}
			total += num * unit
			num = 0
		} else if d, ok := cnDigits[ch]; ok {
			num = d
		} else {
			return 0, false
		}
	}
	return total + num, true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// toNum 对应 Python _to_num：纯数字直接转，否则走中文数字。
func toNum(g string) (int, bool) {
	g = strings.TrimSpace(g)
	if g == "" {
		return 0, false
	}
	if isAllDigits(g) {
		n, err := strconv.Atoi(g)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return CnToInt(g)
}

// ---------------------------------------------------------------- 词边界工具

// wordChar 近似 Python re 的 \w（Unicode 词字符）。
func wordChar(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) ||
		unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r)
}

// isBoundaryAt 判断字节位置 pos 处是否存在 Python 语义的 \b。
func isBoundaryAt(s string, pos int) bool {
	before := false
	if pos > 0 {
		r, _ := decodeLastRune(s[:pos])
		before = wordChar(r)
	}
	after := false
	if pos < len(s) {
		r, _ := decodeFirstRune(s[pos:])
		after = wordChar(r)
	}
	return before != after
}

func decodeFirstRune(s string) (rune, int) {
	for _, r := range s {
		return r, len(string(r))
	}
	return 0, 0
}

func decodeLastRune(s string) (rune, int) {
	var last rune
	var size int
	for _, r := range s {
		last, size = r, len(string(r))
	}
	return last, size
}

// subWordBounded 以 Python `\b(?:pat)\b` 的语义做全局替换：从左到右在每个
// 位置尝试锚定匹配，前后 \b 都成立才替换，否则前进一个 rune。
// pat 必须是已编译的锚定正则（^ 开头）。
func subWordBounded(anchored *regexp.Regexp, s, repl string) string {
	var b strings.Builder
	pos := 0
	for pos < len(s) {
		loc := anchored.FindStringSubmatchIndex(s[pos:])
		if loc != nil && loc[0] == 0 && loc[1] > 0 &&
			isBoundaryAt(s, pos) && isBoundaryAt(s, pos+loc[1]) {
			b.WriteString(repl)
			pos += loc[1]
			continue
		}
		_, size := decodeFirstRune(s[pos:])
		if size == 0 {
			break
		}
		b.WriteString(s[pos : pos+size])
		pos += size
	}
	if pos < len(s) {
		b.WriteString(s[pos:])
	}
	return b.String()
}

// findWordBounded 找第一个满足 Python \b 两侧边界的匹配，返回 [start, end)。
func findWordBounded(anchored *regexp.Regexp, s string) []int {
	pos := 0
	for pos < len(s) {
		loc := anchored.FindStringSubmatchIndex(s[pos:])
		if loc == nil {
			return nil
		}
		start := pos + loc[0]
		end := pos + loc[1]
		if isBoundaryAt(s, start) && isBoundaryAt(s, end) {
			return []int{start, end}
		}
		_, size := decodeFirstRune(s[start:])
		if size == 0 {
			return nil
		}
		pos = start + size
	}
	return nil
}

// ---------------------------------------------------------------- 集/季模式

var (
	epPatterns = []*regexp.Regexp{
		// SxxEyy：E 与集号之间可夹一个 P 或 E（S01EP09 / S01EE01 两种
		// 实盘写法；无夹字时与原模式逐字等价）。
		regexp.MustCompile(`[Ss](\d{1,2})\s?[\s._-]*[Ee][EePp]?(\d{1,4})`),
		regexp.MustCompile(`(\d{1,2})x(\d{1,4})`),
		regexp.MustCompile(`第\s*([一二三四五六七八九十百千万两\d]{1,6})\s*[集话話]`),
		regexp.MustCompile(`\b[Ee][Pp]\.?\s?(\d{1,4})`),
	}
	epPatternsTV = []*regexp.Regexp{
		regexp.MustCompile(`\b[Ee][Pp]?\.?\s?(\d{1,4})`),
	}
	epRangeRes = []*regexp.Regexp{
		regexp.MustCompile(`[Ss](\d{1,2})\s?[\s._-]*[Ee][EePp]?(\d{1,4})\s*-\s*[Ee]?[EePp]?(\d{1,3})`),
		regexp.MustCompile(`[Ss](\d{1,2})[\s._-]*[Ee][EePp]?(\d{1,4})[Ee][EePp]?(\d{1,3})\b`),
	}
	absEpRe = regexp.MustCompile(`[\s\-_.](\d{1,4})\s*$`)
	// sxxxxRe：Sxxxx 粘连式（S0101 = S01E01），仅 1c 专用（不用
	// searchEP 的通用尾守卫之外的两条专属守卫，见 1c）。
	sxxxxRe = regexp.MustCompile(`[Ss](\d{2})(\d{2})`)
	// yearEpRe：S<4 位年份>E<集号>（S1940E01），仅 1b2 专用：只提集
	// 号、季号不动（季号仍由步骤 2 从目录取，与库内既有季号口径
	// 一致——"Season 1940" → 19，见 parse_corpus Tom.and.Jerry）。
	yearEpRe = regexp.MustCompile(`[Ss](?:19|20)[0-9]{2}[Ee](\d{1,4})`)
	// bracketEpRe：方括号集号（[01] 后紧跟另一组方括号标签，如
	// [01][Ma10p_1080p]）。要求后跟 "["，否则 "[2]" 这类孤立标记
	// （电影名消歧后缀，见 parse_corpus 第四公民/纯标记）会被误提。
	bracketEpRe      = regexp.MustCompile(`\[(\d{1,3})\]\[`)
	seasonPatternsTV = []*regexp.Regexp{
		regexp.MustCompile(`[Ss](\d{1,2})`),
	}
	seasonPatternsAny = []*regexp.Regexp{
		regexp.MustCompile(`(?i)[Ss]eason\s*\.?\s*(\d{1,2})`),
		regexp.MustCompile(`第\s*(\d{1,2})\s*季`),
		regexp.MustCompile(`第\s*([一二三四五六七八九十百]{1,3})\s*季`),
	}
	yearCandRe  = regexp.MustCompile(`(19\d{2}|20\d{2})`)
	cleanRe     = regexp.MustCompile(`[\.\_\-\[\]【】]+`)
	seasonDirRe = regexp.MustCompile(`(?i)^(?:season\s*\.?\s*(?:s?\d{1,4})|s\d{1,4}|第\s*(?:\d{1,2}|[一二三四五六七八九十]{1,3})\s*季)$`)
	bareNumRe   = regexp.MustCompile(`^\d{1,2}$`)
)

// Go RE2 不支持 lookahead：EP 模式尾部的 (?!\d) 在匹配后手工校验
// （下一字符不是数字）。seasonPatternsTV 的 (?<![A-Za-z0-9]) 前守卫与
// (?![\dEe]) 后守卫同理，见 searchSeasonTV。

// searchEP 在 text 上找 pat 的第一个合法匹配：EP_PATTERNS 尾部的 (?!\d)
// 守卫（后一字符不是数字）逐个候选校验；带 \b 前缀的模式（EP / 独立 E）
// 再按 Python 的 Unicode \b 语义校验起点边界。
func searchEP(pat *regexp.Regexp, text string, boundaryStart bool) []int {
	from := 0
	for from <= len(text) {
		loc := pat.FindStringSubmatchIndex(text[from:])
		if loc == nil {
			return nil
		}
		start := from + loc[0]
		end := from + loc[1]
		tailOK := end >= len(text) || !isDigitByte(text[end])
		headOK := !boundaryStart || isBoundaryAt(text, start)
		if tailOK && headOK {
			out := make([]int, len(loc))
			for i := range loc {
				if loc[i] >= 0 {
					out[i] = loc[i] + from
				} else {
					out[i] = -1
				}
			}
			return out
		}
		from = start + 1
	}
	return nil
}

func isDigitByte(b byte) bool { return b >= '0' && b <= '9' }

// searchSeasonTV 对应 SEASON_PATTERNS_TV 的带守卫搜索。
func searchSeasonTV(text string) []int {
	pat := seasonPatternsTV[0]
	from := 0
	for from <= len(text) {
		loc := pat.FindStringSubmatchIndex(text[from:])
		if loc == nil {
			return nil
		}
		start := from + loc[0]
		end := from + loc[1]
		prevOK := start == 0 || !isAlnumByte(text[start-1])
		nextOK := end >= len(text) || !(isDigitByte(text[end]) || text[end] == 'E' || text[end] == 'e')
		if prevOK && nextOK {
			out := make([]int, len(loc))
			for i := range loc {
				if loc[i] >= 0 {
					out[i] = loc[i] + from
				} else {
					out[i] = -1
				}
			}
			return out
		}
		from = start + 1
	}
	return nil
}

func isAlnumByte(b byte) bool {
	return isDigitByte(b) || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// ---------------------------------------------------------------- 年份

func overlaps(a0, a1 int, span *[2]int) bool {
	if span == nil {
		return false
	}
	return a0 < span[1] && span[0] < a1
}

type yearCand struct {
	paren bool
	start int
	year  int
}

// ExtractYear 对应 _extract_year：括号年份优先，否则取最晚出现的有效候选。
func ExtractYear(stem, folder string, excludeSpans [][2]int) (int, bool) {
	nowMax := time.Now().Year() + 2
	cands := func(text string, exclude [][2]int) []yearCand {
		var out []yearCand
		for _, loc := range yearCandRe.FindAllStringSubmatchIndex(text, -1) {
			y, _ := strconv.Atoi(text[loc[2]:loc[3]])
			if y < 1900 || y > nowMax {
				continue
			}
			skip := false
			for _, sp := range exclude {
				if overlaps(loc[0], loc[1], &[2]int{sp[0], sp[1]}) {
					skip = true
					break
				}
			}
			if skip {
				continue
			}
			left := strings.TrimRight(text[:loc[0]], " \t")
			right := strings.TrimLeft(text[loc[1]:], " \t")
			paren := false
			if left != "" && right != "" {
				lr, _ := decodeLastRune(left)
				rr, _ := decodeFirstRune(right)
				paren = strings.ContainsRune("(（[【", lr) &&
					strings.ContainsRune(")）]】", rr)
			}
			out = append(out, yearCand{paren: paren, start: loc[0], year: y})
		}
		return out
	}
	cs := cands(stem, excludeSpans)
	if len(cs) == 0 {
		cs = cands(folder, nil)
	}
	if len(cs) == 0 {
		return 0, false
	}
	sort.SliceStable(cs, func(a, b int) bool {
		if cs[a].paren != cs[b].paren {
			return !cs[a].paren && cs[b].paren
		}
		return cs[a].start < cs[b].start
	})
	return cs[len(cs)-1].year, true
}

// ---------------------------------------------------------------- 平台识别

var platformTags = []struct {
	id   string
	tags []string
}{
	{"netflix", []string{"nf", "netflix", "nfhd", "nfweb"}},
	{"disney", []string{"dsnp", "dsny", "disney", "disneyplus"}},
	{"appletv", []string{"atvp", "atv", "appletv", "itunes", "atv4k"}},
	{"prime", []string{"amzn", "prime", "amazon", "primevideo"}},
	{"max", []string{"max", "hmax", "hbo", "hbomax"}},
	{"hulu", []string{"hulu"}},
	{"paramount", []string{"pmtp", "pmp", "paramount", "paramountplus"}},
	{"peacock", []string{"pcok", "peacock"}},
	{"crunchyroll", []string{"cr", "crunchyroll", "cr-web", "crweb"}},
}

var platformAnchoredRes = buildPlatformRes()
var platformTokenRe = buildPlatformTokenRe()
var releaseHintAnchored = regexp.MustCompile(`^(?i)(2160p|1080p|720p|480p|4k|uhd|web-?dl|webrip|bluray|blu-ray|bdrip|remux|hdtv|hdrip|dvdrip|x264|x265|h264|h265|hevc|avc)`)

func sortedByLenDesc(in []string) []string {
	out := append([]string(nil), in...)
	sort.SliceStable(out, func(a, b int) bool { return len(out[a]) > len(out[b]) })
	return out
}

func buildPlatformRes() []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range platformTags {
		var parts []string
		for _, t := range sortedByLenDesc(p.tags) {
			parts = append(parts, regexp.QuoteMeta(t))
		}
		out = append(out, regexp.MustCompile(`^(?i)(`+strings.Join(parts, "|")+`)`))
	}
	return out
}

func buildPlatformTokenRe() *regexp.Regexp {
	var all []string
	for _, p := range platformTags {
		all = append(all, p.tags...)
	}
	var parts []string
	for _, t := range sortedByLenDesc(all) {
		parts = append(parts, regexp.QuoteMeta(t))
	}
	return regexp.MustCompile(`^(?i)(?:` + strings.Join(parts, "|") + `)$`)
}

// findAlnumGuarded 找第一个前后都不是 [A-Za-z0-9] 的锚定匹配位置。
func findAlnumGuarded(anchored *regexp.Regexp, s string) bool {
	pos := 0
	for pos < len(s) {
		loc := anchored.FindStringSubmatchIndex(s[pos:])
		if loc == nil {
			return false
		}
		start := pos + loc[0]
		end := pos + loc[1]
		prevOK := start == 0 || !isAlnumByte(s[start-1])
		nextOK := end >= len(s) || !isAlnumByte(s[end])
		if prevOK && nextOK {
			return true
		}
		_, size := decodeFirstRune(s[start:])
		if size == 0 {
			return false
		}
		pos = start + size
	}
	return false
}

// DetectPlatforms 对应 detect_platforms：从文件名/近层目录识别发行平台。
func DetectPlatforms(p string) []string {
	text := path.Base(p)
	parts := strings.Split(strings.ReplaceAll(p, "\\", "/"), "/")
	var parents []string
	if len(parts) >= 2 {
		lo := len(parts) - 4
		if lo < 0 {
			lo = 0
		}
		parents = parts[lo : len(parts)-1]
	}
	haystack := strings.Join(append([]string{text}, parents...), " ")
	if strings.TrimSpace(haystack) == "" {
		return nil
	}
	releaseLike := findAlnumGuarded(releaseHintAnchored, haystack)
	var found []string
	for i, p := range platformTags {
		if !findAlnumGuarded(platformAnchoredRes[i], haystack) {
			continue
		}
		allLong := true
		for _, t := range p.tags {
			if len(t) <= 4 {
				allLong = false
				break
			}
		}
		if releaseLike || allLong {
			found = append(found, p.id)
		}
	}
	sort.Strings(found)
	return found
}

// StripPlatformTags 对应 _strip_platform_tags：只删非首个词的平台标签词。
func StripPlatformTags(name string) string {
	parts := strings.Fields(name)
	var kept []string
	for idx, p := range parts {
		if idx == 0 || !platformTokenRe.MatchString(p) {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, " ")
}

// ---------------------------------------------------------------- 规则包（rule_pack v2）

// DefaultStripTerms 与 rule_pack.DEFAULT_STRIP_TERMS 逐字一致（顺序不动）。
var DefaultStripTerms = []string{
	"2160p", "1440p", "1080p", "1080i", "720p", "480p", `\d{3,4}[pi]`,
	"4k", "8k", "uhd", `hdr10\+?`, "hdr", "dolby", "dv", "hevc",
	`h\.?264`, "x264", `h\.?265`, "x265",
	`ddp\s+\d\s+\d`, `dd\s+\d\s+\d`, `dts\s+\d\s+\d`,
	`eac3\s+\d\s+\d`, `ac3\s+\d\s+\d`, `aac\s+\d\s+\d`,
	"aac", "ac3", "eac3", "dts", "flac", "truehd", "atmos", "ddp",
	"adweb",
	`web[\s\-]?dl`, "webrip", "web", "remux", `blu[\s\-]?ray`, "bluray",
	"bdrip", "brrip", "hdtv", "dvdrip", "diy", "repack", "proper",
	"multi", "internal", "chs&eng", "chs", "cht", "eng", "gb", "big5",
}

// RulePack 对应 rule_pack.RulePack：默认词表 + env 三层覆盖。
type RulePack struct {
	CustomTerms    []string
	DisabledTerms  []string
	ProtectedTerms []string
}

// DefaultPack 对应 rule_pack.default_pack()：每次调用重读 env 三键。
func DefaultPack() *RulePack {
	return &RulePack{
		CustomTerms:    envTermList("RULE_PACK_CUSTOM_TERMS"),
		DisabledTerms:  envTermList("RULE_PACK_DISABLED_DEFAULT_TERMS"),
		ProtectedTerms: envTermList("RULE_PACK_PROTECTED_TERMS"),
	}
}

func envTermList(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	var arr []string
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		return nil
	}
	var out []string
	for _, t := range arr {
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

// EffectiveTerms 对应 RulePack.effective_terms。
func (p *RulePack) EffectiveTerms() []string {
	disabled := map[string]bool{}
	for _, t := range p.DisabledTerms {
		disabled[strings.ToLower(t)] = true
	}
	var out []string
	for _, t := range DefaultStripTerms {
		if !disabled[strings.ToLower(t)] {
			out = append(out, t)
		}
	}
	return append(out, p.CustomTerms...)
}

var stripReCache sync.Map // terms-joined -> *regexp.Regexp (anchored)

// Strip 对应 RulePack.strip：保护词先占位，再按生效词表以 \b 语义剥词。
func (p *RulePack) Strip(name string) string {
	if name == "" {
		return name
	}
	working := name
	type restore struct{ key, orig string }
	var restores []restore
	for _, term := range p.ProtectedTerms {
		if term == "" {
			continue
		}
		anchored := regexp.MustCompile(`^(?i)` + regexp.QuoteMeta(term))
		var b strings.Builder
		pos := 0
		for pos < len(working) {
			loc := anchored.FindStringSubmatchIndex(working[pos:])
			if loc == nil {
				break
			}
			start := pos + loc[0]
			end := pos + loc[1]
			if isBoundaryAt(working, start) && isBoundaryAt(working, end) {
				key := "\x00" + string(rune(0xE000+len(restores))) + "\x00"
				restores = append(restores, restore{key, working[start:end]})
				b.WriteString(working[pos:start])
				b.WriteString(key)
				pos = end
				continue
			}
			_, size := decodeFirstRune(working[start:])
			if size == 0 {
				break
			}
			b.WriteString(working[pos : start+size])
			pos = start + size
		}
		b.WriteString(working[pos:])
		working = b.String()
	}
	terms := p.EffectiveTerms()
	if len(terms) > 0 {
		joined := strings.Join(terms, "\x01")
		var anchored *regexp.Regexp
		if v, ok := stripReCache.Load(joined); ok {
			anchored = v.(*regexp.Regexp)
		} else {
			anchored = regexp.MustCompile(`^(?i)(?:` + strings.Join(terms, "|") + `)`)
			stripReCache.Store(joined, anchored)
		}
		working = subWordBounded(anchored, working, " ")
	}
	for _, r := range restores {
		working = strings.ReplaceAll(working, r.key, r.orig)
	}
	return working
}

// ---------------------------------------------------------------- 标题清洗

var (
	versionTokenRe  = regexp.MustCompile(`-?\d{1,2}\.\d{1,2}`)
	dupBracketRe    = regexp.MustCompile(`\s*\[\s*\d{1,2}\s*\]\s*$`)
	dupDashTailRe   = regexp.MustCompile(`-\s*\d{1,2}\s*$`)
	dupDashNumRe    = regexp.MustCompile(`-\s*(\d{1,2})`)
	emptyBracketRe  = regexp.MustCompile(`[\(\[【（]\s*[\)\]】）]`)
	trailingParenRe = regexp.MustCompile(`\s*[\(\[【（]\s*$`)
	spaceRunRe      = regexp.MustCompile(`\s+`)
	channelResRe    = regexp.MustCompile(`(?:2\s0|5\s1|7\s1)`)
	trailingYearRe  = regexp.MustCompile(`\s*[\(\[【（]\s*((?:19|20)\d{2})\s*[\)\]】）]\s*$`)
	trailingYearUnc = regexp.MustCompile(`\s*[\(\[【（]\s*((?:19|20)\d{2})\s*$`)
)

const (
	versionDotPlaceholder  = "\ue000"
	versionDashPlaceholder = "\ue001"
)

// protectVersionTokens 对应 _VERSION_TOKEN_RE 的占位保护（含前后守卫）。
func protectVersionTokens(name string) string {
	var b strings.Builder
	pos := 0
	for pos < len(name) {
		loc := versionTokenRe.FindStringSubmatchIndex(name[pos:])
		if loc == nil {
			break
		}
		start := pos + loc[0]
		end := pos + loc[1]
		// 守卫：(?<=\S)(?<![\d.]) 前一字符须非空白且非数字/点（起点处
		// 负向后顾成立、正向 \S 后顾不成立 → 不保护）；(?![\d.]) 尾守卫。
		prevOK := false
		if start > 0 {
			r, _ := decodeLastRune(name[:start])
			prevOK = !unicode.IsSpace(r) && !(r >= '0' && r <= '9') && r != '.'
		}
		nextOK := end >= len(name) || !(isDigitByte(name[end]) || name[end] == '.')
		if prevOK && nextOK {
			b.WriteString(name[pos:start])
			tok := name[start:end]
			tok = strings.ReplaceAll(tok, "-", versionDashPlaceholder)
			tok = strings.ReplaceAll(tok, ".", versionDotPlaceholder)
			b.WriteString(tok)
			pos = end
			continue
		}
		b.WriteString(name[pos : start+1])
		pos = start + 1
	}
	b.WriteString(name[pos:])
	return b.String()
}

// stripRedundantDashNumber 对应 _strip_redundant_dash_number。
func stripRedundantDashNumber(name string) string {
	locs := dupDashNumRe.FindAllStringSubmatchIndex(name, -1)
	if len(locs) == 0 {
		return name
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		rest := name[loc[1]:]
		// (?=\s*[\(\[【]|\.\s*(?:19|20)\d{2}\b) 前瞻校验
		if !dashNumLookahead(rest) {
			continue
		}
		nStr := name[loc[2]:loc[3]]
		n, err := strconv.Atoi(nStr)
		if err != nil {
			continue
		}
		titleBefore := name[:loc[0]]
		// 纯数字标题守卫：标题无实义字符时一律保留
		stripped := regexp.MustCompile(`[\d\s\.\-_\(\)\[\]:：]`).ReplaceAllString(titleBefore, "")
		if stripped == "" {
			continue
		}
		seen := map[string]bool{}
		for _, x := range regexp.MustCompile(`\d+`).FindAllString(titleBefore, -1) {
			if v, err := strconv.Atoi(x); err == nil {
				seen[strconv.Itoa(v)] = true
			}
		}
		if !seen[strconv.Itoa(n)] {
			continue
		}
		b.WriteString(name[last:loc[0]])
		last = loc[1]
	}
	b.WriteString(name[last:])
	return b.String()
}

func dashNumLookahead(rest string) bool {
	if loc := regexp.MustCompile(`^\s*[\(\[【]`).FindStringIndex(rest); loc != nil {
		return true
	}
	loc := regexp.MustCompile(`^\.\s*(?:19|20)\d{2}`).FindStringIndex(rest)
	if loc == nil {
		return false
	}
	end := loc[1]
	if end < len(rest) {
		r, _ := decodeFirstRune(rest[end:])
		if wordChar(r) {
			return false
		}
	}
	return true
}

// stripChannelResidue 对应 clean_name 里的声道残留规则
// `(?<![\d.])\b(?:2\s0|5\s1|7\s1)\b(?![\d.])` → " "。
func stripChannelResidue(name string) string {
	locs := channelResRe.FindAllStringIndex(name, -1)
	if len(locs) == 0 {
		return name
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		prevOK := true
		if loc[0] > 0 {
			r, _ := decodeLastRune(name[:loc[0]])
			if (r >= '0' && r <= '9') || r == '.' {
				prevOK = false
			}
		}
		nextOK := true
		if loc[1] < len(name) {
			r, _ := decodeFirstRune(name[loc[1]:])
			if (r >= '0' && r <= '9') || r == '.' {
				nextOK = false
			}
		}
		if !prevOK || !nextOK || !isBoundaryAt(name, loc[0]) || !isBoundaryAt(name, loc[1]) {
			continue
		}
		b.WriteString(name[last:loc[0]])
		b.WriteString(" ")
		last = loc[1]
	}
	b.WriteString(name[last:])
	return b.String()
}

// stripLangang 对应 clean_name 的「蓝光」孤立词规则。
func stripLangang(name string) string {
	const word = "蓝光"
	isCJK := func(r rune) bool { return r >= 0x4E00 && r <= 0x9FFF }
	var b strings.Builder
	pos := 0
	for {
		idx := strings.Index(name[pos:], word)
		if idx < 0 {
			break
		}
		start := pos + idx
		end := start + len(word)
		prevOK := true
		if start > 0 {
			r, _ := decodeLastRune(name[:start])
			prevOK = !isCJK(r)
		}
		nextOK := true
		if end < len(name) {
			r, _ := decodeFirstRune(name[end:])
			nextOK = !isCJK(r)
		}
		b.WriteString(name[pos:start])
		if prevOK && nextOK {
			b.WriteString(" ")
		} else {
			b.WriteString(word)
		}
		pos = end
	}
	b.WriteString(name[pos:])
	return b.String()
}

// CleanName 对应 scanner.clean_name（pack 为 nil 时用当刻生效规则包）。
func CleanName(raw string, pack *RulePack) string {
	if pack == nil {
		pack = DefaultPack()
	}
	name := protectVersionTokens(raw)
	name = dupBracketRe.ReplaceAllString(name, "")
	name = dupDashTailRe.ReplaceAllString(name, "")
	name = stripRedundantDashNumber(name)
	fallback := name
	name = cleanRe.ReplaceAllString(name, " ")
	name = pack.Strip(name)
	name = StripPlatformTags(name)
	name = emptyBracketRe.ReplaceAllString(name, " ")
	name = stripLangang(name)
	name = stripChannelResidue(name)
	name = trailingParenRe.ReplaceAllString(name, "")
	name = spaceRunRe.ReplaceAllString(name, " ")
	name = strings.Trim(name, " .-_")
	name = strings.ReplaceAll(name, versionDotPlaceholder, ".")
	name = strings.ReplaceAll(name, versionDashPlaceholder, "-")
	fallback = strings.ReplaceAll(fallback, versionDotPlaceholder, ".")
	fallback = strings.ReplaceAll(fallback, versionDashPlaceholder, "-")
	if name != "" {
		return name
	}
	if fallback == "" {
		return ""
	}
	return fallback
}

// TidyName 对应 _tidy_name：清洗后只剩分隔符时返回空。
func TidyName(raw string, pack *RulePack) string {
	out := CleanName(raw, pack)
	if strings.Trim(out, " .-_[]()") == "" {
		return ""
	}
	return out
}

// SplitTrailingYear 对应 _split_trailing_year。
func SplitTrailingYear(name string) (string, int, bool) {
	if loc := trailingYearRe.FindStringSubmatchIndex(name); loc != nil {
		y, _ := strconv.Atoi(name[loc[2]:loc[3]])
		return strings.TrimSpace(name[:loc[0]]), y, true
	}
	if loc := trailingYearUnc.FindStringSubmatchIndex(name); loc != nil {
		y, _ := strconv.Atoi(name[loc[2]:loc[3]])
		return strings.TrimSpace(name[:loc[0]]), y, true
	}
	return name, 0, false
}

// StripYear 对应 _strip_year。
func StripYear(name string, year int, hasYear bool) string {
	if !hasYear {
		out, _, _ := SplitTrailingYear(name)
		return out
	}
	ys := strconv.Itoa(year)
	closed := regexp.MustCompile(`[\(\[【（]\s*` + ys + `\s*[\)\]】）]`)
	out := closed.ReplaceAllString(name, " ")
	unclosed := regexp.MustCompile(`[\(\[【（]\s*` + ys + `\s*$`)
	out = unclosed.ReplaceAllString(out, " ")
	if strings.Contains(out, ys) {
		out = strings.ReplaceAll(out, ys, "")
	}
	out = spaceRunRe.ReplaceAllString(out, " ")
	return strings.Trim(out, " .-_()")
}

// IsSeasonDir 对应 _is_season_dir（先 strip 再匹配）。
func IsSeasonDir(name string) bool {
	return seasonDirRe.MatchString(strings.TrimSpace(name))
}

// IsSeasonLikeName 对应 _is_season_like_name。
func IsSeasonLikeName(name string) bool {
	n := strings.TrimSpace(name)
	if n == "" {
		return false
	}
	if seasonDirRe.MatchString(n) {
		return true
	}
	return bareNumRe.MatchString(n)
}

// SeasonFromDirname 对应 _season_from_dirname（A3 季号兜底）。
func SeasonFromDirname(folder string) (int, bool) {
	if folder == "" {
		return 0, false
	}
	found := map[int]bool{}
	pats := append(append([]*regexp.Regexp{}, seasonPatternsAny...), seasonPatternsTV...)
	for i, pat := range pats {
		var loc []int
		if i >= len(seasonPatternsAny) {
			loc = searchSeasonTV(folder)
		} else {
			loc = pat.FindStringSubmatchIndex(folder)
		}
		if loc == nil || loc[2] < 0 {
			continue
		}
		raw := folder[loc[2]:loc[3]]
		v, ok := toNum(raw)
		if ok && v >= 0 && v <= 99 {
			found[v] = true
		}
	}
	if len(found) == 1 {
		for v := range found {
			return v, true
		}
	}
	return 0, false
}

// ---------------------------------------------------------------- 文件名解析

// Parsed 对应 parse_media_filename 的返回 dict（nil 表示 Python 的 None）。
type Parsed struct {
	Name       string
	Year       *int
	Season     *int
	Episode    *int
	EpisodeEnd *int
}

func intPtr(v int) *int { return &v }

// splitExt 对应 os.path.splitext（作用于 basename）。
func splitExt(base string) (stem, ext string) {
	dot := strings.LastIndex(base, ".")
	if dot > 0 {
		for i := 0; i < dot; i++ {
			if base[i] != '.' {
				return base[:dot], base[dot:]
			}
		}
	}
	return base, ""
}

// ParseMediaFilename 对应 scanner.parse_media_filename（pack 恒用默认包，
// 与生产调用口径一致：LibrarySnapshot 路径不传 pack）。
func ParseMediaFilename(p, libraryType string) Parsed {
	base := path.Base(p)
	stem, _ := splitExt(base)
	folder := path.Base(path.Dir(p))
	isTV := libraryType == "tvshows"

	var season, episode, episodeEnd *int
	seasonExplicit := false
	matchedInFolder := false
	epMatchedInFolder := false
	var matchSpan, absEpSpan *[2]int

	// 1) 合集区间先行
	for _, pat := range epRangeRes {
		m := pat.FindStringSubmatchIndex(stem)
		if m == nil && isTV {
			m = pat.FindStringSubmatchIndex(folder)
			matchedInFolder = m != nil
			epMatchedInFolder = m != nil
		}
		if m == nil {
			continue
		}
		// m 坐标基于命中的文本（stem 或 folder），group 取值须用同文本
		src := stem
		if matchedInFolder {
			src = folder
		}
		s, _ := strconv.Atoi(src[m[2]:m[3]])
		e, _ := strconv.Atoi(src[m[4]:m[5]])
		end, _ := strconv.Atoi(src[m[6]:m[7]])
		season, episode = intPtr(s), intPtr(e)
		if end > e {
			episodeEnd = intPtr(end)
		}
		seasonExplicit = true
		matchSpan = &[2]int{m[0], m[1]}
		break
	}

	// 1b) 带集号：文件名优先，剧集库再退回目录名
	type epPat struct {
		re       *regexp.Regexp
		boundary bool
	}
	var epPats []epPat
	if isTV {
		epPats = append(epPats, epPat{epPatternsTV[0], true})
	}
	epPats = append(epPats,
		epPat{epPatterns[0], false}, epPat{epPatterns[1], false},
		epPat{epPatterns[2], false}, epPat{epPatterns[3], true})
	for _, pp := range epPats {
		if episode != nil {
			break
		}
		m := searchEP(pp.re, stem, pp.boundary)
		src := stem
		if m == nil && isTV {
			m = searchEP(pp.re, folder, pp.boundary)
			matchedInFolder = m != nil
			epMatchedInFolder = m != nil
			src = folder
		}
		if m == nil {
			continue
		}
		ngroups := (len(m) - 2) / 2
		if ngroups == 2 {
			s, _ := strconv.Atoi(src[m[2]:m[3]])
			e, ok := toNum(src[m[4]:m[5]])
			if !ok {
				season, seasonExplicit = nil, false
				continue
			}
			season, episode = intPtr(s), intPtr(e)
			seasonExplicit = true
		} else {
			e, ok := toNum(src[m[2]:m[3]])
			if !ok {
				season, seasonExplicit = nil, false
				continue
			}
			season, episode = intPtr(1), intPtr(e)
		}
		matchSpan = &[2]int{m[0], m[1]}
		break
	}

	// 1b2) S<年份>E<集号>（仅剧集库）：S1940E01 = 季号年份 1940 的
	// 第 1 集。只补集号、不动季号——季号仍由步骤 2 从目录取
	// （"Season 1940" → 19，与库内既有季号口径一致，见 parse_corpus
	// Tom.and.Jerry）。不走 1b 通用循环：其单组分支会把季号钉成 1。
	if episode == nil && isTV {
		if m := searchEP(yearEpRe, stem, false); m != nil {
			e, _ := strconv.Atoi(stem[m[2]:m[3]])
			episode = intPtr(e)
		}
	}

	// 1c) Sxxxx 粘连式（仅剧集库，1b 之后：显式 E 形态优先）。
	// S0101 = S01E01。两条专属守卫：① 4 位数字是年份（1900–2099，
	// 如季号年份 S1960）不认——其 E 集号由 1b2 另行提取，不是在此
	// 读成 S19E60；② 后跟 E+数字（如 S0101E02）不认。尾守卫（后一
	// 字符非数字）拦住 5 位以上数字串。
	if episode == nil && isTV {
		from := 0
		for from < len(stem) {
			loc := sxxxxRe.FindStringSubmatchIndex(stem[from:])
			if loc == nil {
				break
			}
			start := from + loc[0]
			end := from + loc[1]
			tailOK := end >= len(stem) || !isDigitByte(stem[end])
			n4, _ := strconv.Atoi(stem[from+loc[2] : from+loc[5]])
			yearLike := n4 >= 1900 && n4 <= 2099
			eFollow := end+1 < len(stem) && (stem[end] == 'E' || stem[end] == 'e') && isDigitByte(stem[end+1])
			if tailOK && !yearLike && !eFollow {
				s, _ := strconv.Atoi(stem[from+loc[2] : from+loc[3]])
				e, _ := strconv.Atoi(stem[from+loc[4] : from+loc[5]])
				season, episode = intPtr(s), intPtr(e)
				seasonExplicit = true
				matchSpan = &[2]int{start, end}
				break
			}
			from = start + 1
		}
	}

	// 2) 只有季号
	if season == nil {
		type sPat struct {
			re *regexp.Regexp
			tv bool
		}
		var sPats []sPat
		for _, pat := range seasonPatternsAny {
			sPats = append(sPats, sPat{pat, false})
		}
		if isTV {
			sPats = append(sPats, sPat{seasonPatternsTV[0], true})
		}
		for _, sp := range sPats {
			var m []int
			src := stem
			if sp.tv {
				m = searchSeasonTV(stem)
				if m == nil && isTV {
					m = searchSeasonTV(folder)
					matchedInFolder = m != nil
					src = folder
				}
			} else {
				m = sp.re.FindStringSubmatchIndex(stem)
				if m == nil && isTV {
					m = sp.re.FindStringSubmatchIndex(folder)
					matchedInFolder = m != nil
					src = folder
				}
			}
			if m == nil {
				continue
			}
			raw := src[m[2]:m[3]]
			v, ok := toNum(raw)
			if !ok || v < 0 || v > 99 {
				season = nil
				continue
			}
			season = intPtr(v)
			seasonExplicit = true
			matchSpan = &[2]int{m[0], m[1]}
			break
		}
	}

	// 2b) 绝对集数（仅剧集库）
	if episode == nil && isTV && !epMatchedInFolder {
		if m := absEpRe.FindStringSubmatchIndex(stem); m != nil &&
			!overlaps(m[0], m[1], matchSpan) {
			n, _ := strconv.Atoi(stem[m[2]:m[3]])
			if !(n >= 1900 && n <= 2099) {
				if season == nil {
					season = intPtr(1)
				}
				episode = intPtr(n)
				absEpSpan = &[2]int{m[0], m[1]}
			}
		}
		// 2b2) 方括号集号（[01][Ma10p_1080p] 式动漫命名）：仅当绝对
		// 集数未命中时补试；季号已由目录定（如 Season 0），此处不
		// 动季号，只补集号。
		if episode == nil {
			if m := bracketEpRe.FindStringSubmatchIndex(stem); m != nil &&
				!overlaps(m[0], m[1], matchSpan) {
				n, _ := strconv.Atoi(stem[m[2]:m[3]])
				if season == nil {
					season = intPtr(1)
				}
				episode = intPtr(n)
				absEpSpan = &[2]int{m[0], m[1]}
			}
		}
	}

	// A3：季号目录兜底
	if !seasonExplicit && isTV {
		if ds, ok := SeasonFromDirname(folder); ok {
			season = intPtr(ds)
		}
	}

	// 片名挖掘
	target := stem
	if matchedInFolder && absEpSpan == nil {
		target = folder
	}
	var digSpans [][2]int
	if matchSpan != nil && !matchedInFolder {
		digSpans = append(digSpans, *matchSpan)
	}
	if absEpSpan != nil {
		digSpans = append(digSpans, *absEpSpan)
	}
	sort.Slice(digSpans, func(a, b int) bool {
		if digSpans[a][0] != digSpans[b][0] {
			return digSpans[a][0] > digSpans[b][0]
		}
		return digSpans[a][1] > digSpans[b][1]
	})
	rawName := target
	for _, sp := range digSpans {
		rawName = rawName[:sp[0]] + " " + rawName[sp[1]:]
	}
	namePart := TidyName(rawName, nil)
	if namePart == "" || IsSeasonLikeName(namePart) {
		if IsSeasonDir(folder) {
			grandparent := path.Base(path.Dir(path.Dir(p)))
			namePart = TidyName(grandparent, nil)
		} else {
			namePart = TidyName(folder, nil)
		}
	}
	if namePart == "" || IsSeasonLikeName(namePart) {
		namePart = TidyName(stem, nil)
	}
	if IsSeasonLikeName(namePart) {
		namePart = ""
	}

	// 年份
	var exclude [][2]int
	if matchSpan != nil && !matchedInFolder {
		exclude = append(exclude, *matchSpan)
	}
	if absEpSpan != nil {
		exclude = append(exclude, *absEpSpan)
	}
	year, hasYear := ExtractYear(stem, folder, exclude)
	var yearPtr *int
	if hasYear {
		yearPtr = intPtr(year)
		namePart = StripYear(namePart, year, true)
	} else if namePart != "" {
		var ty int
		var ok bool
		namePart, ty, ok = SplitTrailingYear(namePart)
		if ok {
			yearPtr = intPtr(ty)
		}
	}
	if IsSeasonLikeName(namePart) {
		namePart = ""
	}

	name := namePart
	if name == "" {
		if IsSeasonLikeName(stem) {
			name = ""
		} else {
			name = stem
		}
	}
	return Parsed{Name: name, Year: yearPtr, Season: season,
		Episode: episode, EpisodeEnd: episodeEnd}
}

// EpisodeDisplayName 对应 _episode_display_name。
func EpisodeDisplayName(name string, seasonNo, epNo *int) string {
	base := strings.TrimSpace(name)
	if epNo != nil {
		if m := regexp.MustCompile(`第\s*(\d+)\s*[集话話]`).FindStringSubmatch(base); m != nil {
			if v, err := strconv.Atoi(m[1]); err == nil && v == *epNo {
				return base
			}
		}
		if regexp.MustCompile(`[Ss]\d{1,2}[Ee]\d{1,4}`).MatchString(base) {
			return base
		}
	}
	if epNo == nil {
		if seasonNo != nil {
			return base + " S" + pad2(*seasonNo)
		}
		return base
	}
	if seasonNo == nil {
		return base + " E" + pad2(*epNo)
	}
	return base + " S" + pad2(*seasonNo) + "E" + pad2(*epNo)
}

func pad2(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

// ItemGUID 对应 scanner.item_guid：md5("rb:item:" + path.lower())。
func ItemGUID(p string) string {
	return md5Hex("rb:item:" + strings.ToLower(p))
}

// MultiEpisodeGUID 对应 _multi_episode_guid。
func MultiEpisodeGUID(storedPath string, episode int) string {
	return ItemGUID(storedPath + "#E" + pad3(episode))
}

func pad3(n int) string {
	s := strconv.Itoa(n)
	for len(s) < 3 {
		s = "0" + s
	}
	return s
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}
