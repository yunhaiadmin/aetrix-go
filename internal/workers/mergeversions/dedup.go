package mergeversions

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// dedup.py 的名字归一与主行选举（逐字移植）。

var trailingBrokenYearRe = regexp.MustCompile(`[\(（\[【［]\s*(19|20)\d{2}\s*$`)
var trailingYearRe = regexp.MustCompile(`(19|20)\d{2}$`)

// NormalizeName 对应 dedup.normalize_name：NFKC → 小写 → 剥行尾
// 残缺年份 → 只保留字母数字（Unicode 类别 L*/N*，与 Python
// str.isalnum 在 BMP 常用域一致）。
func NormalizeName(name string) string {
	if name == "" {
		return ""
	}
	s := norm.NFKC.String(name)
	s = strings.ToLower(s)
	s = trailingBrokenYearRe.ReplaceAllString(s, "")
	var b strings.Builder
	for _, ch := range s {
		if unicode.IsLetter(ch) || unicode.Is(unicode.Nd, ch) ||
			unicode.Is(unicode.Nl, ch) || unicode.Is(unicode.No, ch) {
			b.WriteRune(ch)
		}
	}
	return b.String()
}

const looseParticles = "的之和与特·-＆&・･•"

// NormalizeNameLoose 对应 dedup.normalize_name_loose（env
// SERIES_LOOSE_PARTICLES 追加虚词，读时小写）。
func NormalizeNameLoose(name string, getenv func(string) string) string {
	s := NormalizeName(name)
	s = trailingYearRe.ReplaceAllString(s, "")
	extra := ""
	if getenv != nil {
		extra = strings.ToLower(getenv("SERIES_LOOSE_PARTICLES"))
	}
	particles := looseParticles + extra
	var b strings.Builder
	for _, ch := range s {
		if !strings.ContainsRune(particles, ch) {
			b.WriteRune(ch)
		}
	}
	return b.String()
}

var externalIDKeys = []string{"tmdb", "imdb", "douban", "bangumi", "anilist", "tvmaze", "tvdb"}

// externalIDPresent 对应 identity_gate._external_id_present。
func externalIDPresent(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(t) != ""
	case float64:
		return t != 0
	case bool:
		return t
	default:
		return strings.TrimSpace(pyStrAny(v)) != ""
	}
}

func pyStrAny(v any) string {
	switch t := v.(type) {
	case json.Number:
		return t.String()
	default:
		return ""
	}
}

// isBoundRow 对应 identity_gate.is_bound_row。
func isBoundRow(it *item) bool {
	if strStrip(it.TMDBID) != "" || strStrip(it.IMDBID) != "" {
		return true
	}
	if it.ExternalIDs == nil || strings.TrimSpace(*it.ExternalIDs) == "" {
		return false
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(*it.ExternalIDs), &data); err != nil || data == nil {
		return false
	}
	for _, key := range externalIDKeys {
		if v, ok := data[key]; ok && externalIDPresent(v) {
			return true
		}
	}
	return false
}

type primaryScore struct {
	noPath, noPoster, noTMDB, noOverview int
	id                                   int64
}

func scoreOf(it *item) primaryScore {
	s := primaryScore{id: it.ID}
	if strVal(it.FilePath) == "" {
		s.noPath = 1
	}
	if strVal(it.PosterPath) == "" && strVal(it.PrimaryImageURL) == "" {
		s.noPoster = 1
	}
	if strStrip(it.TMDBID) == "" {
		s.noTMDB = 1
	}
	if strStrip(it.Overview) == "" {
		s.noOverview = 1
	}
	return s
}

func scoreLess(a, b primaryScore) bool {
	if a.noPath != b.noPath {
		return a.noPath < b.noPath
	}
	if a.noPoster != b.noPoster {
		return a.noPoster < b.noPoster
	}
	if a.noTMDB != b.noTMDB {
		return a.noTMDB < b.noTMDB
	}
	if a.noOverview != b.noOverview {
		return a.noOverview < b.noOverview
	}
	return a.id < b.id
}

// pickPrimary 对应 dedup.pick_primary（phase3 开启时先筛已绑定行）。
func pickPrimary(group []*item, phase3 bool) *item {
	cands := group
	if len(group) > 1 && phase3 {
		var bound []*item
		for _, it := range group {
			if isBoundRow(it) {
				bound = append(bound, it)
			}
		}
		if len(bound) > 0 {
			cands = bound
		}
	}
	best := cands[0]
	bestScore := scoreOf(best)
	for _, it := range cands[1:] {
		if sc := scoreOf(it); scoreLess(sc, bestScore) {
			best, bestScore = it, sc
		}
	}
	return best
}
