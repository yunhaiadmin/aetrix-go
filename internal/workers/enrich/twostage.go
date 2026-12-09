package enrich

// twostage.go —— 两段式识别/补资料（identify_two_stage.py）+ 规则包打戳
// （rule_pack.py 的 default_pack/effective_hash 子集）。
// 开关：IDENTIFY_STAGE_ENABLED / IDENTIFY_FILL_STAGE_ENABLED 缺省开，
// IDENTIFY_FRODO_FILL_ENABLED 缺省关，IDENTIFY_UNFILLED_RETRY_SEC 缺省 300。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/metasources"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// episodePlaceholderRe 是单集占位标题判定（tmdbapply.go 共用）。
var episodePlaceholderRe = regexp.MustCompile(`^第\s*\d+\s*集$`)

// IdentifyEnabled / FillEnabled / FrodoFillEnabled 是两段式三开关。
func IdentifyEnabled() bool { return EnvFlag("IDENTIFY_STAGE_ENABLED", true) }
func FillEnabled() bool     { return EnvFlag("IDENTIFY_FILL_STAGE_ENABLED", true) }
func FrodoFillEnabled() bool {
	return EnvFlag("IDENTIFY_FRODO_FILL_ENABLED", false)
}

// UnfilledRetrySec 是 IDENTIFY_UNFILLED_RETRY_SEC（缺省 300）。
func UnfilledRetrySec() int { return EnvInt("IDENTIFY_UNFILLED_RETRY_SEC", 300) }

// ---- 规则包（rule_pack.default_pack） ----

var defaultStripTerms = []string{
	"2160p", "1440p", "1080p", "1080i", "720p", "480p", `\d{3,4}[pi]`,
	"4k", "8k", "uhd", `hdr10\+?`, "hdr", "dolby", "dv", "hevc",
	`h\.?264`, "x264", `h\.?265`, "x265",
	`ddp\s+\d\s+\d`, `dd\s+\d\s+\d`, `dts\s+\d\s+\d`,
	`eac3\s+\d\s+\d`, `ac3\s+\d\s+\d`, `aac\s+\d\s+\d`,
	"aac", "ac3", "eac3", "dts", "flac", "truehd", "atmos", "ddp",
	"adweb",
	`web[\s\-]?dl`, "webrip", "web", "remux", `blu[\s\-]?ray`, "bluray",
	"bdrip", "brrip", "hdtv", "dvdrip", "diy", "repack", "proper",
	"multi", "internal", "chs&eng", "chs", "cht", "eng", "gb", "big5",
}

// RulePack 是 default_pack() 的生效视图。
type RulePack struct {
	Name           string
	Version        string
	EffectiveTerms []string
	ProtectedTerms []string
	EffectiveHash  string
}

func envTermList(key string) []string {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	var parsed []string
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil
	}
	out := []string{}
	for _, t := range parsed {
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

// DefaultRulePack 是 rule_pack.default_pack()：env 三层覆盖 + effective_hash。
func DefaultRulePack() RulePack {
	custom := envTermList("RULE_PACK_CUSTOM_TERMS")
	disabled := envTermList("RULE_PACK_DISABLED_DEFAULT_TERMS")
	protected := envTermList("RULE_PACK_PROTECTED_TERMS")
	disabledSet := map[string]bool{}
	for _, t := range disabled {
		disabledSet[strings.ToLower(t)] = true
	}
	effective := []string{}
	for _, t := range defaultStripTerms {
		if !disabledSet[strings.ToLower(t)] {
			effective = append(effective, t)
		}
	}
	effective = append(effective, custom...)
	payload := map[string]any{
		"name":            "naming-cleanup",
		"version":         "v2",
		"effective_terms": effective,
		"protected_terms": protected,
	}
	return RulePack{
		Name:           "naming-cleanup",
		Version:        "v2",
		EffectiveTerms: effective,
		ProtectedTerms: protected,
		EffectiveHash:  canonicalHash(payload),
	}
}

// canonicalHash 是 rule_pack._canonical_hash：json.dumps(sort_keys,
// separators=(",",":"), ensure_ascii=False) 后 sha256。
func canonicalHash(payload map[string]any) string {
	keys := make([]string, 0, len(payload))
	for k := range payload {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(jsonNoEscape(k))
		buf.WriteByte(':')
		buf.WriteString(jsonValueNoEscape(payload[k]))
	}
	buf.WriteByte('}')
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:])
}

func jsonNoEscape(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimRight(buf.String(), "\n")
}

func jsonValueNoEscape(v any) string {
	switch t := v.(type) {
	case string:
		return jsonNoEscape(t)
	case []string:
		parts := make([]string, len(t))
		for i, s := range t {
			parts[i] = jsonNoEscape(s)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case nil:
		return "null"
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// ---- 身份归一与年份 ----

// cleanIdentity 是 _clean_identity：None/纯空白不算身份。
func cleanIdentity(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(t)
	default:
		s := strings.TrimSpace(idStr(t))
		return s
	}
}

var trailingYearBracketRe = regexp.MustCompile(`[(（\[]\s*(\d{4})\s*[)）\]]\s*$`)
var trailingYearPlainRe = regexp.MustCompile(`(\d{4})\s*$`)

// TitleTrailingYear 是 _title_trailing_year。
func TitleTrailingYear(name string) *int {
	text := strings.TrimSpace(name)
	if text == "" {
		return nil
	}
	yearMax := time.Now().Year() + 2
	if m := trailingYearBracketRe.FindStringSubmatchIndex(text); m != nil {
		year, _ := strconv.Atoi(text[m[2]:m[3]])
		clean := strings.TrimSpace(text[:m[0]])
		if clean != "" && year >= 1900 && year <= yearMax {
			return &year
		}
		return nil
	}
	if m := trailingYearPlainRe.FindStringSubmatchIndex(text); m != nil {
		start := m[2]
		if start == 0 {
			return nil
		}
		prev := text[start-1]
		if prev >= '0' && prev <= '9' {
			return nil
		}
		clean := strings.TrimSpace(text[:start])
		year, _ := strconv.Atoi(text[m[2]:m[3]])
		if clean != "" && year >= 1900 && year <= yearMax {
			return &year
		}
	}
	return nil
}

// KnownItemYear 是 known_item_year：production_year 优先、片名尾黏年份兜底。
func KnownItemYear(it *Item) *int {
	if y := it.Year(); y != nil && *y > 0 {
		return y
	}
	return TitleTrailingYear(it.Name())
}

// KnownItemYears 是 known_item_years（去重，production_year 在前）。
func KnownItemYears(it *Item) []int {
	var years []int
	if y := it.Year(); y != nil && *y > 0 {
		years = append(years, *y)
	}
	if tail := TitleTrailingYear(it.Name()); tail != nil {
		dup := false
		for _, y := range years {
			if y == *tail {
				dup = true
			}
		}
		if !dup {
			years = append(years, *tail)
		}
	}
	return years
}

// BindingRejectReasonForItem 是 binding_reject_reason_for_item：逐已知年份
// 过 tmdb.BindingRejectReason，任一冲突即拒。
func BindingRejectReasonForItem(data map[string]any, kind string, it *Item) string {
	years := KnownItemYears(it)
	if len(years) == 0 {
		return tmdb.BindingRejectReason(data, kind, nil)
	}
	for _, y := range years {
		yy := y
		if r := tmdb.BindingRejectReason(data, kind, &yy); r != "" {
			return r
		}
	}
	return ""
}

// SearchBindingTitleRejectReason 是 search_binding_title_reject_reason。
func SearchBindingTitleRejectReason(data map[string]any, it *Item, extraNames []string) string {
	if data == nil {
		return ""
	}
	var itemNames []string
	if n := tmdb.NormText(it.Name()); n != "" {
		itemNames = append(itemNames, n)
	}
	for _, n := range extraNames {
		if nn := tmdb.NormText(n); nn != "" {
			itemNames = append(itemNames, nn)
		}
	}
	if len(itemNames) == 0 {
		return ""
	}
	var names []string
	for _, k := range []string{"name", "title", "original_name", "original_title"} {
		if n := tmdb.NormText(mStr(data, k)); n != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return ""
	}
	for _, q := range itemNames {
		for _, n := range names {
			if strings.Contains(q, n) || strings.Contains(n, q) {
				return ""
			}
		}
	}
	return "title_mismatch"
}

// ---- Binding 与 extract_binding ----

// Binding 是一次识别绑定（extract_binding 的返回形状）。
type Binding struct {
	Provider   string
	ExternalID string
	TMDBID     string
	ImdbID     string
	DoubanID   string
	Confidence string
	Evidence   map[string]any
}

// ExtractBinding 是 extract_binding（纯函数，不写库）。
func ExtractBinding(it *Item, f *Fetched) *Binding {
	var nfo *NFOData
	var details map[string]any
	if f != nil {
		nfo = f.NFO
		details = f.TMDBDetails
	}
	itemTMDB := cleanIdentity(it.TmdbID())
	var fetchedTMDB, nfoTMDB string
	if f != nil {
		fetchedTMDB = cleanIdentity(f.TMDBID)
	}
	if nfo != nil {
		nfoTMDB = cleanIdentity(nfo.TmdbID)
	}
	var hitTMDB string
	if f != nil && f.TMDBHit != nil {
		hitTMDB = cleanIdentity(f.TMDBHit["id"])
	}
	hadTMDB := itemTMDB != ""
	tmdbID := firstIdentity(it.TmdbID(), fetchedTMDB, nfoTMDB, hitTMDB)
	var detailsImdb, nfoImdb string
	if details != nil {
		detailsImdb = cleanIdentity(details["imdb_id"])
	}
	if nfo != nil {
		nfoImdb = cleanIdentity(nfo.ImdbID)
	}
	imdbID := firstIdentity(it.ImdbID(), detailsImdb, nfoImdb)
	if tmdbID == "" && imdbID == "" {
		if b := multisourceBridge(f); b != nil {
			return b
		}
		return doubanBinding(it, f)
	}
	provider, externalID := "tmdb", tmdbID
	if tmdbID == "" {
		provider, externalID = "imdb", imdbID
	}
	confidence := "search"
	if hadTMDB || nfoTMDB != "" {
		confidence = "explicit"
	}
	source := "fetched"
	switch {
	case hadTMDB:
		source = "item"
	case nfoTMDB != "":
		source = "nfo"
	case fetchedTMDB != "":
		source = "fetched"
	case hitTMDB != "":
		source = "search"
	}
	evidence := map[string]any{
		"tmdb_id_source": source,
		"has_details":    details != nil && len(details) > 0,
		"has_nfo":        nfo != nil,
		"item_type":      it.Str("item_type"),
		"item_title":     it.Name(),
	}
	return &Binding{
		Provider: provider, ExternalID: externalID,
		TMDBID: tmdbID, ImdbID: imdbID,
		Confidence: confidence, Evidence: evidence,
	}
}

// multisourceBridge 是 _multisource_bridge。
func multisourceBridge(f *Fetched) *Binding {
	if f == nil || f.Multisource == nil {
		return nil
	}
	ext := f.Multisource.ExternalIDs
	tmdbID := cleanIdentity(ext["tmdb"])
	imdbID := cleanIdentity(ext["imdb"])
	if tmdbID == "" && imdbID == "" {
		return nil
	}
	provider, externalID := "tmdb", tmdbID
	if tmdbID == "" {
		provider, externalID = "imdb", imdbID
	}
	evidence := map[string]any{
		"binding_source": "multisource",
		"matched_by":     "multisource_external_ids",
	}
	if tmdbID != "" {
		evidence["tmdb_id_source"] = "multisource"
	} else {
		evidence["tmdb_id_source"] = nil
	}
	if imdbID != "" {
		evidence["imdb_id_source"] = "multisource"
	} else {
		evidence["imdb_id_source"] = nil
	}
	return &Binding{
		Provider: provider, ExternalID: externalID,
		TMDBID: tmdbID, ImdbID: imdbID,
		Confidence: "search", Evidence: evidence,
	}
}

func doubanBindingDict(doubanID, source string) *Binding {
	matchedBy := source
	if source == "douban_rich" {
		matchedBy = "douban_fallback"
	}
	return &Binding{
		Provider: "douban", ExternalID: doubanID, DoubanID: doubanID,
		Confidence: "search",
		Evidence: map[string]any{
			"binding_source":   source,
			"matched_by":       matchedBy,
			"douban_id_source": source,
		},
	}
}

func coerceYear(v any) *int {
	s := idStr(v)
	if len(s) > 4 {
		s = s[:4]
	}
	y, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || y < 1900 || y > 2100 {
		return nil
	}
	return &y
}

// doubanBinding 是 _douban_binding（认亲三路）。
func doubanBinding(it *Item, f *Fetched) *Binding {
	if own := cleanIdentity(it.ExternalID("douban")); own != "" {
		return doubanBindingDict(own, "item_external_ids")
	}
	if f != nil && f.DoubanFallbackHit != nil {
		hit := f.DoubanFallbackHit
		doubanID := cleanIdentity(hit.ID)
		hitTitle := strings.TrimSpace(hit.Title)
		if doubanID != "" && hitTitle != "" {
			itemYear := KnownItemYear(it)
			hitYear := coerceYear(hit.Year)
			if metasources.TitleConsistent(it.Name(), hitTitle) &&
				(itemYear == nil || hitYear == nil || *itemYear == *hitYear) {
				return doubanBindingDict(doubanID, "douban_rich")
			}
		}
	}
	if f != nil && f.Multisource != nil {
		if doubanID := cleanIdentity(f.Multisource.ExternalIDs["douban"]); doubanID != "" {
			return doubanBindingDict(doubanID, "multisource")
		}
	}
	return nil
}

// ResolveImdbID 是 resolve_imdb_id。fetcher 为 nil 时只读已有证据。
func (e *Env) ResolveImdbID(it *Item, f *Fetched, fetcher func(tmdbID, kind string) (map[string]any, error)) (string, string) {
	if v := cleanIdentity(it.ImdbID()); v != "" {
		return v, "item"
	}
	var details map[string]any
	var nfo *NFOData
	if f != nil {
		details = f.TMDBDetails
		nfo = f.NFO
	}
	if details != nil {
		if v := cleanIdentity(details["imdb_id"]); v != "" {
			return v, "details"
		}
		if ext := mMap(details, "external_ids"); ext != nil {
			if v := cleanIdentity(ext["imdb_id"]); v != "" {
				return v, "details_external_ids"
			}
		}
	}
	if nfo != nil {
		if v := cleanIdentity(nfo.ImdbID); v != "" {
			return v, "nfo"
		}
	}
	var fetchedTMDB string
	if f != nil {
		fetchedTMDB = f.TMDBID
	}
	tmdbID := firstIdentity(it.TmdbID(), fetchedTMDB, nfoTMDBOf(nfo))
	if tmdbID == "" || fetcher == nil {
		return "", ""
	}
	kind := it.Str("item_type")
	if kind != "movie" && kind != "series" {
		return "", ""
	}
	data, err := fetcher(tmdbID, kind)
	if err != nil {
		e.Log.Warn("TMDB→IMDb 显式解析失败", slog.Int64("id", it.ID()), slog.String("tmdb_id", tmdbID), slog.Any("err", err))
		return "", ""
	}
	if data == nil {
		return "", ""
	}
	resolved := cleanIdentity(data["imdb_id"])
	if resolved == "" {
		if ext := mMap(data, "external_ids"); ext != nil {
			resolved = cleanIdentity(ext["imdb_id"])
		}
	}
	if resolved != "" {
		return resolved, "tmdb_details"
	}
	return "", ""
}

func nfoTMDBOf(nfo *NFOData) string {
	if nfo == nil {
		return ""
	}
	return nfo.TmdbID
}

// upsertStage 是 _upsert_stage_record：钉规则包版本/哈希，evidence 同步一份。
// binding 为 nil 时保留既有记录的 provider/external_id/confidence/evidence
// （Python 只在 binding 非空时改这四项）。
func (e *Env) upsertStage(ctx context.Context, q Querier, itemID int64, stage string, b *Binding) error {
	pack := DefaultRulePack()
	var provider, externalID, confidence, evidenceJSON string
	if b != nil {
		provider = b.Provider
		externalID = b.ExternalID
		confidence = b.Confidence
		ev := map[string]any{}
		for k, v := range b.Evidence {
			ev[k] = v
		}
		ev["rule_pack_version"] = pack.Version
		ev["rule_pack_hash"] = pack.EffectiveHash
		raw, _ := json.Marshal(ev)
		evidenceJSON = string(raw)
	} else {
		var p, x, c, ev *string
		err := q.QueryRow(ctx, `
			SELECT provider, external_id, confidence, evidence_json
			FROM enrich_stage_records WHERE item_id=$1`, itemID).Scan(&p, &x, &c, &ev)
		if err == nil {
			provider, externalID, confidence, evidenceJSON = strDeref(p), strDeref(x), strDeref(c), strDeref(ev)
		}
	}
	return UpsertStageRecord(ctx, q, itemID, stage, provider, externalID, confidence, evidenceJSON, pack.Version, pack.EffectiveHash)
}

func strDeref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ---- 远端身份认亲（inherit_binding_from_remote_identity） ----

type donorRow struct {
	id     int64
	tmdbID string
	imdbID string
}

// donorBinding 是 _donor_binding：恰好一种绑定对才可继承。
func donorBinding(rows []donorRow) (tmdbID, imdbID string, ambiguous, ok bool) {
	type pair struct{ t, i string }
	seen := map[pair]bool{}
	var only pair
	for _, r := range rows {
		t := cleanIdentity(r.tmdbID)
		i := cleanIdentity(r.imdbID)
		if t == "" && i == "" {
			continue
		}
		p := pair{t, i}
		if !seen[p] {
			seen[p] = true
			only = p
		}
	}
	if len(seen) == 0 {
		return "", "", false, false
	}
	if len(seen) > 1 {
		return "", "", true, false
	}
	return only.t, only.i, false, true
}

// InheritBindingFromRemoteIdentity 是 inherit_binding_from_remote_identity。
func (e *Env) InheritBindingFromRemoteIdentity(ctx context.Context, q Querier, it *Item) *Binding {
	kind := it.Str("item_type")
	if kind != "movie" && kind != "series" {
		return nil
	}
	if cleanIdentity(it.TmdbID()) != "" || cleanIdentity(it.ImdbID()) != "" {
		return nil
	}
	load := func(query string, args ...any) []donorRow {
		rows, err := q.Query(ctx, query, args...)
		if err != nil {
			return nil
		}
		defer rows.Close()
		var out []donorRow
		for rows.Next() {
			var r donorRow
			var t, i *string
			if err := rows.Scan(&r.id, &t, &i); err != nil {
				return out
			}
			r.tmdbID = strDeref(t)
			r.imdbID = strDeref(i)
			out = append(out, r)
		}
		return out
	}
	var pairT, pairI string
	layer := ""
	var donors []donorRow
	if fid := it.Str("drive_file_id"); fid != "" {
		donors = load(`
			SELECT id, tmdb_id, imdb_id FROM emby_items
			WHERE drive_file_id=$1 AND deleted_at IS NULL
			  AND merged_into_id IS NULL AND id<>$2`, fid, it.ID())
		t, i, ambiguous, ok := donorBinding(donors)
		if ambiguous {
			e.Log.Warn("远端身份认亲放弃（file_id 歧义）", slog.Int64("id", it.ID()), slog.Int("rows", len(donors)))
			return nil
		}
		if ok {
			pairT, pairI, layer = t, i, "file_id"
		}
	}
	if layer == "" {
		hash := it.Str("content_hash")
		algo := it.Str("content_hash_algo")
		size := it.Int("size")
		if hash != "" && algo != "" && size > 0 {
			donors = load(`
				SELECT id, tmdb_id, imdb_id FROM emby_items
				WHERE content_hash=$1 AND content_hash_algo=$2 AND size=$3
				  AND deleted_at IS NULL AND merged_into_id IS NULL AND id<>$4`,
				hash, algo, size, it.ID())
			t, i, ambiguous, ok := donorBinding(donors)
			if ambiguous {
				e.Log.Warn("远端身份认亲放弃（content_hash 歧义）", slog.Int64("id", it.ID()))
				return nil
			}
			if ok {
				pairT, pairI, layer = t, i, "content_hash"
			}
		}
	}
	if layer == "" {
		return nil
	}
	donorIDs := map[int64]bool{}
	var minDonor int64
	for _, r := range donors {
		if !donorIDs[r.id] {
			donorIDs[r.id] = true
			if minDonor == 0 || r.id < minDonor {
				minDonor = r.id
			}
		}
	}
	provider, externalID := "tmdb", pairT
	if pairT == "" {
		provider, externalID = "imdb", pairI
	}
	return &Binding{
		Provider: provider, ExternalID: externalID,
		TMDBID: pairT, ImdbID: pairI, Confidence: "inherited",
		Evidence: map[string]any{
			"remote_identity_layer": layer,
			"donor_item_id":         minDonor,
			"donor_count":           len(donorIDs),
			"item_type":             kind,
			"item_title":            it.Name(),
		},
	}
}

// ---- 识别段（apply_identity） ----

// ApplyIdentity 是 apply_identity：只写身份列 + 一段识别记录。
// fetcher 是 TMDB 详情取数器（resolve_imdb_id 专用通道），可为 nil。
func (e *Env) ApplyIdentity(ctx context.Context, q Querier, it *Item, f *Fetched, fetcher func(tmdbID, kind string) (map[string]any, error)) *Binding {
	if it.Bool("manual_unbound") {
		e.Log.Info("识别段跳过（人工解绑标记）", slog.Int64("id", it.ID()))
		return nil
	}
	binding := ExtractBinding(it, f)
	if binding != nil && binding.Provider == "douban" {
		if inherited := e.InheritBindingFromRemoteIdentity(ctx, q, it); inherited != nil {
			binding = inherited
		}
	}
	if binding == nil {
		binding = e.InheritBindingFromRemoteIdentity(ctx, q, it)
	}
	if binding == nil {
		return nil
	}
	// 绑定复核门：只用现成 details/hit 证据，details_not_found 降为放行。
	if binding.TMDBID != "" {
		kind := it.Str("item_type")
		if kind == "series" || kind == "movie" {
			var det map[string]any
			if f != nil && f.TMDBDetails != nil && len(f.TMDBDetails) > 0 {
				det = f.TMDBDetails
			} else if f != nil && f.TMDBHit != nil && idStr(f.TMDBHit["id"]) != "" {
				det = f.TMDBHit
			}
			if det != nil {
				reason := BindingRejectReasonForItem(det, kind, it)
				if reason == "details_not_found" {
					reason = ""
				}
				if reason != "" {
					e.Log.Warn("识别段绑定复核拒绝", slog.Int64("id", it.ID()),
						slog.String("tmdb_id", binding.TMDBID), slog.String("reason", reason))
					return nil
				}
				if binding.Evidence["tmdb_id_source"] == "search" {
					if tr := SearchBindingTitleRejectReason(det, it, nil); tr != "" {
						e.Log.Warn("识别段绑定复核拒绝", slog.Int64("id", it.ID()),
							slog.String("tmdb_id", binding.TMDBID), slog.String("reason", tr))
						return nil
					}
				}
			}
		}
	}
	if binding.TMDBID != "" && binding.ImdbID == "" {
		if resolved, source := e.ResolveImdbID(it, f, fetcher); resolved != "" {
			binding.ImdbID = resolved
			if source == "tmdb_details" {
				binding.Evidence["imdb_id_source"] = "tmdb_explicit"
			}
		}
	}
	if strings.TrimSpace(it.TmdbID()) == "" && binding.TMDBID != "" {
		it.SetTmdbID(binding.TMDBID)
	}
	if strings.TrimSpace(it.ImdbID()) == "" && binding.ImdbID != "" {
		it.SetImdbID(binding.ImdbID)
	}
	if binding.DoubanID != "" {
		it.MergeExternalID("douban", binding.DoubanID)
	}
	if err := e.upsertStage(ctx, q, it.ID(), "identified", binding); err != nil {
		e.Log.Warn("识别段记录写入失败", slog.Int64("id", it.ID()), slog.Any("err", err))
	}
	e.Log.Info("识别段提交", slog.Int64("id", it.ID()),
		slog.String("provider", binding.Provider), slog.String("external_id", binding.ExternalID),
		slog.String("confidence", binding.Confidence))
	return binding
}

// ---- 补资料段（apply_fill） ----

var fillFields = []string{"overview", "poster_path", "backdrop_path", "community_rating", "genres", "studios"}
var frodoFillFields = []string{"overview", "community_rating", "poster_path"}

// fillCandidates 是 fill_candidates_from_fetched。
func fillCandidates(f *Fetched) map[string]any {
	var details map[string]any
	if f != nil {
		details = f.TMDBDetails
	}
	out := map[string]any{}
	if details != nil {
		if v := mStr(details, "overview"); v != "" {
			out["overview"] = v
		}
		if v := details["vote_average"]; v != nil {
			out["community_rating"] = v
		}
	}
	poster := ""
	if f != nil && f.Side != nil {
		poster = f.Side.Poster
	}
	if poster == "" && details != nil {
		poster = mStr(details, "poster_path")
	}
	if poster != "" {
		out["poster_path"] = poster
	}
	backdrop := ""
	if f != nil && f.Side != nil {
		backdrop = f.Side.Fanart
	}
	if backdrop == "" && details != nil {
		backdrop = mStr(details, "backdrop_path")
	}
	if backdrop != "" {
		out["backdrop_path"] = backdrop
	}
	if g := genresCandidate(f, details); g != "" {
		out["genres"] = g
	}
	if names := tmdb.StudiosFromDetails(details); len(names) > 0 {
		out["studios"] = joinStudios(names)
		if joined, ok := logosAlignedJoin(joinStudios, names, tmdb.StudiosLogosFromDetails(details)); ok {
			out["studios_logos"] = joined
		}
	}
	if names := tmdb.NetworksFromDetails(details); len(names) > 0 {
		out["networks"] = joinNetworks(names)
		if joined, ok := logosAlignedJoin(joinNetworks, names, tmdb.NetworksLogosFromDetails(details)); ok {
			out["networks_logos"] = joined
		}
	}
	// 播出日期/年份（与经典路径 FillAirDates 同口径）：只产候选，
	// 是否写由字段循环的 fillStillMissing 只补缺守卫决定。
	if year, premiere := tmdb.ExtractAirDates(details); year != nil || premiere != nil {
		if premiere != nil {
			out["premiere_date"] = *premiere
		}
		if year != nil {
			out["production_year"] = *year
		}
	}
	return out
}

// genresCandidate 是 _genres_candidate：详情优先（GenresFromDetails），
// 否则 hit 的 genre_ids 经 GenreNames 映射（未知跳过），上限 4。
func genresCandidate(f *Fetched, details map[string]any) string {
	if names := tmdb.GenresFromDetails(details); len(names) > 0 {
		return strings.Join(names, ",")
	}
	if f == nil || f.TMDBHit == nil {
		return ""
	}
	var out []string
	for _, gv := range mList(f.TMDBHit, "genre_ids") {
		gid := anyInt(gv)
		if gid == nil {
			continue
		}
		name := tmdb.GenreNames[*gid]
		if name == "" {
			continue
		}
		dup := false
		for _, n := range out {
			if n == name {
				dup = true
			}
		}
		if !dup {
			out = append(out, name)
		}
		if len(out) >= 4 {
			break
		}
	}
	return strings.Join(out, ",")
}

func imageMissing(it *Item, field string) bool {
	urlField := map[string]string{"poster_path": "primary_image_url", "backdrop_path": "backdrop_image_url"}[field]
	return strings.TrimSpace(it.Str(field)) == "" && strings.TrimSpace(it.Str(urlField)) == ""
}

func fillStillMissing(it *Item, field string) bool {
	if field == "poster_path" || field == "backdrop_path" {
		return imageMissing(it, field)
	}
	switch field {
	case "community_rating":
		return it.Rating() == nil
	case "premiere_date":
		return it.TimePtr("premiere_date") == nil
	case "production_year":
		return it.Year() == nil
	default:
		return strings.TrimSpace(it.Str(field)) == ""
	}
}

// landRemoteImage 是 _land_remote_image：远程图落库（全量 URL + SetImage）。
func (e *Env) landRemoteImage(ctx context.Context, it *Item, field, value string) []string {
	urlField, kind := "primary_image_url", "Primary"
	if field == "backdrop_path" {
		urlField, kind = "backdrop_image_url", "Backdrop"
	}
	url := value
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		size := "w500"
		if kind == "Backdrop" {
			size = "w1280"
		}
		rel := value
		if !strings.HasPrefix(rel, "/") {
			rel = "/" + rel
		}
		url = e.TMDB.ImageBase(ctx) + "/" + size + rel
	}
	beforeLocal, beforeURL := it.Str(field), it.Str(urlField)
	SetImage(ctx, it, kind, url)
	var landed []string
	if it.Str(urlField) != beforeURL {
		landed = append(landed, urlField)
	}
	if it.Str(field) != beforeLocal {
		landed = append(landed, field)
	}
	return landed
}

// frodoImdbID 是 _frodo_imdb_id（裸真值口径，不发请求）。
func frodoImdbID(it *Item, f *Fetched) string {
	if v := it.ImdbID(); v != "" {
		return v
	}
	if f != nil && f.TMDBDetails != nil {
		if v := mStr(f.TMDBDetails, "imdb_id"); v != "" {
			return v
		}
	}
	if f != nil && f.NFO != nil && f.NFO.ImdbID != "" {
		return f.NFO.ImdbID
	}
	return ""
}

// frodoCandidates 是 fill_from_frodo + _frodo_candidates（开关在调用方
// 已由 FrodoFillEnabled 把关的等价位置：本函数内先查开关）。
func (e *Env) frodoCandidates(ctx context.Context, it *Item, f *Fetched) map[string]any {
	if !FrodoFillEnabled() || e.MS == nil || e.MS.Frodo == nil {
		return nil
	}
	if e.Douban != nil && e.Douban.BanRemaining() > 0 {
		e.Log.Warn("豆瓣封禁期，补资料跳过 Frodo", slog.Int64("id", it.ID()))
		return nil
	}
	kind := it.Str("item_type")
	year := KnownItemYear(it)
	var hit *metasources.FrodoHit
	var err error
	if imdb := frodoImdbID(it, f); imdb != "" {
		hit, err = e.MS.Frodo.FindByImdb(ctx, imdb, year, kind)
	}
	if hit == nil && err == nil {
		if title := it.Name(); title != "" {
			hit, err = e.MS.Frodo.SearchByTitle(ctx, title, year, kind)
		}
	}
	if err != nil || hit == nil {
		if err != nil {
			e.Log.Warn("Frodo 补资料失败，跳过", slog.Int64("id", it.ID()), slog.Any("err", err))
		}
		return nil
	}
	out := map[string]any{}
	if hit.Overview != "" {
		out["overview"] = hit.Overview
	}
	if hit.Rating != nil {
		out["community_rating"] = *hit.Rating
	}
	if hit.Image != "" {
		out["poster_path"] = hit.Image
	}
	return out
}

// ApplyFill 是 apply_fill：只在已绑定条目上只填空缺。q 是写事务。
// detailsFetcher / aggregateFetcher 由分发层注入生产 TMDB 客户端。
func (e *Env) ApplyFill(ctx context.Context, q Querier, it *Item, f *Fetched, detailsFetcher func(tmdbID, kind string) (map[string]any, error)) []string {
	if !it.IsBoundRow() {
		e.Log.Warn("补资料段拒绝未绑定条目（不写任何字段）", slog.Int64("id", it.ID()))
		return nil
	}
	var filled []string
	candidates := fillCandidates(f)
	for _, field := range []string{"overview", "community_rating", "genres", "studios", "networks", "studios_logos", "networks_logos", "premiere_date", "production_year"} {
		v, ok := candidates[field]
		if !ok {
			continue
		}
		if !fillStillMissing(it, field) {
			continue
		}
		switch field {
		case "overview":
			it.SetOverview(v.(string))
		case "genres":
			it.SetGenres(v.(string))
		case "studios":
			it.Set("studios", v.(string))
		case "networks":
			it.Set("networks", v.(string))
		case "studios_logos":
			it.Set("studios_logos", v.(string))
		case "networks_logos":
			it.Set("networks_logos", v.(string))
		case "premiere_date":
			it.Set("premiere_date", v.(time.Time))
		case "production_year":
			it.SetYear(v.(int))
		case "community_rating":
			if fv := mFloatVal(v); fv != nil {
				it.SetRating(*fv)
			} else {
				continue
			}
		}
		filled = append(filled, field)
	}
	var details map[string]any
	if f != nil {
		details = f.TMDBDetails
	}
	if imageMissing(it, "poster_path") {
		if f != nil && f.Side != nil && f.Side.Poster != "" {
			it.Set("poster_path", f.Side.Poster)
			filled = append(filled, "poster_path")
		} else if details != nil && mStr(details, "poster_path") != "" {
			filled = append(filled, e.landRemoteImage(ctx, it, "poster_path", mStr(details, "poster_path"))...)
		}
	}
	if imageMissing(it, "backdrop_path") {
		if f != nil && f.Side != nil && f.Side.Fanart != "" {
			it.Set("backdrop_path", f.Side.Fanart)
			filled = append(filled, "backdrop_path")
		} else if details != nil && mStr(details, "backdrop_path") != "" {
			filled = append(filled, e.landRemoteImage(ctx, it, "backdrop_path", mStr(details, "backdrop_path"))...)
		}
	}
	// Frodo 只补 FRODO_FILL_FIELDS 仍缺的。
	var stillMissing []string
	for _, field := range frodoFillFields {
		if fillStillMissing(it, field) {
			stillMissing = append(stillMissing, field)
		}
	}
	if len(stillMissing) > 0 {
		frodoCands := e.frodoCandidates(ctx, it, f)
		for _, field := range stillMissing {
			v, ok := frodoCands[field]
			if !ok {
				continue
			}
			if field == "poster_path" {
				filled = append(filled, e.landRemoteImage(ctx, it, field, v.(string))...)
			} else if field == "overview" {
				it.SetOverview(v.(string))
				filled = append(filled, field)
			} else if field == "community_rating" {
				if fv := mFloatVal(v); fv != nil {
					it.SetRating(*fv)
					filled = append(filled, field)
				}
			}
		}
	}
	// zh_aggregate 未迁（D-S2-12，默认关）：仍缺字段留待下轮/经典路径。
	e.applyPeopleFill(ctx, q, it, f, detailsFetcher)
	// 段记录：以条目现身份 upsert（provider tmdb 优先、confidence 空）。
	var binding *Binding
	fillTMDB := cleanIdentity(it.TmdbID())
	fillImdb := cleanIdentity(it.ImdbID())
	if fillTMDB != "" || fillImdb != "" {
		provider, externalID := "tmdb", fillTMDB
		if fillTMDB == "" {
			provider, externalID = "imdb", fillImdb
		}
		binding = &Binding{
			Provider: provider, ExternalID: externalID,
			Evidence: map[string]any{"filled_fields": filled},
		}
	}
	if err := e.upsertStage(ctx, q, it.ID(), "filled", binding); err != nil {
		e.Log.Warn("补资料段记录写入失败", slog.Int64("id", it.ID()), slog.Any("err", err))
	}
	e.Log.Info("补资料段提交", slog.Int64("id", it.ID()), slog.Any("filled", filled))
	return filled
}

func mFloatVal(v any) *float64 {
	switch t := v.(type) {
	case float64:
		return &t
	case int:
		f := float64(t)
		return &f
	case int64:
		f := float64(t)
		return &f
	}
	return nil
}

// ---- 补资料段人物环节 ----

// ensureDetailsForPeople 是 _ensure_details_for_people（补拉恰好 1 次）。
func (e *Env) ensureDetailsForPeople(it *Item, f *Fetched, fetcher func(tmdbID, kind string) (map[string]any, error)) {
	if fetcher == nil || f == nil {
		return
	}
	if f.TMDBDetails != nil {
		if _, ok := f.TMDBDetails["credits"].(map[string]any); ok {
			return
		}
	}
	tmdbID := cleanIdentity(it.TmdbID())
	if tmdbID == "" {
		return
	}
	kind := it.Str("item_type")
	if kind != "movie" && kind != "series" {
		return
	}
	data, err := fetcher(tmdbID, kind)
	if err != nil {
		e.Log.Warn("补资料段建行前补拉详情失败，跳过", slog.Int64("id", it.ID()), slog.Any("err", err))
		return
	}
	if len(data) > 0 {
		f.TMDBDetails = data
		e.Log.Info("补资料段建行前补拉详情", slog.Int64("id", it.ID()), slog.String("tmdb_id", tmdbID))
	}
}

func (e *Env) countPeople(ctx context.Context, q Querier, itemID int64) int {
	var n int
	if err := q.QueryRow(ctx, "SELECT COUNT(*) FROM emby_people WHERE item_id=$1", itemID).Scan(&n); err != nil {
		return 0
	}
	return n
}

// createPeopleRows 是 _create_people_rows。
func (e *Env) createPeopleRows(ctx context.Context, q Querier, it *Item, f *Fetched) int {
	if f == nil || f.TMDBDetails == nil {
		return 0
	}
	cast := tmdb.CastList(e.TMDB.ImageBase(ctx), f.TMDBDetails, tmdb.CastLimit)
	if len(cast) == 0 {
		return 0
	}
	if !ApplyPeopleRows(ctx, q, e.Log, it.ID(), cast, true) {
		return 0
	}
	created := e.countPeople(ctx, q, it.ID())
	if created > 0 {
		e.Log.Info("补资料段人物建行", slog.Int64("id", it.ID()), slog.Int("created", created))
	}
	return created
}

// createPeopleRowsFromAggregate 是 _create_people_rows_from_aggregate。
func (e *Env) createPeopleRowsFromAggregate(ctx context.Context, q Querier, it *Item, f *Fetched) int {
	if e.TMDB == nil || it.Str("item_type") != "series" {
		return 0
	}
	tmdbID := cleanIdentity(it.TmdbID())
	if tmdbID == "" {
		return 0
	}
	if f != nil && f.TMDBDetails != nil {
		if len(tmdb.CastList(e.TMDB.ImageBase(ctx), f.TMDBDetails, tmdb.CastLimit)) > 0 {
			return 0
		}
	}
	data, err := e.TMDB.AggregateCredits(ctx, tmdbID)
	if err != nil {
		e.Log.Warn("补资料段 aggregate 回落取数失败，跳过", slog.Int64("id", it.ID()), slog.Any("err", err))
		return 0
	}
	if len(data) == 0 {
		return 0
	}
	origLang := ""
	if f != nil && f.TMDBDetails != nil {
		origLang = mStr(f.TMDBDetails, "original_language")
	}
	rows := tmdb.AggregateCastList(e.TMDB.ImageBase(ctx), data, tmdb.CastLimit, origLang)
	if len(rows) == 0 {
		return 0
	}
	if !ApplyPeopleRows(ctx, q, e.Log, it.ID(), rows, true) {
		return 0
	}
	created := e.countPeople(ctx, q, it.ID())
	if created > 0 {
		e.Log.Info("补资料段人物建行（aggregate 回落）", slog.Int64("id", it.ID()), slog.Int("created", created))
	}
	return created
}

// applyPeopleFill 是 _apply_people_fill。
func (e *Env) applyPeopleFill(ctx context.Context, q Querier, it *Item, f *Fetched, detailsFetcher func(tmdbID, kind string) (map[string]any, error)) int {
	rows, err := loadPeople(ctx, q, it.ID())
	if err != nil {
		e.Log.Warn("人物行读取失败，跳过", slog.Int64("id", it.ID()), slog.Any("err", err))
		return 0
	}
	if len(rows) == 0 {
		e.ensureDetailsForPeople(it, f, detailsFetcher)
		created := e.createPeopleRows(ctx, q, it, f)
		if created == 0 {
			created = e.createPeopleRowsFromAggregate(ctx, q, it, f)
		}
		return created
	}
	// 有行：人物刮削补缺（开关默认关）。
	if !EnvFlag("PEOPLE_SCRAPE_ENABLED", false) {
		return 0
	}
	if f == nil || f.TMDBDetails == nil {
		return 0
	}
	cast := tmdb.CastList(e.TMDB.ImageBase(ctx), f.TMDBDetails, tmdb.CastLimit)
	byName := map[string]tmdb.CastRow{}
	for _, c := range cast {
		if c.Name != "" {
			byName[c.Name] = c
		}
	}
	if len(byName) == 0 {
		return 0
	}
	changed := 0
	for _, row := range rows {
		entry, ok := byName[row.Name]
		if !ok {
			continue
		}
		if row.Role == "" && entry.Role != "" {
			if _, err := q.Exec(ctx, "UPDATE emby_people SET role=$1 WHERE id=$2", truncStr(entry.Role, 200), row.ID); err == nil {
				changed++
			}
		}
		if row.Image == "" && entry.Image != "" {
			if _, err := q.Exec(ctx, "UPDATE emby_people SET image=$1 WHERE id=$2", truncStr(entry.Image, 1024), row.ID); err == nil {
				changed++
			}
		}
		if row.PersonTmdbID == "" && entry.PersonID != "" {
			if _, err := q.Exec(ctx, "UPDATE emby_people SET person_tmdb_id=$1 WHERE id=$2", truncStr(entry.PersonID, 32), row.ID); err == nil {
				changed++
			}
		}
	}
	if changed > 0 {
		e.Log.Info("补资料段人物补缺", slog.Int64("id", it.ID()), slog.Int("changed", changed))
	}
	return changed
}
