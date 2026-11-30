package proto

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// 本文件对齐 gate-shell-repo/backend/emby_server 的
// user_views（MediaFolders/UserViews 别名）、missing_episodes
// 与 api.user_suggestions。

// handleViewsDelegated 对齐 media_folders / user_views 两端点：
// Python 侧都直接调 user_views("me", current_user)——即当前
// 用户本人的视图，与第 2 步 /Views 是同一实现，经 readapi 桥
// 整表委托（proto 路由层已鉴权，委托内再鉴权一次同口径）。
func (s *Server) handleViewsDelegated(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	s.shared.ServeViews(w, r)
}

// ---- 缺集（missing_episodes.compute_missing） ----

type missingSeason struct {
	SeasonNumber  int   `json:"SeasonNumber"`
	ExpectedCount int   `json:"ExpectedCount"`
	HaveCount     int   `json:"HaveCount"`
	Missing       []int `json:"Missing"`
}

type missingResult struct {
	SeriesID     string          `json:"SeriesId"`
	SeriesName   string          `json:"SeriesName"`
	Seasons      []missingSeason `json:"Seasons"`
	TotalMissing int             `json:"TotalMissing"`
	Source       string          `json:"Source"`
}

type epKey struct{ season, episode int }

func localSetOf(local map[epKey]bool) map[int]map[int]bool {
	out := map[int]map[int]bool{}
	for k := range local {
		if out[k.season] == nil {
			out[k.season] = map[int]bool{}
		}
		out[k.season][k.episode] = true
	}
	return out
}

func buildMissing(series *readapi.Item, seasonNums []int,
	expected, localBySeason map[int]map[int]bool, source string) missingResult {
	seasons := []missingSeason{}
	total := 0
	for _, sn := range seasonNums {
		exp := expected[sn]
		have := localBySeason[sn]
		missing := []int{}
		for en := range exp {
			if !have[en] {
				missing = append(missing, en)
			}
		}
		sort.Ints(missing)
		seasons = append(seasons, missingSeason{
			SeasonNumber: sn, ExpectedCount: len(exp), HaveCount: len(have),
			Missing: missing,
		})
		total += len(missing)
	}
	return missingResult{
		SeriesID: series.GUID, SeriesName: strVal(series.Name),
		Seasons: seasons, TotalMissing: total, Source: source,
	}
}

// handleMissingEpisodes 对齐 missing_episodes 读口：非剧集
// 400；本地已有集号集合与期望集合（剧集组缓存优先、否则
// TMDB 剧集详情缓存的季集数）求差。TMDB 只读磁盘缓存不回源
// （compute_missing 本体口径）。
func (s *Server) handleMissingEpisodes(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	series := s.requireItem(w, r, params["item_id"])
	if series == nil {
		return
	}
	if series.ItemType != "series" {
		writeDetail(w, http.StatusBadRequest, "Not a series")
		return
	}
	episodes, err := s.shared.QueryItems(ctx,
		`SELECT `+readapi.ItemCols+` FROM emby_items
		 WHERE series_id = $1 AND item_type = 'episode' AND deleted_at IS NULL`, series.ID)
	if err != nil {
		fail500(w)
		return
	}
	local := map[epKey]bool{}
	for _, ep := range episodes {
		sn := int(intVal(ep.SeasonNumber))
		if sn == 0 { // Python int(ep.season_number or 1)：0/NULL → 1
			sn = 1
		}
		en := int(intVal(ep.EpisodeNumber))
		if en <= 0 {
			continue
		}
		local[epKey{sn, en}] = true
	}
	localBySeason := localSetOf(local)
	// compute_missing 对 tmdb_id 先 strip 再查配置/缓存。
	tmdbID := strings.TrimSpace(strVal(series.TmdbID))

	// 剧集组优先：SystemConfig 选定组 → 只读详情缓存。
	if tmdbID != "" {
		if gid := s.shared.ConfigString(ctx, "tmdb_episode_group_"+tmdbID, ""); gid != "" {
			if hit, data := s.tmdb.LoadDetailsCache("episode_group", gid, "en-US"); hit {
				if detail, ok := data.(map[string]any); ok {
					expected := map[int]map[int]bool{}
					groups, _ := detail["groups"].([]any)
					for _, g := range groups {
						gm, ok := g.(map[string]any)
						if !ok {
							continue
						}
						eps, _ := gm["episodes"].([]any)
						for _, e := range eps {
							em, ok := e.(map[string]any)
							if !ok {
								continue
							}
							sn64, ok1 := pyIntOrOK(em["season_number"], 1)
							en64, ok2 := pyIntOrOK(em["episode_number"], 0)
							if !ok1 || !ok2 {
								continue // Python try/except：转换失败跳过该集
							}
							sn, en := int(sn64), int(en64)
							if en > 0 {
								if expected[sn] == nil {
									expected[sn] = map[int]bool{}
								}
								expected[sn][en] = true
							}
						}
					}
					if len(expected) > 0 {
						seasonSet := map[int]bool{}
						for sn := range expected {
							seasonSet[sn] = true
						}
						for k := range local {
							seasonSet[k.season] = true
						}
						nums := make([]int, 0, len(seasonSet))
						for sn := range seasonSet {
							nums = append(nums, sn)
						}
						sort.Ints(nums)
						writeJSON(w, http.StatusOK,
							buildMissing(series, nums, expected, localBySeason, "episode_group"))
						return
					}
				}
			}
		}
	}

	// TMDB 路径：语言链 [首选, zh-CN, en-US, ""] 去重，命中
	// 且 seasons 非空才采用（compute_missing 口径）。
	if tmdbID != "" {
		langs := []string{}
		seenLang := map[string]bool{}
		for _, lang := range []string{s.tmdb.PreferredLanguage(ctx), "zh-CN", "en-US", ""} {
			if !seenLang[lang] {
				seenLang[lang] = true
				langs = append(langs, lang)
			}
		}
		for _, lang := range langs {
			hit, data := s.tmdb.LoadDetailsCache("tv", tmdbID, lang)
			if !hit {
				continue
			}
			detail, ok := data.(map[string]any)
			if !ok {
				continue
			}
			seasonRows, _ := detail["seasons"].([]any)
			if len(seasonRows) == 0 {
				continue
			}
			expected := map[int]map[int]bool{}
			order := []int{}
			for _, sr := range seasonRows {
				sm, ok := sr.(map[string]any)
				if !ok {
					continue
				}
				sn64, ok1 := pyIntStrict(sm["season_number"])
				cnt64, ok2 := pyIntOK(sm["episode_count"])
				if !ok1 || !ok2 {
					continue // Python try/except：转换失败跳过该季
				}
				sn, cnt := int(sn64), int(cnt64)
				if sn < 0 || cnt <= 0 {
					continue
				}
				set := map[int]bool{}
				for en := 1; en <= cnt; en++ {
					set[en] = true
				}
				if _, dup := expected[sn]; !dup {
					order = append(order, sn)
				}
				expected[sn] = set
			}
			writeJSON(w, http.StatusOK,
				buildMissing(series, order, expected, localBySeason, "tmdb"))
			return
		}
	}
	writeJSON(w, http.StatusOK, buildMissing(series, nil, nil, localBySeason, "none"))
}

// pyIntOrOK 对齐 Python int(x or 默认) + try/except 的合体：
// x 为假值（nil / 0 / "" / false）→ 默认；可转 → 值；畸形串
// → ok=false（调用方按 Python 的 except 分支跳过）。
func pyIntOrOK(v any, def int64) (int64, bool) {
	switch t := v.(type) {
	case nil:
		return def, true
	case bool:
		if !t {
			return def, true
		}
		return 1, true
	case string:
		if t == "" {
			return def, true
		}
	}
	// 注意 or 的假值判定在转换之前：字符串 "0" 是真值 → 0，
	// 只有数值 0 / 空串 / nil / false 才落默认（上面已处理
	// nil/bool/""，这里只剩数值 0 与字符串两种形态）。
	if s, isStr := v.(string); isStr {
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	n, ok := pyIntOK(v)
	if !ok {
		return 0, false
	}
	if n == 0 {
		return def, true
	}
	return n, true
}

// pyIntStrict 对齐 Python int(x)（无 or 兜底）：nil → 失败
// （Python TypeError），其余同 pyIntOK。
func pyIntStrict(v any) (int64, bool) {
	if v == nil {
		return 0, false
	}
	return pyIntOK(v)
}

// pyIntOK 对齐 Python int(x or 0) 的可失败版：nil → 0（or
// 语义）；bool → 1/0；数字截断；数字串解析；其余失败。
func pyIntOK(v any) (int64, bool) {
	switch t := v.(type) {
	case nil:
		return 0, true
	case json.Number:
		n, err := t.Int64()
		if err != nil {
			// Python int() 对 "3.9" 串抛错、对 float 截断：
			// json.Number 的小数形态按 float 截断对齐。
			f, ferr := t.Float64()
			if ferr != nil {
				return 0, false
			}
			return int64(f), true
		}
		return n, true
	case int64:
		return t, true
	case float64:
		return int64(t), true
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// ---- 猜你喜欢（api.user_suggestions） ----

// handleSuggestions 对齐 api.user_suggestions：路径 user_id
// 不参与（Python 用 current_user）。Limit 是裸 int() 解析——
// 缺失/空 → 20、畸形 → ValueError 上抛（harness 形态为
// text/plain 500，这里同形复刻）、钳 [1, 50]。latest（最近
// 入库）+ popular（全站播放量按剧汇总）合并去重截断；
// TotalRecordCount = 合并后条数。
func (s *Server) handleSuggestions(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user := authUser(r)
	raw := r.URL.Query().Get("Limit")
	limit := 20
	if strings.TrimSpace(raw) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			writeText(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		limit = n
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 50 {
		limit = 50
	}
	scope := s.shared.ScopeIDs(ctx, user)
	scopeIDs := make([]int64, 0, len(scope))
	for id := range scope {
		scopeIDs = append(scopeIDs, id)
	}
	sort.Slice(scopeIDs, func(i, j int) bool { return scopeIDs[i] < scopeIDs[j] })

	gate := ""
	if s.shared.GateShelfOn() {
		gate = " AND " + readapi.IdentityClauseSQL
	}
	baseWhere := "item_type IN ('movie', 'series') AND is_hidden = false AND deleted_at IS NULL" + gate
	// scoped 在 baseWhere 后按需叠库范围，返回 (SQL 片段, 参数)；
	// 参数占位号从 next 起。
	scoped := func(next int) (string, []any) {
		if scope == nil {
			return "", nil
		}
		return " AND library_id = ANY($" + strconv.Itoa(next) + ")", []any{scopeIDs}
	}

	latestArgs := []any{}
	latestScope, sArgs := scoped(1)
	latestArgs = append(latestArgs, sArgs...)
	latestArgs = append(latestArgs, limit)
	latest, err := s.shared.QueryItems(ctx,
		`SELECT `+readapi.ItemCols+` FROM emby_items WHERE `+baseWhere+latestScope+
			` ORDER BY date_added DESC NULLS LAST, id DESC LIMIT $`+strconv.Itoa(len(latestArgs)),
		latestArgs...)
	if err != nil {
		fail500(w)
		return
	}

	// popular：聚合（条目软删显式过滤，同 Python 的
	// deleted_at IS NULL 明文条件）→ 过 base_q（含库范围）→
	// 按剧汇总播放量降序取 limit → 再过 base_q 按名次序取行。
	// Python 中间步的 DB 返回序无保证，同分名次以聚合序
	// （播放量降序、id 升序）定版（规格 DV-12）。
	popItems := []*readapi.Item{}
	aggRows, aerr := s.pool.Query(ctx,
		`SELECT i.id, SUM(umd.play_count) AS plays
		 FROM emby_items i
		 JOIN emby_user_media_data umd ON umd.item_id = i.id
		 WHERE umd.play_count > 0 AND i.deleted_at IS NULL
		 GROUP BY i.id ORDER BY plays DESC, i.id ASC LIMIT $1`, 3*limit)
	if aerr == nil {
		type aggRow struct {
			id    int64
			plays int64
		}
		var agg []aggRow
		for aggRows.Next() {
			var ar aggRow
			if err := aggRows.Scan(&ar.id, &ar.plays); err == nil {
				agg = append(agg, ar)
			}
		}
		aggRows.Close()
		if len(agg) > 0 {
			// filteredByIDs 过 base_q 取 ids 的行（库范围叠加）。
			filteredByIDs := func(ids []int64) ([]*readapi.Item, error) {
				fScope, fArgs := scoped(2)
				args := append([]any{ids}, fArgs...)
				return s.shared.QueryItems(ctx,
					`SELECT `+readapi.ItemCols+` FROM emby_items WHERE `+baseWhere+
						` AND id = ANY($1)`+fScope, args...)
			}
			ids := make([]int64, 0, len(agg))
			for _, ar := range agg {
				ids = append(ids, ar.id)
			}
			filtered, ferr := filteredByIDs(ids)
			if ferr == nil {
				byID := map[int64]*readapi.Item{}
				for _, it := range filtered {
					byID[it.ID] = it
				}
				type group struct {
					repID int64
					plays int64
				}
				groups := map[int64]*group{}
				var order []*group
				for _, ar := range agg {
					it, ok := byID[ar.id]
					if !ok {
						continue
					}
					key := it.ID
					if it.SeriesID != nil {
						key = *it.SeriesID
					}
					g, ok := groups[key]
					if !ok {
						g = &group{repID: it.ID}
						groups[key] = g
						order = append(order, g)
					}
					g.plays += ar.plays
				}
				sort.SliceStable(order, func(i, j int) bool { return order[i].plays > order[j].plays })
				if len(order) > limit {
					order = order[:limit]
				}
				repIDs := make([]int64, 0, len(order))
				for _, g := range order {
					repIDs = append(repIDs, g.repID)
				}
				final, ferr2 := filteredByIDs(repIDs)
				if ferr2 == nil {
					byID2 := map[int64]*readapi.Item{}
					for _, it := range final {
						byID2[it.ID] = it
					}
					for _, id := range repIDs {
						if it, ok := byID2[id]; ok {
							popItems = append(popItems, it)
						}
					}
				}
			}
		}
	}

	merged := append([]*readapi.Item{}, latest...)
	seen := map[int64]bool{}
	for _, it := range merged {
		seen[it.ID] = true
	}
	for _, it := range popItems {
		if !seen[it.ID] {
			seen[it.ID] = true
			merged = append(merged, it)
		}
	}
	if len(merged) > limit {
		merged = merged[:limit]
	}
	s.queryResult(w, r, merged)
}
