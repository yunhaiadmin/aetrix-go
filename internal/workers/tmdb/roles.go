package tmdb

import (
	"regexp"
	"strings"
)

// _HAN_RE 与 _ROMANIZED_RE 与 Python tmdb.py 同款正则。
var hanRe = regexp.MustCompile("[\u3400-\u4dbf\u4e00-\u9fff\uf900-\ufaff]")

var romanizedRe = regexp.MustCompile(`^[A-Za-z][A-Za-z'\-]*(?: [A-Za-z][A-Za-z'\-]*){0,3}$`)

// IsRomanizedRole 复刻 tmdb.is_romanized_role：演员名是汉字、角色名
// 却是纯拉丁字母的短串（多为拼音）→ true。
func IsRomanizedRole(name, role string) bool {
	if role == "" || name == "" {
		return false
	}
	return hanRe.MatchString(name) && !hanRe.MatchString(role) &&
		romanizedRe.MatchString(strings.TrimSpace(role))
}
