package dbx

import "strings"

// like.go —— LIKE / ILIKE 模式转义的唯一实现（横切能力只许一套）。
//
// 用户输入拼进 LIKE 模式前必须先过 EscapeLike：% 与 _ 是通配符，
// 不转义时搜 "%" 命中全表、搜 "_" 命中任意单字、片名里的
// "100%" / "a_b" 也会被当模式而非字面量。调用方 SQL 须带
// ESCAPE '\'（与本转义字符一致；PG 默认转义字符也是反斜杠，
// 写明防 standard_conforming_strings 等口径漂移）。
//
// 搜索三面（readapi /Items 搜索分支、readapi SearchSurface
// 桥、tgbot 内联搜索）与既有 seeksvc / scan 调用点统一走
// 这里，不再各包一份 escapeLike。

// EscapeLike 转义 LIKE/ILIKE 模式里的字面量：反斜杠先行，
// 再 % 与 _。结果配合 ESCAPE '\' 使用。
func EscapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// LikeContains 返回「子串包含」的 LIKE 模式：% + 转义字面量 + %。
// 两侧的 % 是有意通配，中间的用户输入按字面量匹配。
func LikeContains(s string) string {
	return "%" + EscapeLike(s) + "%"
}
