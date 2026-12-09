// Package dedup 是去重口径的唯一来源（叶子包，不 import 仓内其
// 他包）：去重键（dedupKeyFor 口径）＋选主比较（memberLess 口
// 径）＋货架门 SQL 子句＋身份判定。readapi 与工人侧（itemproj、
// browseproj）共用同一份，不许各自再复制副本。
//
// 口径来源：Python dedup.py（normalize_name / dedup_key_for /
// _dedup_keep_ids 的 member 比较）与 identity_gate.is_bound_row；
// Go 侧原实现见 internal/readapi/dedup.go 与 textutil.go，本包
// 是它们的逐字抽出——行为不变，只换位置。
package dedup

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// IdentityClauseSQL 是 identity_gate.identity_clause 的物化列口
// 径（原 internal/readapi/readapi.go 的 identityClauseSQL，逐字
// 搬入；readapi 侧只留同名别名，不许再各写一份）。
const IdentityClauseSQL = `((item_type IN ('movie','series','season','episode') AND has_identity IS TRUE) OR item_type NOT IN ('movie','series','season','episode'))`

var trailingYearRe = regexp.MustCompile(`[(（\[【［]\s*(19|20)\d{2}\s*$`)

// NormalizeName 对齐 dedup.normalize_name：NFKC、小写、剥行尾未闭合
// 年份后缀、去全部非字母数字字符。
func NormalizeName(name string) string {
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

// KeyFor 对齐 dedup.dedup_key_for（字段版）：仅 movie/series 参与；
// tmdb 优先，其次归一化名＋年份；两键皆空回 ok=false，调用方以
// RawKey 回落。year 空按 0。
func KeyFor(libID *int64, itemType string, tmdbID, name *string, year *int64) (string, bool) {
	if itemType != "movie" && itemType != "series" {
		return "", false
	}
	lib := int64(0)
	if libID != nil {
		lib = *libID
	}
	if tmdb := strings.TrimSpace(strVal(tmdbID)); tmdb != "" {
		return "lib" + strconv.FormatInt(lib, 10) + "|" + itemType + "|tmdb|" + tmdb, true
	}
	normName := NormalizeName(strVal(name))
	if normName == "" {
		return "", false
	}
	y := int64(0)
	if year != nil {
		y = *year
	}
	return "lib" + strconv.FormatInt(lib, 10) + "|" + itemType + "|name|" +
		normName + "|" + strconv.FormatInt(y, 10), true
}

// RawKey 是无键组的回落键：__raw__|<item_id>。
func RawKey(itemID int64) string {
	return "__raw__|" + strconv.FormatInt(itemID, 10)
}

// Member 是一条去重候选成员的优选四元组（对齐 dedupKeepIDs 的
// member：只有 id/poster/tmdb/overview，无文件因子——
// pickPrimary 的“有文件”首因子不在 live 选主里）。
type Member struct {
	ID       int64
	Poster   bool
	Tmdb     bool
	Overview bool
}

// MemberLess 对齐 memberLess：有海报＞有 tmdb＞有简介＞id 小。
func MemberLess(a, b Member) bool {
	if a.Poster != b.Poster {
		return a.Poster
	}
	if a.Tmdb != b.Tmdb {
		return a.Tmdb
	}
	if a.Overview != b.Overview {
		return a.Overview
	}
	return a.ID < b.ID
}

// SelectWinner 在一组同键成员里按 MemberLess 选主（空组回 ok=false）。
func SelectWinner(members []Member) (Member, bool) {
	if len(members) == 0 {
		return Member{}, false
	}
	best := members[0]
	for _, m := range members[1:] {
		if MemberLess(m, best) {
			best = m
		}
	}
	return best, true
}

// identityKeys 是 is_bound_row 认的 external_ids 键（与
// identity_gate._external_ids_map 同款）。
var identityKeys = []string{"tmdb", "imdb", "douban", "bangumi", "anilist", "tvmaze", "tvdb"}

// IsBound 对齐 identity_gate.is_bound_row（movie/series 口径）：
// tmdb_id / imdb_id 任一去空白后非空即绑定；否则看 external_ids
// JSON 对象里上述任一键有非空值（坏 JSON/非对象一律不绑定；数
// 字与布尔值按 Python str() 口径恒非空）。
func IsBound(tmdbID, imdbID, externalIDs *string) bool {
	if strings.TrimSpace(strVal(tmdbID)) != "" || strings.TrimSpace(strVal(imdbID)) != "" {
		return true
	}
	raw := strings.TrimSpace(strVal(externalIDs))
	if raw == "" {
		return false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || parsed == nil {
		return false
	}
	for _, k := range identityKeys {
		v, ok := parsed[k]
		if !ok || v == nil {
			continue
		}
		switch t := v.(type) {
		case string:
			if strings.TrimSpace(t) != "" {
				return true
			}
		default:
			// 数字/布尔按 Python str() 恒有非空文本。
			return true
		}
	}
	return false
}

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
