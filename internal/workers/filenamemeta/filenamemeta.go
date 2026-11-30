// Package filenamemeta 是 cedar-stack backend/emby_server/filename_meta.py
// 的逐字移植：从视频文件名提取分辨率 / 编码 / 来源（纯字符串解析，
// 零 IO）。第 4 步 S3 的 dynamic_library（发行来源/分辨率筛选）与
// merge_versions 的单集版本选主（文件名分辨率回退）共用这一套，
// 与 Python 侧「全仓只许一套解析」同口径。
package filenamemeta

import (
	"regexp"
	"strings"
)

// Meta 是 parse_filename 的结果：解析不到的键为空串（Python dict 缺键）。
type Meta struct {
	Resolution string
	VideoCodec string
	AudioCodec string
	Source     string
}

type pattern struct {
	re    *regexp.Regexp
	value string
}

func compileAll(defs [][2]string) []pattern {
	out := make([]pattern, 0, len(defs))
	for _, d := range defs {
		out = append(out, pattern{regexp.MustCompile(`(?i)` + d[0]), d[1]})
	}
	return out
}

// 顺序与 Python _RESOLUTION_PATTERNS 一致：从高到低，首命中即返回。
var resolutionPatterns = compileAll([][2]string{
	{`2160p|4k|uhd`, "2160p"},
	{`1080p|1080i|fhd`, "1080p"},
	{`720p`, "720p"},
	{`480p`, "480p"},
})

var videoCodecPatterns = compileAll([][2]string{
	{`x265|h265|hevc`, "H.265"},
	{`x264|h264|avc`, "H.264"},
})

var audioCodecPatterns = compileAll([][2]string{
	{`truehd`, "TrueHD"},
	{`dts[\-_ ]?hd|dtshd`, "DTS-HD"},
	{`dts`, "DTS"},
	{`eac3|dd\+`, "E-AC3"},
	{`ac3`, "AC3"},
	{`flac`, "FLAC"},
	{`aac`, "AAC"},
	{`mp3`, "MP3"},
})

var sourcePatterns = compileAll([][2]string{
	{`web[\-_ ]?dl`, "WEB-DL"},
	{`web[\-_ ]?rip`, "WEBRip"},
	{`blu[\-_ ]?ray|bdrip|bd[\-_ ]?remux`, "BluRay"},
	{`hdtv`, "HDTV"},
	{`dvd[\-_ ]?rip`, "DVDRip"},
})

var resolutionWH = map[string][2]int{
	"480p":  {854, 480},
	"720p":  {1280, 720},
	"1080p": {1920, 1080},
	"2160p": {3840, 2160},
}

func firstMatch(patterns []pattern, name string) string {
	for _, p := range patterns {
		if p.re.MatchString(name) {
			return p.value
		}
	}
	return ""
}

// ParseFilename 对应 parse_filename：只看 basename（先按 / 再按 \ 切）。
func ParseFilename(filename string) Meta {
	name := filename
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.LastIndex(name, `\`); i >= 0 {
		name = name[i+1:]
	}
	return Meta{
		Resolution: firstMatch(resolutionPatterns, name),
		VideoCodec: firstMatch(videoCodecPatterns, name),
		AudioCodec: firstMatch(audioCodecPatterns, name),
		Source:     firstMatch(sourcePatterns, name),
	}
}

// ResolutionToWH 对应 resolution_to_wh：未知返回 (0, 0)。
func ResolutionToWH(resolution string) (int, int) {
	if resolution == "" {
		return 0, 0
	}
	if wh, ok := resolutionWH[strings.ToLower(resolution)]; ok {
		return wh[0], wh[1]
	}
	return 0, 0
}
