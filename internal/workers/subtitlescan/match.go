package subtitlescan

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// subtitle_match.py 的 Go 移植（纯函数＋正则）。
// 注意：Go 的 RE2 不支持 Python 正则的 lookbehind/lookahead，
// subtitle_language 的词界与 _episode_key 的 EP 分支用手动
// 等价实现（见 containsTagWord / episodeKey）。

// SubtitleExts 是外挂字幕扩展名集合。
var SubtitleExts = map[string]bool{
	".srt": true, ".ass": true, ".ssa": true, ".vtt": true, ".sub": true,
}

type langTag struct{ tag, lang string }

// langTags 是语言标签 → Emby 三字码（与 Python _SUB_LANG_TAGS 同序同值）。
var langTags = []langTag{
	{"zh-cn", "chi"}, {"zh-tw", "chi"}, {"zh-hans", "chi"}, {"zh-hant", "chi"},
	{"chs", "chi"}, {"cht", "chi"}, {"chi", "chi"}, {"zho", "chi"}, {"zh", "chi"},
	{"sc", "chi"}, {"tc", "chi"}, {"简", "chi"}, {"繁", "chi"},
	{"中英", "chi"}, {"双语", "chi"}, {"中字", "chi"}, {"中文", "chi"},
	{"eng", "eng"}, {"english", "eng"}, {"en", "eng"}, {"英文", "eng"},
	{"jpn", "jpn"}, {"japanese", "jpn"}, {"jp", "jpn"}, {"日", "jpn"},
	{"kor", "kor"}, {"ko", "kor"}, {"韩", "kor"},
}

var releaseTagRe = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|4k|uhd|hdr10\+?|hdr|dolby|dv|web-?dl|webrip|web|bluray|blu-ray|bdrip|brrip|remux|hdtv|dvdrip|x264|x265|h264|h265|hevc|avc|aac|ac3|eac3|dts|dts-hd|flac|truehd|atmos|repack|proper|multi|internal|complete|10bit|8bit)\b`)
var sepRe = regexp.MustCompile(`[\.\-_\[\]()]+`)
var wsRe = regexp.MustCompile(`\s+`)

// RE2 不支持 lookbehind/lookahead：下面用手动边界检查代替
// Python 的 (?<![A-Za-z0-9]) / (?![A-Za-z0-9])。
var resolutionCoreRe = regexp.MustCompile(`(?i)(2160p|1080p|720p|480p|4k|uhd)`)

func isAlnumByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// resolutionOf 复刻 _resolution_of：4k/uhd 都算 2160p。
func resolutionOf(text string) string {
	for _, loc := range resolutionCoreRe.FindAllStringIndex(text, -1) {
		start, end := loc[0], loc[1]
		if start > 0 && isAlnumByte(text[start-1]) {
			continue
		}
		if end < len(text) && isAlnumByte(text[end]) {
			continue
		}
		v := strings.ToLower(text[start:end])
		if v == "4k" || v == "uhd" {
			return "2160p"
		}
		return v
	}
	return ""
}

// subtitleCore 复刻 _subtitle_core：去发布标签与分隔符。
func subtitleCore(text string) string {
	core := releaseTagRe.ReplaceAllString(text, " ")
	core = sepRe.ReplaceAllString(core, " ")
	core = wsRe.ReplaceAllString(core, " ")
	return strings.ToLower(strings.TrimSpace(core))
}

var (
	sxxexxRe = regexp.MustCompile(`(?i)[sS]\d{1,2}\s?[\s._-]*[eE]\d{1,3}`)
	nxnRe    = regexp.MustCompile(`\d{1,2}x\d{1,3}`)
	cnEpRe   = regexp.MustCompile(`第\s*\d{1,3}\s*[集话話]`)
	epRe     = regexp.MustCompile(`(?i)\b[eE][pP]\.?\s?\d{1,3}`)
	epSepRe  = regexp.MustCompile(`[\s._-]+`)
)

// episodeKey 复刻 _episode_key：取最左的集号标记（归一化去分隔符小写）。
// EP 分支带 (?!\d) 守卫：后跟数字时不算（如 EP123 不应匹配 EP12）。
func episodeKey(text string) string {
	best := -1
	var bestMatch string
	consider := func(start, end int, m string) {
		if best < 0 || start < best {
			best = start
			bestMatch = m
		}
	}
	if loc := sxxexxRe.FindStringIndex(text); loc != nil {
		consider(loc[0], loc[1], text[loc[0]:loc[1]])
	}
	if loc := nxnRe.FindStringIndex(text); loc != nil {
		consider(loc[0], loc[1], text[loc[0]:loc[1]])
	}
	if loc := cnEpRe.FindStringIndex(text); loc != nil {
		consider(loc[0], loc[1], text[loc[0]:loc[1]])
	}
	if loc := epRe.FindStringIndex(text); loc != nil {
		// (?!\d)：匹配后一位是数字时该匹配无效，找下一个。
		end := loc[1]
		if end >= len(text) || text[end] < '0' || text[end] > '9' {
			consider(loc[0], loc[1], text[loc[0]:loc[1]])
		} else if loc2 := epRe.FindStringIndex(text[end:]); loc2 != nil {
			consider(end+loc2[0], end+loc2[1], text[end+loc2[0]:end+loc2[1]])
		}
	}
	if best < 0 {
		return ""
	}
	return strings.ToLower(epSepRe.ReplaceAllString(bestMatch, ""))
}

var cjkRe = regexp.MustCompile(`[\x{4e00}-\x{9fff}]`)

// containsTagWord 复刻 ASCII 标签的 (?<![a-z0-9])tag(?![a-z0-9]) 词界匹配。
func containsTagWord(low, tag string) bool {
	for i := 0; i+len(tag) <= len(low); {
		j := strings.Index(low[i:], tag)
		if j < 0 {
			return false
		}
		pos := i + j
		beforeOK := pos == 0 || !isAlnumByte(low[pos-1])
		afterOK := pos+len(tag) >= len(low) || !isAlnumByte(low[pos+len(tag)])
		if beforeOK && afterOK {
			return true
		}
		i = pos + 1
	}
	return false
}

// SubtitleLanguage 从字幕文件名猜语言（返回 Emby 三字码）。
func SubtitleLanguage(name string) string {
	raw := name
	low := strings.ToLower(raw)
	for _, lt := range langTags {
		if lt.tag == "" {
			continue
		}
		if isASCII(lt.tag) {
			if containsTagWord(low, lt.tag) {
				return lt.lang
			}
		} else if strings.Contains(raw, lt.tag) {
			return lt.lang
		}
	}
	if cjkRe.MatchString(raw) {
		return "chi"
	}
	return "eng"
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// MatchSubtitleNames 复刻 match_subtitle_names：从同目录文件名里挑出
// 与 baseName 匹配的外挂字幕文件名（目录序）。
func MatchSubtitleNames(baseName string, names []string) []string {
	base := filepath.Base(baseName)
	stem := base
	if i := strings.LastIndex(stem, "."); i >= 0 {
		stem = stem[:i]
	}
	videoCore := subtitleCore(stem)
	videoRes := resolutionOf(stem)
	epKey := episodeKey(stem)
	epHead := ""
	if epKey != "" {
		if loc := findEpMark(stem); loc >= 0 {
			epHead = subtitleCore(stem[:loc])
		}
	}

	sameMedia := func(name string) bool {
		if name == base || strings.HasPrefix(name, base+".") {
			return true // rclone/GD sidecar：字幕名 = 视频全名 + 语言后缀
		}
		subRes := resolutionOf(name)
		if subRes != "" && videoRes != "" && subRes != videoRes {
			return false
		}
		subCore := subtitleCore(name)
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
			mark := findEpMark(name)
			head := ""
			if mark >= 0 {
				head = subtitleCore(name[:mark])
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
		if !SubtitleExts[ext] {
			continue
		}
		probe := f[:len(f)-len(filepath.Ext(f))]
		for i := 0; i < 2; i++ { // 去掉 sidecar 命名里残留的视频扩展名
			probe = stripVideoExt(probe)
		}
		if sameMedia(probe) {
			found = append(found, f)
		}
	}
	return found
}

var videoExtRe = regexp.MustCompile(`(?i)\.(mkv|mp4|avi|mov|ts|m2ts|m4v|wmv|flv|webm)$`)

func stripVideoExt(s string) string {
	return videoExtRe.ReplaceAllString(s, "")
}

// findEpMark 返回集号标记在 text 中的起始位置（-1 表示无）。
func findEpMark(text string) int {
	best := -1
	for _, re := range []*regexp.Regexp{sxxexxRe, nxnRe, cnEpRe, epRe} {
		if loc := re.FindStringIndex(text); loc != nil {
			if best < 0 || loc[0] < best {
				// EP 分支需过 (?!\d) 守卫。
				if re == epRe && loc[1] < len(text) && text[loc[1]] >= '0' && text[loc[1]] <= '9' {
					continue
				}
				best = loc[0]
			}
		}
	}
	return best
}

// FindExternalSubtitlesIn 复刻 find_external_subtitles_in：
// 在已拿到的目录列表里挑外挂字幕，返回 [(语言，路径)]（目录序）。
func FindExternalSubtitlesIn(names []string, filePath string) []MatchedSubtitle {
	dir := filepath.Dir(filePath)
	var out []MatchedSubtitle
	for _, f := range MatchSubtitleNames(filepath.Base(filePath), names) {
		stem := f
		if i := strings.LastIndex(stem, "."); i >= 0 {
			stem = stem[:i]
		}
		out = append(out, MatchedSubtitle{
			Language: SubtitleLanguage(stem),
			Path:     filepath.Join(dir, f),
		})
	}
	return out
}

// DetectExternalSubtitles 复刻 _detect_external_subtitles：
// 返回 (nil, true) 表示「未知」（目录不可访问），调用方必须跳过。
func DetectExternalSubtitles(videoPath string) ([]MatchedSubtitle, bool) {
	dir := filepath.Dir(videoPath)
	if dir == "" || dir == "." {
		return nil, true
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, true
	}
	defer f.Close()
	names, err := f.Readdirnames(-1) // 目录序（与 Python os.listdir 同源）
	if err != nil {
		return nil, true
	}
	return FindExternalSubtitlesIn(names, videoPath), false
}
