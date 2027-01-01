package readapi

import (
	"context"
	"sort"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

// 本文件是 search_api.py 两个搜索出口（/Search/Hints 与
// /UnifiedSearch）的候选管线导出桥：预筛子句、粗排、精排与
// /Items?SearchTerm= 是同一套搜索语义（searchVariants /
// coarseOrderSQL / rankItems / deduplicateSearchItems 都只有本包
// 这一份实现），proto 侧只做参数口径与 DTO 成形，不另立第二套。
//
// 与 _query_items 搜索分支的差异逐项对齐 search_api.py 本体：
//   - 不挂身份门（identityClauseSQL）：搜索建议/统一搜索是独立
//     出口，Python 侧同样不挂（案 A 搜索宽口径）；
//   - 字元预筛（searchTSQuery，2026-12-11 工程攻坚批 6c）：
//     与 /Items 搜索分支同口径挂 gram tsvector 预筛——候选
//     超集收窄、原 ILIKE 原样保留作 recheck，结果集与排序
//     不变。生产实测 2 字词 COUNT 644ms → 4.7ms、1 字词
//     546ms → 34ms（pg_trgm 对 <3 字符提不出 trigram，
//     无预筛必然全表 ILIKE）。函数缺失/纯符号词时
//     searchTSQuery 返回 ok=false，回落原 ILIKE 扫描。
//   - 可见范围按 library_scope.scope_query 的 SQL 形：
//     library_id IS NULL 一并放行（scopeFilterSQL 的 = ANY 形是
//     /Items 面的既有口径，本桥按 search_api 的出处逐字对齐）；
//   - 类型限制只来自 IncludeItemTypes 参数（/Items 搜索分支的
//     movie/series 默认收窄不适用于这两个出口）。

// searchSurfaceCandidateLimit 对齐 search.CANDIDATE_LIMIT。
const searchSurfaceCandidateLimit = 500

// normalizeSearchTypes 对齐 search_api 两端点的 IncludeItemTypes
// 口径：逗号拆分 → strip → lower → 丢空 → type_map 映射
// （movie/series/episode/season 恒等，其余原样透传小写形）。
func normalizeSearchTypes(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		t := strings.ToLower(strings.TrimSpace(part))
		if t == "" {
			continue
		}
		out = append(out, t)
	}
	return out
}

// SearchSurface 跑 search_api 的候选管线：同一 WHERE 先（可选）
// COUNT 总数，再粗排截断 CANDIDATE_LIMIT、精排（空词不精排，
// 与 Python `rank_items(...) if term else rows` 一致），返回
// 精排后的候选序。折叠（Hints 的 deduplicate_search_items）与
// 总数调整由调用方经 DeduplicateSearchItems 完成——调整量需要
// 折叠前后的长度差，只有调用方同时握有两边。
//
// includeRaw 是 IncludeItemTypes 的原始查询参数值。
// term 须为调用方已 strip 的词（空串 = 无词形态）。
func (s *Server) SearchSurface(ctx context.Context, user *User, term string, includeRaw string, wantTotal bool) (int64, []*Item, error) {
	b := &argBuilder{}
	conds := []string{
		"i.is_hidden = false",
		"i.deleted_at IS NULL",
		// 未播出集占位行只进日历（2026-12-09 日历 W5），搜索排除。
		"i.is_announced IS NOT TRUE",
		// 单集多版本只留未合并行（与 get_episodes 同口径；
		// 其余类型的合并副本由折叠层剔除，与 Python 一致）。
		"(i.item_type <> 'episode' OR i.merged_into_id IS NULL)",
	}
	if allowed := s.effectiveIDsSafe(ctx, user); allowed != nil {
		if len(allowed) == 0 {
			conds = append(conds, "FALSE")
		} else {
			ids := make([]int64, 0, len(allowed))
			for id := range allowed {
				ids = append(ids, id)
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			conds = append(conds, "(i.library_id IS NULL OR i.library_id = ANY("+b.ph(ids)+"))")
		}
	}
	if term != "" {
		variants := s.searchVariants(term)
		var ors []string
		for _, v := range variants {
			// 用户词按字面量匹配：%/_ 转义（与 /Items 搜索
			// 分支、TG 内联搜索同口径，dbx.EscapeLike 唯一实现）。
			like := dbx.LikeContains(v)
			for _, col := range []string{"name", "original_title", "sort_name", "aliases", "pinyin_full", "pinyin_initials", "pinyin_initials_variants"} {
				ors = append(ors, "i."+col+" ILIKE "+b.ph(like)+` ESCAPE '\'`)
			}
		}
		if len(ors) > 0 {
			conds = append(conds, "("+strings.Join(ors, " OR ")+")")
		}
		if sq, ok := s.searchTSQueryIfNeeded(ctx, variants); ok {
			conds = append(conds, "aetrix_item_search_vec(i.name, i.original_title, i.sort_name, i.aliases, i.pinyin_full, i.pinyin_initials) @@ CAST("+b.ph(sq)+" AS tsquery)")
		}
	}
	if types := normalizeSearchTypes(includeRaw); len(types) > 0 {
		conds = append(conds, "i.item_type = ANY("+b.ph(types)+")")
	}
	from := " FROM emby_items i WHERE " + strings.Join(conds, " AND ")

	var total int64
	if wantTotal {
		if err := s.store.pool.QueryRow(ctx, "SELECT COUNT(*)"+from, b.args...).Scan(&total); err != nil {
			return 0, nil, err
		}
	}
	cands, err := s.store.queryItems(ctx,
		"SELECT "+itemColsAliased("i")+from+" ORDER BY "+s.coarseOrderSQL(term, b)+
			" LIMIT "+strconv.Itoa(searchSurfaceCandidateLimit), b.args...)
	if err != nil {
		return 0, nil, err
	}
	ranked := cands
	if term != "" {
		ranked = s.rankItems(cands, term)
	}
	return total, ranked, nil
}

// DeduplicateSearchItems 对齐 dedup.deduplicate_search_items
// （搜索面代表折叠，分组键不含库），供 Hints 出口复用同一实现。
func (s *Server) DeduplicateSearchItems(items []*Item) []*Item {
	return deduplicateSearchItems(items, s.phase3On())
}
