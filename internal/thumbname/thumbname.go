// Package thumbname 是缩略图文件名 digest 提取的唯一存放处
// （批 13a）。两个变体语义不同、不可擅自归一：
//   - Digest：readapi 现行口径，认带点摘要的库封面变体
//     （<guid>.<rand8>_w600.jpg）；
//   - DigestLegacy：janitor 旧口径，按首个点切分，不认带点
//     摘要——janitor 据此区分原图/变体做清理，改口径会改变
//     清理对象，故原样保留。
package thumbname

import (
	"path/filepath"
	"regexp"
	"strings"
)

var (
	nameRe   = regexp.MustCompile(`^[0-9a-f]{8,}(_[wh][0-9]+)+$`)
	suffixRe = regexp.MustCompile(`(_[wh][0-9]+)+$`)
)

// Digest 对齐 _thumb_digest（readapi 口径）。
func Digest(name string) (string, bool) {
	ext := filepath.Ext(name)
	if ext == "" {
		return "", false
	}
	base := strings.TrimSuffix(name, ext)
	if !nameRe.MatchString(base) {
		loc := suffixRe.FindStringIndex(base)
		if loc == nil || loc[0] == 0 {
			return "", false
		}
		return base[:loc[0]], true
	}
	return strings.SplitN(base, "_", 2)[0], true
}

// DigestLegacy 复刻 image_store._thumb_digest（janitor 口径）：
// 文件名首个点之前的部分命中缩略图命名式时返回原图 digest，
// 否则空。
func DigestLegacy(name string) string {
	idx := strings.Index(name, ".")
	if idx < 0 {
		return ""
	}
	base := name[:idx]
	if !nameRe.MatchString(base) {
		return ""
	}
	return strings.SplitN(base, "_", 2)[0]
}
