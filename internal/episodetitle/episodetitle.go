// Package episodetitle 是集标题美化（title_beautify.py 逐字移植）
// 的唯一实现（工程攻坚批 13a：biz useremby_dto 与 readapi
// textutil 两份复刻合一；四函数正文经 diff 核对一致，差异仅
// 注释与助手名 isAllDigitsPy/strPtrVal）。
package episodetitle

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

func strPtrVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ---- 集标题美化（title_beautify.py 逐字移植） ----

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
	epFromFileRes = []*regexp.Regexp{
		regexp.MustCompile(`[Ss]\d{1,2}[Ee][Pp]?(\d{1,3})`),
		regexp.MustCompile(`[Ee][Pp]?(\d{1,3})`),
		regexp.MustCompile(`第\s*(\d{1,3})\s*集`),
	}
)

func canonicalEpisodeLabel(episodeNumber *int64) string {
	if episodeNumber == nil || *episodeNumber <= 0 {
		return ""
	}
	return "第" + strconv.FormatInt(*episodeNumber, 10) + "集"
}

func stripSep(s string) string { return splitSepRe.ReplaceAllString(s, "") }

func isAllDigitsPy(s string) bool {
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
		if isAllDigitsPy(t) {
			continue
		}
		out = append(out, t)
	}
	return strings.TrimSpace(strings.Join(out, " "))
}

// beautifyEpisodeTitle 对齐 title_beautify.beautify_episode_title。
func Beautify(name string, filePath *string, episodeNumber *int64, seriesName *string) string {
	raw := strings.TrimSpace(name)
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
		desc := extractDescTitle(strPtrVal(filePath), seriesName)
		if desc != "" {
			if label != "" {
				return label + " · " + desc
			}
			return desc
		}
		return label
	}
	return raw
}
