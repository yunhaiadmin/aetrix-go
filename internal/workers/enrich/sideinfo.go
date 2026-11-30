package enrich

import (
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// 本文件是 subtitle_match.py + scanner.find_local_images_in +
// scanner._side_info 的 Go 口径（横切一套：本机与远程共用同一判定）。

var subtitleExts = map[string]bool{
	".srt": true, ".ass": true, ".ssa": true, ".vtt": true, ".sub": true,
}

var sideImageExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true,
	".bmp": true, ".gif": true, ".tbn": true,
}

// 语言标签 → Emby 三字码（顺序即优先级，与 _SUB_LANG_TAGS 逐字一致）。
var subLangTags = [][2]string{
	{"zh-cn", "chi"}, {"zh-tw", "chi"}, {"zh-hans", "chi"}, {"zh-hant", "chi"},
	{"chs", "chi"}, {"cht", "chi"}, {"chi", "chi"}, {"zho", "chi"}, {"zh", "chi"},
	{"sc", "chi"}, {"tc", "chi"}, {"简", "chi"}, {"繁", "chi"},
	{"中英", "chi"}, {"双语", "chi"}, {"中字", "chi"}, {"中文", "chi"},
	{"eng", "eng"}, {"english", "eng"}, {"en", "eng"}, {"英文", "eng"},
	{"jpn", "jpn"}, {"japanese", "jpn"}, {"jp", "jpn"}, {"日", "jpn"},
	{"kor", "kor"}, {"ko", "kor"}, {"韩", "kor"},
}

var releaseTagRe = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|4k|uhd|hdr10\+?|hdr|dolby|dv|web-?dl|webrip|web|bluray|blu-ray|bdrip|brrip|remux|hdtv|dvdrip|x264|x265|h264|h265|hevc|avc|aac|ac3|eac3|dts|dts-hd|flac|truehd|atmos|repack|proper|multi|internal|complete|10bit|8bit)\b`)
var epMarkRe = regexp.MustCompile(`([sS]\d{1,2}\s?[\s._-]*[eE]\d{1,3}|\d{1,2}x\d{1,3}|第\s*\d{1,3}\s*[集话話])`)

// epOnlyRe 是 epMarkRe 的 EP 分支：Python 原式带负向先行断言 (?!\d)
// （EP 后不得紧跟数字），RE2 不支持，改由 epMarkIndex 后检等价实现。
var epOnlyRe = regexp.MustCompile(`\b[eE][pP]\.?\s?\d{1,3}`)

// epMarkIndex 找集号标记位置（左起最早；同位时 epMarkRe 优先，与
// Python 交替顺序一致）。EP 分支命中后若紧跟数字则整支作废（与
// (?!\d) 回溯失败口径一致：EP1234 永不命中）。
func epMarkIndex(text string) (int, int, bool) {
	bestStart, bestEnd, found := -1, -1, false
	if loc := epMarkRe.FindStringIndex(text); loc != nil {
		bestStart, bestEnd, found = loc[0], loc[1], true
	}
	if loc := epOnlyRe.FindStringIndex(text); loc != nil {
		end := loc[1]
		if end >= len(text) || text[end] < '0' || text[end] > '9' {
			if !found || loc[0] < bestStart {
				bestStart, bestEnd, found = loc[0], loc[1], true
			}
		}
	}
	return bestStart, bestEnd, found
}

// epMarkFind 返回集号标记原文（无则空串）。
func epMarkFind(text string) string {
	start, end, ok := epMarkIndex(text)
	if !ok {
		return ""
	}
	return text[start:end]
}

var resolutionRe = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(2160p|1080p|720p|480p|4k|uhd)(?:[^A-Za-z0-9]|$)`)
var sepRunRe = regexp.MustCompile(`[\.\-_\[\]()【】]+`)
var spaceRunRe = regexp.MustCompile(`\s+`)
var epKeyCleanRe = regexp.MustCompile(`[\s._-]+`)
var videoExtTailRe = regexp.MustCompile(`(?i)\.(mkv|mp4|avi|mov|ts|m2ts|m4v|wmv|flv|webm)$`)
var cjkAnyRe = regexp.MustCompile(`[\x{4e00}-\x{9fff}]`)

// subtitleCore 字幕/视频名的「核心」形式（_subtitle_core）。
func subtitleCore(text string) string {
	core := releaseTagRe.ReplaceAllString(text, " ")
	core = sepRunRe.ReplaceAllString(core, " ")
	return strings.ToLower(spaceRunRe.ReplaceAllString(core, " "))
}

func subtitleCoreTrim(text string) string {
	return strings.TrimSpace(subtitleCore(text))
}

// resolutionOf 分辨率归一（_resolution_of）：4k/uhd 都算 2160p。
func resolutionOf(text string) string {
	m := resolutionRe.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	v := strings.ToLower(m[1])
	if v == "4k" || v == "uhd" {
		return "2160p"
	}
	return v
}

// episodeKey 集号键（_episode_key）。
func episodeKey(text string) string {
	m := epMarkFind(text)
	if m == "" {
		return ""
	}
	return strings.ToLower(epKeyCleanRe.ReplaceAllString(m, ""))
}

// SubtitleLanguage 从字幕文件名猜语言（subtitle_language）。
func SubtitleLanguage(name string) string {
	low := strings.ToLower(name)
	for _, pair := range subLangTags {
		tag, lang := pair[0], pair[1]
		if tag == "" {
			continue
		}
		if isASCII(tag) {
			re := regexp.MustCompile(`(?:^|[^a-z0-9])` + regexp.QuoteMeta(tag) + `(?:[^a-z0-9]|$)`)
			if re.MatchString(low) {
				return lang
			}
		} else if strings.Contains(name, tag) {
			return lang
		}
	}
	if cjkAnyRe.MatchString(name) {
		return "chi"
	}
	return "eng"
}

func isASCII(s string) bool {
	for _, r := range s {
		if r > 127 {
			return false
		}
	}
	return true
}

// MatchSubtitleNames 从同目录文件名里挑出与 baseName 匹配的外挂字幕
// 文件名（match_subtitle_names）。
func MatchSubtitleNames(baseName string, names []string) []string {
	baseName = path.Base(baseName)
	stem := stripExt(baseName)
	videoCore := subtitleCoreTrim(stem)
	videoRes := resolutionOf(stem)
	epKey := episodeKey(stem)
	epHead := ""
	if epKey != "" {
		if start, _, ok := epMarkIndex(stem); ok {
			epHead = subtitleCoreTrim(stem[:start])
		}
	}
	sameMedia := func(name string) bool {
		if name == baseName || strings.HasPrefix(name, baseName+".") {
			return true
		}
		subRes := resolutionOf(name)
		if subRes != "" && videoRes != "" && subRes != videoRes {
			return false
		}
		subCore := subtitleCoreTrim(name)
		if subCore == "" || videoCore == "" {
			return false
		}
		if subCore == videoCore {
			return true
		}
		short, long := subCore, videoCore
		if len(short) > len(long) {
			short, long = long, short
		}
		if short != "" && strings.HasPrefix(long, short) {
			return true
		}
		if epKey != "" && episodeKey(name) == epKey {
			head := ""
			if start, _, ok := epMarkIndex(name); ok {
				head = subtitleCoreTrim(name[:start])
			}
			if epHead == "" || head == "" || strings.HasPrefix(head, epHead) || strings.HasPrefix(epHead, head) {
				return true
			}
		}
		return false
	}
	var found []string
	for _, f := range names {
		ext := strings.ToLower(filepath.Ext(f))
		if !subtitleExts[ext] {
			continue
		}
		probe := stripExt(f)
		for i := 0; i < 2; i++ {
			probe = videoExtTailRe.ReplaceAllString(probe, "")
		}
		if sameMedia(probe) {
			found = append(found, f)
		}
	}
	return found
}

func stripExt(name string) string {
	ext := filepath.Ext(name)
	return name[:len(name)-len(ext)]
}

// findLocalImagesIn 在目录列表里查 poster/fanart（find_local_images_in）。
// dirPath 是拼路径用的目录（本机绝对路径或 mount:// 前缀路径）。
func findLocalImagesIn(names []string, dirPath, baseStem string) (string, string) {
	var poster, fanart string
	for _, f := range names {
		low := strings.ToLower(f)
		stem := stripExt(low)
		ext := strings.ToLower(filepath.Ext(low))
		if !sideImageExts[ext] {
			continue
		}
		if stem == "poster" || stem == "cover" || stem == "folder" || stem == strings.ToLower(baseStem) {
			if poster == "" {
				poster = joinDisplayPath(dirPath, f)
			}
		}
		if stem == "fanart" || stem == "backdrop" || stem == "background" {
			if fanart == "" {
				fanart = joinDisplayPath(dirPath, f)
			}
		}
	}
	return poster, fanart
}

func joinDisplayPath(dir, name string) string {
	if strings.HasSuffix(dir, "/") {
		return dir + name
	}
	return dir + "/" + name
}

// sideResult 是 _side_info 的返回。
type sideResult struct {
	Poster string
	Fanart string
	Subs   []SubtitleStream
	// SubsKnown 为 false 表示字幕面不可判定（远程挂载提供者未迁，
	// D-S2-10）：写库阶段跳过字幕刷新，绝不按「无字幕」清库。
	SubsKnown bool
}

// SideInfo 本地图片与外挂字幕（_side_info）。本机：图+字幕；远程
// 挂载：Python 只给字幕（图恒空），Go 侧提供者未迁 → 字幕未知；
// byos 无提供者同 Python 返回空（字幕已知为空集）。
func (sf *ScanFile) SideInfo(ctx *ScanContext) sideResult {
	if sf.LocalDir != "" {
		names, _ := sf.dirNames(ctx)
		poster, fanart := findLocalImagesIn(names, sf.LocalDir, stripExt(sf.Name))
		var subs []SubtitleStream
		dir := filepath.Dir(sf.StoredPath)
		for _, f := range MatchSubtitleNames(sf.Name, names) {
			subs = append(subs, SubtitleStream{
				Language:     SubtitleLanguage(stripExt(f)),
				ExternalPath: filepath.Join(dir, f),
			})
		}
		return sideResult{Poster: poster, Fanart: fanart, Subs: subs, SubsKnown: true}
	}
	if sf.MountID != nil {
		// 远程挂载：Python 走 provider 列举取字幕；Go 提供者未迁（D-S2-10）。
		return sideResult{SubsKnown: false}
	}
	// byos 无提供者：与 Python 的空返回一致。
	return sideResult{SubsKnown: true}
}
