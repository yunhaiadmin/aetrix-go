// searchhelp.go 是 emby_server/search.py 的自由函数形态
// （search_variants / rank_items / score_item / normalize 家族）
// 与 library_scope 的可见范围口径，供 inline_search 使用。
// readapi 包里有一套与 Server 绑定的同源实现（S2/S3 已落），
// 本包按切片惯例自带副本，收敛债登记 §16。繁简转换与 readapi
// 同法：gocc 装配、失败恒等。
package tgbot

import (
	"context"
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/liuzl/gocc"
	"golang.org/x/text/unicode/norm"
)

// CandidateLimit 对齐 search.CANDIDATE_LIMIT。
const CandidateLimit = 500

var convertersOnce sync.Once
var convT2S, convS2T func(string) string

func converters() (func(string) string, func(string) string) {
	convertersOnce.Do(func() {
		convT2S = func(s string) string { return s }
		convS2T = func(s string) string { return s }
		if cc, err := gocc.New("t2s"); err == nil {
			convT2S = func(s string) string {
				out, err := cc.Convert(s)
				if err != nil {
					return s
				}
				return out
			}
		}
		if cc, err := gocc.New("s2t"); err == nil {
			convS2T = func(s string) string {
				out, err := cc.Convert(s)
				if err != nil {
					return s
				}
				return out
			}
		}
	})
	return convT2S, convS2T
}

var noiseWordRe = regexp.MustCompile(`(?i)(2160p|1080p|720p|480p|4k|uhd|hdr|dolby|dv|hevc|h264|h265|x264|x265|avc|aac|ac3|dts|flac|truehd|atmos|web-?dl|webrip|bluray|blu-ray|bdrip|remux|hdtv|repack|proper|internal|complete|multi|chs|cht|eng|gb|big5)`)

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r)
}

// stripNoise 对齐 search.strip_noise。
func stripNoise(s string) string {
	if s == "" {
		return ""
	}
	locs := noiseWordRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	runes := []rune(s)
	byteToRune := make([]int, len(s)+1)
	ri := 0
	for bi := range s {
		byteToRune[bi] = ri
		ri++
	}
	byteToRune[len(s)] = ri
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		rs, re_ := byteToRune[loc[0]], byteToRune[loc[1]]
		leftOK := rs == 0 || !isWordRune(runes[rs-1])
		rightOK := re_ >= len(runes) || !isWordRune(runes[re_])
		if !leftOK || !rightOK {
			continue
		}
		b.WriteString(string(runes[last:rs]))
		b.WriteString(" ")
		last = re_
	}
	b.WriteString(string(runes[last:]))
	return b.String()
}

var punctSet = func() map[rune]bool {
	m := map[rune]bool{}
	for _, r := range `-\\.·・、,，。:：;；!！?？'"“”‘’()（）[]{}<>《》/\\|~+=*&#@$%^` + "`" {
		m[r] = true
	}
	return m
}()

// searchNormalize 对齐 search.normalize。
func searchNormalize(str string) string {
	if str == "" {
		return ""
	}
	t2s, _ := converters()
	str = norm.NFKC.String(str)
	str = stripNoise(str)
	var b strings.Builder
	for _, r := range str {
		if punctSet[r] {
			b.WriteRune(' ')
		} else {
			b.WriteRune(r)
		}
	}
	str = t2s(b.String())
	return strings.ToLower(strings.Join(strings.Fields(str), " "))
}

// searchNormalizeCompact 对齐 search.normalize_compact。
func searchNormalizeCompact(str string) string {
	return strings.Join(strings.Fields(searchNormalize(str)), "")
}

func splitFieldsStr(raw *string) []string {
	if raw == nil || *raw == "" {
		return nil
	}
	var out []string
	for _, part := range strings.FieldsFunc(*raw, func(r rune) bool { return r == ',' || r == '|' }) {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

var pinyinInputRe = regexp.MustCompile(`^[A-Za-z]+$`)

// SearchVariants 对齐 search.search_variants（上限 6 个变体）。
func SearchVariants(term string) []string {
	t2s, s2t := converters()
	term = strings.TrimSpace(term)
	if term == "" {
		return nil
	}
	variants := []string{term, t2s(term), s2t(term)}
	core := strings.TrimSpace(stripNoise(term))
	if core != "" && core != term {
		variants = append(variants, core, t2s(core), s2t(core))
	}
	if pinyinInputRe.MatchString(term) {
		compact := strings.ToLower(strings.Join(strings.Fields(term), ""))
		if len(compact) >= 2 {
			dup := false
			for _, v := range variants {
				if compact == strings.ToLower(v) {
					dup = true
					break
				}
			}
			if !dup {
				variants = append(variants, compact)
			}
		}
	}
	var out []string
	for _, v := range variants {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		found := false
		for _, o := range out {
			if o == v {
				found = true
				break
			}
		}
		if !found {
			out = append(out, v)
		}
	}
	if len(out) > 6 {
		out = out[:6]
	}
	return out
}

func titleScore(termN, termC, value string) int {
	if value == "" {
		return 0
	}
	valueN := searchNormalize(value)
	if valueN == "" {
		return 0
	}
	if valueN == termN {
		return 100
	}
	if strings.HasPrefix(valueN, termN) {
		return 90
	}
	for _, w := range strings.Fields(valueN) {
		if strings.HasPrefix(w, termN) {
			return 80
		}
	}
	if strings.Contains(valueN, termN) {
		return 70
	}
	valueC := searchNormalizeCompact(value)
	if termC != "" && termC != termN {
		if valueC == termC {
			return 98
		}
		if strings.HasPrefix(valueC, termC) {
			return 88
		}
		if strings.Contains(valueC, termC) {
			return 68
		}
	}
	return 0
}

func strValOf(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// scoreSearchItem 对齐 search.score_item。
func scoreSearchItem(it *Item, term string) int {
	term = strings.TrimSpace(term)
	if term == "" {
		return 0
	}
	termN := searchNormalize(term)
	termC := searchNormalizeCompact(term)
	if termN == "" {
		return 0
	}
	best := 0
	if s := titleScore(termN, termC, it.Name); s > best {
		best = s
	}
	for _, field := range []*string{it.OriginalTitle, it.SortName} {
		if s := titleScore(termN, termC, strValOf(field)); s > best {
			best = s
		}
	}
	for _, spec := range []struct {
		raw             *string
		exact, contains int
	}{
		{it.Aliases, 65, 55},
		{it.Tags, 55, 40},
	} {
		for _, value := range splitFieldsStr(spec.raw) {
			valueN := searchNormalize(value)
			if valueN == "" {
				continue
			}
			var sc int
			if valueN == termN || searchNormalizeCompact(value) == termC {
				sc = spec.exact
			} else if strings.Contains(valueN, termN) ||
				(termC != "" && strings.Contains(searchNormalizeCompact(value), termC)) {
				sc = spec.contains
			}
			if sc > best {
				best = sc
			}
		}
	}
	if termC != "" {
		for _, field := range []*string{it.PinyinFull, it.PinyinInitials} {
			f := strValOf(field)
			if f == "" {
				continue
			}
			var sc int
			switch {
			case f == termC:
				sc = 52
			case strings.HasPrefix(f, termC):
				sc = 50
			case strings.Contains(f, termC):
				sc = 45
			}
			if sc > best {
				best = sc
			}
		}
	}
	for _, raw := range []*string{it.Genres, it.Studios} {
		for _, value := range splitFieldsStr(raw) {
			valueN := searchNormalize(value)
			if valueN != "" && (valueN == termN || strings.Contains(valueN, termN)) {
				if 40 > best {
					best = 40
				}
				break
			}
		}
	}
	if best == 0 {
		if nameN := searchNormalize(it.Name); nameN != "" {
			if seqRatio(termN, nameN) >= 0.72 {
				return 25
			}
		}
	}
	return best
}

// RankItems 对齐 search.rank_items。
func RankItems(items []*Item, term string) []*Item {
	type scored struct {
		it    *Item
		score int
	}
	var list []scored
	for _, it := range items {
		if sc := scoreSearchItem(it, term); sc > 0 {
			list = append(list, scored{it, sc})
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.score != b.score {
			return a.score > b.score
		}
		if sa, sb := intValOf(a.it.SeasonNumber), intValOf(b.it.SeasonNumber); sa != sb {
			return sa < sb
		}
		if ea, eb := intValOf(a.it.EpisodeNumber), intValOf(b.it.EpisodeNumber); ea != eb {
			return ea < eb
		}
		if la, lb := len([]rune(a.it.Name)), len([]rune(b.it.Name)); la != lb {
			return la < lb
		}
		return a.it.GUID < b.it.GUID
	})
	out := make([]*Item, len(list))
	for i, sc := range list {
		out[i] = sc.it
	}
	return out
}

func intValOf(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// seqRatio 是 difflib.SequenceMatcher.ratio 的等价实现（同 readapi）。
func seqRatio(a, b string) float64 {
	ra := []rune(a)
	rb := []rune(b)
	if len(ra) == 0 && len(rb) == 0 {
		return 1
	}
	if len(ra) == 0 || len(rb) == 0 {
		return 0
	}
	m := matchingBlocks(ra, rb)
	return 2 * float64(m) / float64(len(ra)+len(rb))
}

func matchingBlocks(a, b []rune) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	bestI, bestJ, bestLen := 0, 0, 0
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			if a[i-1] == b[j-1] {
				cur[j] = prev[j-1] + 1
				if cur[j] > bestLen {
					bestLen = cur[j]
					bestI = i - bestLen
					bestJ = j - bestLen
				}
			} else {
				cur[j] = 0
			}
		}
		prev, cur = cur, prev
		for j := range cur {
			cur[j] = 0
		}
	}
	if bestLen == 0 {
		return 0
	}
	return bestLen +
		matchingBlocks(a[:bestI], b[:bestJ]) +
		matchingBlocks(a[bestI+bestLen:], b[bestJ+bestLen:])
}

// ---- library_scope 口径 ----

const (
	scopeCfgDefaultEnabled   = "library_scope_default_enabled"
	scopeCfgDefaultLibraries = "library_scope_default_libraries"
	scopeCfgUserOverrides    = "library_scope_user_overrides"
	scopeMaxLibraries        = 500
	scopeMaxOverrides        = 2000
)

func scopeRaw(ctx context.Context, b *Bot, key, def string) string {
	return strings.TrimSpace(b.GetCfg(ctx, key, def))
}

func scopeTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// parseScopeList 对齐 library_scope._parse_list（坏数据当没配、去重保序）。
func parseScopeList(raw any) []int64 {
	var parsed any
	if s, ok := raw.(string); ok {
		if err := json.Unmarshal([]byte(s), &parsed); err != nil {
			return nil
		}
	} else {
		parsed = raw
	}
	arr, ok := parsed.([]any)
	if !ok {
		return nil
	}
	var out []int64
	seen := map[int64]bool{}
	for _, one := range arr {
		var v int64
		switch t := one.(type) {
		case float64:
			v = int64(t)
		case string:
			n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
			if err != nil {
				continue
			}
			v = n
		default:
			continue
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

type scopeOverride struct {
	Enabled   bool
	Libraries []int64
}

// parseScopeOverrides 对齐 library_scope._parse_overrides。
func parseScopeOverrides(raw string) map[string]scopeOverride {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || parsed == nil {
		return map[string]scopeOverride{}
	}
	out := map[string]scopeOverride{}
	count := 0
	for key, value := range parsed {
		if count >= scopeMaxOverrides {
			break
		}
		uid, err := strconv.ParseInt(strings.TrimSpace(key), 10, 64)
		if err != nil {
			continue
		}
		vm, ok := value.(map[string]any)
		if !ok {
			continue
		}
		enabled := true
		if e, ok := vm["enabled"].(bool); ok {
			enabled = e
		}
		out[strconv.FormatInt(uid, 10)] = scopeOverride{
			Enabled:   enabled,
			Libraries: parseScopeList(vm["libraries"]),
		}
		count++
	}
	return out
}

// resolveScopeIDs 对齐 library_scope._resolve：只保留还存在的库。
func (b *Bot) resolveScopeIDs(ctx context.Context, ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	rows, err := b.Pool.Query(ctx,
		`SELECT id FROM emby_libraries WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil
	}
	defer rows.Close()
	known := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			known[id] = true
		}
	}
	var out []int64
	for _, i := range ids {
		if known[i] {
			out = append(out, i)
		}
	}
	if len(out) > scopeMaxLibraries {
		out = out[:scopeMaxLibraries]
	}
	return out
}

// EffectiveScopeIDs 对齐 library_scope.effective_ids：
// 回 (ids, restricted)；restricted=false 表示不过滤（Python None）。
func (b *Bot) EffectiveScopeIDs(ctx context.Context, user *BotUser) (map[int64]bool, bool, error) {
	if user == nil {
		return nil, false, nil
	}
	if user.IsStaff {
		return nil, false, nil
	}
	overrides := parseScopeOverrides(scopeRaw(ctx, b, scopeCfgUserOverrides, "{}"))
	if ov, ok := overrides[strconv.FormatInt(user.ID, 10)]; ok && ov.Enabled {
		ids := b.resolveScopeIDs(ctx, ov.Libraries)
		if len(ids) > 0 {
			set := map[int64]bool{}
			for _, i := range ids {
				set[i] = true
			}
			return set, true, nil
		}
	}
	// 服务器默认（_fallback_policy）。
	enabled := scopeTruthy(scopeRaw(ctx, b, scopeCfgDefaultEnabled, "0"))
	ids := b.resolveScopeIDs(ctx, parseScopeList(scopeRaw(ctx, b, scopeCfgDefaultLibraries, "[]")))
	if !enabled || len(ids) == 0 {
		return nil, false, nil
	}
	set := map[int64]bool{}
	for _, i := range ids {
		set[i] = true
	}
	return set, true, nil
}

// EffectiveScopeIDsSafe 对齐 library_scope.effective_ids_safe：
// 读失败 fail-closed 回空集（staff 仍豁免）。
func (b *Bot) EffectiveScopeIDsSafe(ctx context.Context, user *BotUser) (map[int64]bool, bool) {
	ids, restricted, err := b.EffectiveScopeIDs(ctx, user)
	if err != nil {
		if user != nil && user.IsStaff {
			return nil, false
		}
		b.log().Warn("读取媒体库可见范围失败，本次按不可见处理（fail-closed）")
		return map[int64]bool{}, true
	}
	return ids, restricted
}
