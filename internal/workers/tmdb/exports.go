package tmdb

import "strings"

// StripYearTail 剥目录名尾部年份（_YEAR_TAIL_RE.sub(" ") 后折叠空白
// 并去首尾分隔符），供 altmeta 的 Bangumi 查询清洗共用同一口径。
func StripYearTail(s string) string {
	out := yearTailRe.ReplaceAllString(s, " ")
	out = spaceRe.ReplaceAllString(out, " ")
	return strings.Trim(out, " -_.()（）")
}
