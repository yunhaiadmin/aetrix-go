package readapi

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// 本文件是 dedup.py / search.py / title_beautify.py / filename_meta.py
// 的纯函数移植（按原文逐字对齐，含正则与分值表）。

// md5hex 是 md5 十六进制摘要。
func md5hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ---- dedup.normalize_name ----

var trailingYearRe = regexp.MustCompile(`[(（\[【［]\s*(19|20)\d{2}\s*$`)

// normalizeName 对齐 dedup.normalize_name：NFKC、小写、剥行尾未闭合
// 年份后缀、去全部非字母数字字符。
func normalizeName(name string) string {
	if name == "" {
		return ""
	}
	s := norm.NFKC.String(name)
	s = strings.ToLower(s)
	s = trailingYearRe.ReplaceAllString(s, "")
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// dedupKey 对齐 dedup.dedup_key（仅 movie/series）：返回键与是否参与。
func dedupKey(it *Item) (string, bool) {
	if it.ItemType != "movie" && it.ItemType != "series" {
		return "", false
	}
	lib := intVal(it.LibraryID)
	if tmdb := strings.TrimSpace(strVal(it.TmdbID)); tmdb != "" {
		return "lib" + strconv.FormatInt(lib, 10) + "|" + it.ItemType + "|tmdb|" + tmdb, true
	}
	normName := normalizeName(strVal(it.Name))
	if normName == "" {
		return "", false
	}
	return "lib" + strconv.FormatInt(lib, 10) + "|" + it.ItemType + "|name|" +
		normName + "|" + strconv.FormatInt(intVal(it.ProductionYear), 10), true
}

// isBoundRow 对齐 identity_gate.is_bound_row（movie/series 口径）。
func isBoundRow(it *Item) bool {
	if strings.TrimSpace(strVal(it.TmdbID)) != "" || strings.TrimSpace(strVal(it.ImdbID)) != "" {
		return true
	}
	ext := externalIDsMap(it)
	for _, k := range []string{"tmdb", "imdb", "douban", "bangumi", "anilist", "tvmaze", "tvdb"} {
		if v, ok := ext[k]; ok && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// externalIDsMap 对齐 identity_gate._external_ids_map：JSON 对象解析，
// 坏 JSON/非 dict 一律空；值统一转字符串（数字走 Python str() 口径）。
func externalIDsMap(it *Item) map[string]string {
	out := map[string]string{}
	raw := strings.TrimSpace(strVal(it.ExternalIDs))
	if raw == "" {
		return out
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || parsed == nil {
		return out
	}
	for k, v := range parsed {
		switch t := v.(type) {
		case string:
			out[k] = t
		case float64:
			out[k] = strconv.FormatFloat(t, 'f', -1, 64)
		case bool:
			if t {
				out[k] = "True"
			} else {
				out[k] = "False"
			}
		}
	}
	return out
}

// ---- search.py ----

var noiseWordRe = regexp.MustCompile(`(?i)(2160p|1080p|720p|480p|4k|uhd|hdr|dolby|dv|hevc|h264|h265|x264|x265|avc|aac|ac3|dts|flac|truehd|atmos|web-?dl|webrip|bluray|blu-ray|bdrip|remux|hdtv|repack|proper|internal|complete|multi|chs|cht|eng|gb|big5)`)

// isWordRune 对齐 Python re 的 \w（Unicode 字母/数字/下划线/组合标记）。
func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r)
}

// stripNoise 对齐 search.strip_noise：噪声词（Unicode 词边界）替换为
// 单个空格，不压空白。
func stripNoise(s string) string {
	if s == "" {
		return ""
	}
	locs := noiseWordRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	runes := []rune(s)
	// 字节偏移 → 码点下标映射。
	byteToRune := make([]int, len(s)+1)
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
		leftOK := rs == 0 || !isWordRune(runes[rs-1])
		rightOK := re_ >= len(runes) || !isWordRune(runes[re_])
		if !leftOK || !rightOK {
			continue
		}
		b.WriteString(string(runes[last:rs]))
		b.WriteString(" ")
		last = re_
	}
	b.WriteString(string(runes[last:]))
	return b.String()
}

// punctSet 对齐 search._PUNCT_RE 的字符类。
var punctSet = func() map[rune]bool {
	m := map[rune]bool{}
	for _, r := range `-\.·・、,，。:：;；!！?？'"“”‘’()（）[]【】{}<>《》/\|~+=*&#@$%^` + "`" {
		m[r] = true
	}
	return m
}()

// searchNormalize 对齐 search.normalize：NFKC → strip_noise → 标点转
// 空格 → 繁→简 → 压空白/去首尾 → 小写。
func (s *Server) searchNormalize(str string) string {
	if str == "" {
		return ""
	}
	str = norm.NFKC.String(str)
	str = stripNoise(str)
	var b strings.Builder
	for _, r := range str {
		if punctSet[r] {
			b.WriteRune(' ')
		} else {
			b.WriteRune(r)
		}
	}
	str = s.toSimplified(b.String())
	return strings.ToLower(strings.Join(strings.Fields(str), " "))
}

// searchNormalizeCompact 对齐 search.normalize_compact：normalize 后去全部空白。
func (s *Server) searchNormalizeCompact(str string) string {
	return strings.Join(strings.Fields(s.searchNormalize(str)), "")
}

// splitFields 对齐 search.split_fields：按 , 与 | 切分、逐个 strip、去空。
func splitFields(raw *string) []string {
	if raw == nil || *raw == "" {
		return nil
	}
	var out []string
	for _, part := range strings.FieldsFunc(*raw, func(r rune) bool { return r == ',' || r == '|' }) {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// splitComma 对齐 DTO 侧 (value or "").split(",") 系切分（strip 口径由
// 调用方按 Python 原文选择）。
func splitComma(raw *string, strip bool) []string {
	if raw == nil || *raw == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(*raw, ",") {
		if strip {
			part = strings.TrimSpace(part)
		}
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

var pinyinInputRe = regexp.MustCompile(`^[A-Za-z ]+$`)

// searchTSQuery 取字元预筛 tsquery（函数族由 internal/biz/searchgram.go
// 的 ensureSearchGramFunctions 在 biz 启动时刷回，存档见
// deploy/migrations/20261205_l063_search_func_qualify.sql）。函数缺失
// 或任一变体提不出字元（纯符号词，函数返回 NULL）时 ok=false，调用
// 方不预筛、回落原 ILIKE 扫描——与 Python 侧
// _apply_search_gram_prefilter 同口径。
func (s *Server) searchTSQuery(ctx context.Context, variants []string) (string, bool) {
	var sq *string
	err := s.store.pool.QueryRow(ctx,
		"SELECT aetrix_search_tsquery($1)", variants).Scan(&sq)
	if err != nil || sq == nil {
		return "", false
	}
	return *sq, true
}

// searchVariants 对齐 search.search_variants。
func (s *Server) searchVariants(term string) []string {
	term = strings.TrimSpace(term)
	if term == "" {
		return nil
	}
	variants := []string{term, s.toSimplified(term), s.toTraditional(term)}
	core := strings.TrimSpace(stripNoise(term))
	if core != "" && core != term {
		variants = append(variants, core, s.toSimplified(core), s.toTraditional(core))
	}
	if pinyinInputRe.MatchString(term) {
		compact := strings.ToLower(strings.Join(strings.Fields(term), ""))
		if len(compact) >= 2 {
			dup := false
			for _, v := range variants {
				if compact == strings.ToLower(v) {
					dup = true
					break
				}
			}
			if !dup {
				variants = append(variants, compact)
			}
		}
	}
	var out []string
	for _, v := range variants {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		found := false
		for _, o := range out {
			if o == v {
				found = true
				break
			}
		}
		if !found {
			out = append(out, v)
		}
	}
	if len(out) > 6 {
		out = out[:6]
	}
	return out
}

// titleScore 对齐 search._title_score。
func (s *Server) titleScore(termN, termC, value string) int {
	if value == "" {
		return 0
	}
	valueN := s.searchNormalize(value)
	if valueN == "" {
		return 0
	}
	if valueN == termN {
		return 100
	}
	if strings.HasPrefix(valueN, termN) {
		return 90
	}
	for _, w := range strings.Fields(valueN) {
		if strings.HasPrefix(w, termN) {
			return 80
		}
	}
	if strings.Contains(valueN, termN) {
		return 70
	}
	valueC := s.searchNormalizeCompact(value)
	if termC != "" && termC != termN {
		if valueC == termC {
			return 98
		}
		if strings.HasPrefix(valueC, termC) {
			return 88
		}
		if strings.Contains(valueC, termC) {
			return 68
		}
	}
	return 0
}

// scoreItem 对齐 search.score_item（返回分值，0 = 不匹配）。
func (s *Server) scoreItem(it *Item, term string) int {
	term = strings.TrimSpace(term)
	if term == "" {
		return 0
	}
	termN := s.searchNormalize(term)
	termC := s.searchNormalizeCompact(term)
	if termN == "" {
		return 0
	}
	best := 0
	// 1) 标题族
	for _, field := range []*string{it.Name, it.OriginalTitle, it.SortName} {
		if s := s.titleScore(termN, termC, strVal(field)); s > best {
			best = s
		}
	}
	// 2) 别名族：aliases（65/55）、tags（55/40）
	for _, spec := range []struct {
		raw             *string
		exact, contains int
	}{
		{it.Aliases, 65, 55},
		{it.Tags, 55, 40},
	} {
		for _, value := range splitFields(spec.raw) {
			valueN := s.searchNormalize(value)
			if valueN == "" {
				continue
			}
			var sc int
			if valueN == termN || s.searchNormalizeCompact(value) == termC {
				sc = spec.exact
			} else if strings.Contains(valueN, termN) ||
				(termC != "" && strings.Contains(s.searchNormalizeCompact(value), termC)) {
				sc = spec.contains
			}
			if sc > best {
				best = sc
			}
		}
	}
	// 2.5) 拼音族：只与紧凑形式比较（字段原样）。
	if termC != "" {
		for _, field := range []*string{it.PinyinFull, it.PinyinInitials} {
			f := strVal(field)
			if f == "" {
				continue
			}
			var sc int
			switch {
			case f == termC:
				sc = 52
			case strings.HasPrefix(f, termC):
				sc = 50
			case strings.Contains(f, termC):
				sc = 45
			}
			if sc > best {
				best = sc
			}
		}
	}
	// 3) 分类元数据：genres / studios 命中给 40。
	for _, raw := range []*string{it.Genres, it.Studios} {
		for _, value := range splitFields(raw) {
			valueN := s.searchNormalize(value)
			if valueN != "" && (valueN == termN || strings.Contains(valueN, termN)) {
				if 40 > best {
					best = 40
				}
				break
			}
		}
	}
	// 5) 模糊兜底（只看 name）。
	if best == 0 {
		if nameN := s.searchNormalize(strVal(it.Name)); nameN != "" {
			if seqRatio(termN, nameN) >= 0.72 {
				return 25
			}
		}
	}
	return best
}

// seqRatio 是 difflib.SequenceMatcher.ratio 的等价实现
// （Ratcliff–Obershelp；标题长度远小于 200，autojunk 不触发）。
func seqRatio(a, b string) float64 {
	ra := []rune(a)
	rb := []rune(b)
	if len(ra) == 0 && len(rb) == 0 {
		return 1
	}
	if len(ra) == 0 || len(rb) == 0 {
		return 0
	}
	m := matchingBlocks(ra, rb)
	return 2 * float64(m) / float64(len(ra)+len(rb))
}

func matchingBlocks(a, b []rune) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	bestI, bestJ, bestLen := 0, 0, 0
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			if a[i-1] == b[j-1] {
				cur[j] = prev[j-1] + 1
				if cur[j] > bestLen {
					bestLen = cur[j]
					bestI = i - bestLen
					bestJ = j - bestLen
				}
			} else {
				cur[j] = 0
			}
		}
		prev, cur = cur, prev
		for j := range cur {
			cur[j] = 0
		}
	}
	if bestLen == 0 {
		return 0
	}
	return bestLen +
		matchingBlocks(a[:bestI], b[:bestJ]) +
		matchingBlocks(a[bestI+bestLen:], b[bestJ+bestLen:])
}

// ---- title_beautify.py（逐字移植） ----

var (
	placeholderRes = []*regexp.Regexp{
		regexp.MustCompile(`^第\s*\d+\s*集$`),
		regexp.MustCompile(`(?i)^Episode\s*\d+$`),
		regexp.MustCompile(`(?i)^EP?\s*\d+$`),
		regexp.MustCompile(`(?i)^S\d{1,2}E\d{1,3}$`),
		regexp.MustCompile(`^\d+$`),
	}
	garbageRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^Season\s*\d+\s*S\d+\s*$`),
		regexp.MustCompile(`^\d+\s*S\d+\s*$`),
	}
	descTagRes = []*regexp.Regexp{
		regexp.MustCompile(`[Ss]\d{1,2}[Ee]\d{1,3}`),
		regexp.MustCompile(`\b\d{1,2}x\d{1,3}\b`),
		regexp.MustCompile(`(?i)\b(480|720|1080|2160)p\b`),
		regexp.MustCompile(`(?i)\b(4K|UHD)\b`),
		regexp.MustCompile(`(?i)\b(WEB-DL|WEBRip|BluRay|Blu-ray|HDTV|HDSWEB|DVDRip|BDRip|HDRip)\b`),
		regexp.MustCompile(`\b(x264|x265|[hH]\.?264|[hH]\.?265|HEVC|AVC|Xvid)\b`),
		regexp.MustCompile(`(?i)\b(AAC|AC3|DTS(?:-HD)?|FLAC|MP3|Opus|2Audio|DDP?\d?)\b`),
		regexp.MustCompile(`(?i)\b(10bit|8bit|HDR\d*|DoVi|DV)\b`),
		regexp.MustCompile(`(?i)\b(CMCTV|CMCT|FRDS|PTH|TTG|CHD|HDChina|OurTV|ZMCTV)\b`),
		regexp.MustCompile(`\b\d{3,4}[Kk]\b`),
	}
	splitSepRe    = regexp.MustCompile(`[\s.\-_]+`)
	extStripRe    = regexp.MustCompile(`\.[A-Za-z0-9]{2,4}$`)
	epTokenJunkRe = regexp.MustCompile(`^第?\s*\d+\s*集?$`)
)

func canonicalEpisodeLabel(episodeNumber *int64) string {
	if episodeNumber == nil || *episodeNumber <= 0 {
		return ""
	}
	return "第" + strconv.FormatInt(*episodeNumber, 10) + "集"
}

func stripSep(s string) string { return splitSepRe.ReplaceAllString(s, "") }

// extractDescTitle 对齐 title_beautify._extract_desc_title。
func extractDescTitle(filePath string, seriesName *string) string {
	if filePath == "" {
		return ""
	}
	base := filepath.Base(filePath)
	base = extStripRe.ReplaceAllString(base, "")
	text := base
	for _, pat := range descTagRes {
		text = pat.ReplaceAllString(text, " ")
	}
	var tokens []string
	for _, t := range splitSepRe.Split(text, -1) {
		if t != "" {
			tokens = append(tokens, t)
		}
	}
	if len(tokens) == 0 {
		return ""
	}
	if seriesName != nil && *seriesName != "" {
		normSeries := strings.ToLower(stripSep(*seriesName))
		var kept []string
		for _, t := range tokens {
			nt := strings.ToLower(stripSep(t))
			if nt == normSeries || strings.Contains(nt, normSeries) {
				continue
			}
			kept = append(kept, t)
		}
		tokens = kept
		seriesWords := map[string]bool{}
		for _, w := range splitSepRe.Split(*seriesName, -1) {
			if w != "" {
				seriesWords[strings.ToLower(w)] = true
			}
		}
		kept = kept[:0]
		for _, t := range tokens {
			if !seriesWords[strings.ToLower(t)] {
				kept = append(kept, t)
			}
		}
		tokens = kept
	}
	var out []string
	for _, t := range tokens {
		if epTokenJunkRe.MatchString(t) {
			continue
		}
		if t == "第" || t == "集" || t == "S" || t == "E" {
			continue
		}
		if _, err := strconv.Atoi(t); err == nil {
			continue
		}
		// Python str.isdigit() 对 Unicode 数字为真；纯数字 token 已在
		// 上面 Atoi 覆盖 ASCII 情形，这里补 Unicode 数字判定。
		if isAllDigits(t) {
			continue
		}
		out = append(out, t)
	}
	return strings.TrimSpace(strings.Join(out, " "))
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

var (
	epFromFileRes = []*regexp.Regexp{
		regexp.MustCompile(`[Ss]\d{1,2}[Ee][Pp]?(\d{1,3})`),
		regexp.MustCompile(`[Ee][Pp]?(\d{1,3})`),
		regexp.MustCompile(`第\s*(\d{1,3})\s*集`),
	}
)

// beautifyEpisodeTitle 对齐 title_beautify.beautify_episode_title。
func beautifyEpisodeTitle(name string, filePath *string, episodeNumber *int64, seriesName *string) string {
	raw := strings.TrimSpace(name)
	// 1. 垃圾值 → 集号重建。
	if raw != "" {
		for _, re := range garbageRes {
			if re.MatchString(raw) {
				ep := episodeNumber
				if ep == nil && filePath != nil && *filePath != "" {
					base := filepath.Base(*filePath)
					for _, fre := range epFromFileRes {
						if m := fre.FindStringSubmatch(base); m != nil {
							if n, err := strconv.Atoi(m[1]); err == nil {
								v := int64(n)
								ep = &v
								break
							}
						}
					}
				}
				if label := canonicalEpisodeLabel(ep); label != "" {
					return label
				}
				return raw
			}
		}
	}
	// 2. 空或占位符 → 文件名提取描述。
	isPlaceholder := raw == ""
	if !isPlaceholder {
		for _, re := range placeholderRes {
			if re.MatchString(raw) {
				isPlaceholder = true
				break
			}
		}
	}
	if isPlaceholder {
		label := canonicalEpisodeLabel(episodeNumber)
		if label == "" {
			label = raw
		}
		desc := extractDescTitle(strVal(filePath), seriesName)
		if desc != "" {
			if label != "" {
				return label + " · " + desc
			}
			return desc
		}
		return label
	}
	// 3. 真实标题原样。
	return raw
}

// ---- filename_meta.py ----

type filenameMeta struct {
	Resolution string
	VideoCodec string
	AudioCodec string
	Source     string
}

type metaPattern struct {
	re  *regexp.Regexp
	val string
}

var (
	resPatterns = []metaPattern{
		{regexp.MustCompile(`(?i)2160p|4k|uhd`), "2160p"},
		{regexp.MustCompile(`(?i)1080p|1080i|fhd`), "1080p"},
		{regexp.MustCompile(`(?i)720p`), "720p"},
		{regexp.MustCompile(`(?i)480p`), "480p"},
	}
	videoCodecPatterns = []metaPattern{
		{regexp.MustCompile(`(?i)x265|h265|hevc`), "H.265"},
		{regexp.MustCompile(`(?i)x264|h264|avc`), "H.264"},
	}
	audioCodecPatterns = []metaPattern{
		{regexp.MustCompile(`(?i)truehd`), "TrueHD"},
		{regexp.MustCompile(`(?i)dts[\-_ ]?hd|dtshd`), "DTS-HD"},
		{regexp.MustCompile(`(?i)dts`), "DTS"},
		{regexp.MustCompile(`(?i)eac3|dd\+`), "E-AC3"},
		{regexp.MustCompile(`(?i)ac3`), "AC3"},
		{regexp.MustCompile(`(?i)flac`), "FLAC"},
		{regexp.MustCompile(`(?i)aac`), "AAC"},
		{regexp.MustCompile(`(?i)mp3`), "MP3"},
	}
	sourcePatterns = []metaPattern{
		{regexp.MustCompile(`(?i)web[\-_ ]?dl`), "WEB-DL"},
		{regexp.MustCompile(`(?i)web[\-_ ]?rip`), "WEBRip"},
		{regexp.MustCompile(`(?i)blu[\-_ ]?ray|bdrip|bd[\-_ ]?remux`), "BluRay"},
		{regexp.MustCompile(`(?i)hdtv`), "HDTV"},
		{regexp.MustCompile(`(?i)dvd[\-_ ]?rip`), "DVDRip"},
	}
	resolutionWH = map[string][2]int64{
		"480p": {854, 480}, "720p": {1280, 720},
		"1080p": {1920, 1080}, "2160p": {3840, 2160},
	}
)

// parseFilename 对齐 filename_meta.parse_filename（只看 basename，
// 路径分隔符同时认 / 与 \）。
func parseFilename(path string) filenameMeta {
	name := path
	if idx := strings.LastIndexAny(name, `/\`); idx >= 0 {
		name = name[idx+1:]
	}
	var out filenameMeta
	first := func(patterns []metaPattern) string {
		for _, p := range patterns {
			if p.re.MatchString(name) {
				return p.val
			}
		}
		return ""
	}
	out.Resolution = first(resPatterns)
	out.VideoCodec = first(videoCodecPatterns)
	out.AudioCodec = first(audioCodecPatterns)
	out.Source = first(sourcePatterns)
	return out
}

// runeLen 是 Python len(str) 的码点数口径。
func runeLen(s string) int { return utf8.RuneCountInString(s) }

// gcdInt 对齐 math.gcd。
func gcdInt(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	if a < 0 {
		return -a
	}
	return a
}

// round3 对齐 _emby_num 的 round(x, 3)（Python 银行家舍入与 Go
// math.Round 在 .0005 边界上可能差 0.001，属声明偏差面）。
func round3(f float64) float64 {
	return math.Round(f*1000) / 1000
}

// baseNameAny 对齐 os.path.basename 在 POSIX 下的行为（只认 /；
// file_path 是服务器路径，恒为 / 分隔）。
func baseNameAny(p string) string {
	return filepath.Base(p)
}

// rankItems 对齐 search.rank_items：打分、剔除 ≤0、按
// (-score, season, episode, 名长（码点）, guid) 排序。
func (s *Server) rankItems(items []*Item, term string) []*Item {
	type scored struct {
		it    *Item
		score int
	}
	var list []scored
	for _, it := range items {
		if sc := s.scoreItem(it, term); sc > 0 {
			list = append(list, scored{it, sc})
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.score != b.score {
			return a.score > b.score
		}
		if sa, sb := intVal(a.it.SeasonNumber), intVal(b.it.SeasonNumber); sa != sb {
			return sa < sb
		}
		if ea, eb := intVal(a.it.EpisodeNumber), intVal(b.it.EpisodeNumber); ea != eb {
			return ea < eb
		}
		if la, lb := len([]rune(strVal(a.it.Name))), len([]rune(strVal(b.it.Name))); la != lb {
			return la < lb
		}
		return a.it.GUID < b.it.GUID
	})
	out := make([]*Item, len(list))
	for i, sc := range list {
		out[i] = sc.it
	}
	return out
}

// pythonQuote 对齐 urllib.parse.quote（默认 safe='/'）：UTF-8 字节
// 百分号编码，不编码 [A-Za-z0-9_.-~] 与 '/'；空格编为 %20（非 +）。
func pythonQuote(s string) string {
	const hexdigits = "0123456789ABCDEF"
	var b strings.Builder
	for _, c := range []byte(s) {
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '-' || c == '~' || c == '/' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexdigits[c>>4])
			b.WriteByte(hexdigits[c&0xf])
		}
	}
	return b.String()
}
