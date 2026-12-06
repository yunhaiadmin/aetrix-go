package readapi

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

// 本文件是第 5 步 S2（未迁只读面）与第 2 步只读面共用同一份基础
// 实现的导出桥（续 bridge.go）：条目取数、可见性、相似查询、去重、
// 版本组装、分面聚合的口径都只有 readapi 这一套实现，
// internal/proto 经下列方法复用，不另立第二套。桥只做转发与
// 组装，不改变 readapi 自身任何行为（唯一例外：handleFilters
// 改为经 FiltersPayload 组装，组装逻辑逐字搬移、行为不变）。

// IdentityClauseSQL 是 identity_gate.identity_clause 的物化列
// 口径（包内 identityClauseSQL 同一常量），供 proto 侧拼 SQL。
const IdentityClauseSQL = identityClauseSQL

// ItemCols 是条目全列（包内 itemCols 同一常量），供 proto 侧
// 以 QueryItems 取条目行时拼 SELECT。
const ItemCols = itemCols

// GateShelfOn 返回身份门总开关（进程级 env 口径）。
func (s *Server) GateShelfOn() bool { return s.gateShelf }

// Phase3On 返回身份门三期组合判定（总门 && 三期）。
func (s *Server) Phase3On() bool { return s.phase3On() }

// SoftDeleteOn 返回软删钩子开关（MEDIA_SOFT_DELETE）。
func (s *Server) SoftDeleteOn() bool { return s.softDelete }

// QueryItems 以 itemCols 形状的 SELECT 取条目行（SQL 由调用方
// 给全，扫描口径与包内一致）。
func (s *Server) QueryItems(ctx context.Context, sql string, args ...any) ([]*Item, error) {
	return s.store.queryItems(ctx, sql, args...)
}

// ItemByID 按行 id 取条目（不过滤软删，与 store.itemByID 一致）。
func (s *Server) ItemByID(ctx context.Context, id int64) (*Item, error) {
	return s.store.itemByID(ctx, id)
}

// RelationByID 按行 id 取关系行（季/剧/主记录）：软删开启时滤
// deleted_at，与 Python ORM 关系加载经软删钩子的口径一致。
func (s *Server) RelationByID(ctx context.Context, id int64) (*Item, error) {
	sql := `SELECT ` + itemCols + ` FROM emby_items WHERE id = $1`
	if s.softDelete {
		sql += ` AND deleted_at IS NULL`
	}
	return s.store.queryItem(ctx, sql, id)
}

// RequireVisibleItem 对齐 api._require_visible_item：按 guid 取
// 条目（软删口径同 ORM 钩子）+ 媒体库可见范围校验。成功返回
// (item, 0, "")；失败返回 (nil, 状态码, detail)：404
// "Item not found" / 403 "Library not accessible"。
func (s *Server) RequireVisibleItem(ctx context.Context, user *User, guid string) (*Item, int, string) {
	it, err := s.store.itemByGUID(ctx, guid, true)
	if err != nil {
		return nil, http.StatusInternalServerError, "Internal Server Error"
	}
	if it == nil {
		return nil, http.StatusNotFound, "Item not found"
	}
	if !itemVisible(s.effectiveIDsSafe(ctx, user), it) {
		return nil, http.StatusForbidden, "Library not accessible"
	}
	return it, 0, ""
}

// ScopeIDs 是 effectiveIDsSafe 的导出形：nil = 不过滤（绝大多数
// 部署）；非 nil 为可见库 id 集（可能为空集 = 全部不可见）。
func (s *Server) ScopeIDs(ctx context.Context, user *User) map[int64]bool {
	ids := s.effectiveIDsSafe(ctx, user)
	if ids == nil {
		return nil
	}
	return map[int64]bool(ids)
}

// QueryResult 对齐 api._query_result：prefetch 后逐条列表 DTO，
// 信封 {Items, TotalRecordCount=len, StartIndex:0}。
func (s *Server) QueryResult(ctx context.Context, r *http.Request, user *User, items []*Item) (M, error) {
	dc := s.newDtoCtx(ctx, user)
	_ = dc.prefetch(items)
	base := s.clientBaseURL(r)
	out := make([]any, 0, len(items))
	for _, it := range items {
		out = append(out, dc.itemDTO(it, base, false, "", ""))
	}
	return M{"Items": out, "TotalRecordCount": len(items), "StartIndex": 0}, nil
}

// Deduplicate 对齐 dedup.deduplicate_items(rows,
// resolve_library_switches(db, rows 的库))：物理副本已由调用方
// 的 SQL 排除，这里只做同键选主（含每库 merge_same 展示开关与
// 身份门三期选主口径）。
func (s *Server) Deduplicate(ctx context.Context, items []*Item) []*Item {
	dc := s.newDtoCtx(ctx, nil)
	var ids []int64
	for _, it := range items {
		if it.LibraryID != nil {
			ids = append(ids, *it.LibraryID)
		}
	}
	return deduplicateItems(items, dc.librarySwitches(ids), s.phase3On())
}

// SimilarCandidates 对齐 compat.similar_items 的查询段：同类型、
// 非自身、未隐藏、非物理副本；流派条件在 facets 就绪时走关联表
// 候选集（candidate_condition），未就绪走 genres 文本列 ILIKE
// 回退（ensure_ready 的回填写副作用不复刻，与第 2 步既定口径
// 一致，结果等价）；身份门开时叠加 identity_clause；再叠用户
// 库范围；按 coalesce(community_rating,0) 降序取 limit。
func (s *Server) SimilarCandidates(ctx context.Context, user *User, src *Item, limit int) ([]*Item, error) {
	var genres []string
	for _, g := range strings.Split(strVal(src.Genres), ",") {
		if g != "" {
			genres = append(genres, g)
		}
	}
	b := &argBuilder{}
	where := "item_type = " + b.ph(src.ItemType) +
		" AND id <> " + b.ph(src.ID) +
		" AND is_hidden = false AND merged_into_id IS NULL"
	if s.softDelete {
		where += " AND deleted_at IS NULL"
	}
	if s.facetsReady(ctx) {
		// 别名必须给外层表名：facetCondition 以 alias.id 拼相关
		// 条件，传空时子查询里未限定的 id 会被内层 facets 表
		// 自身的 id 列抢绑（EXISTS 恒假）。items.go 的调用传
		// "i" 是因其外层查询有别名 i；本查询无别名，用表名。
		if frag, present := s.facetCondition(ctx, "genre", genres, "emby_items", b); present {
			where += " AND " + frag
		}
	} else if len(genres) > 0 {
		ors := make([]string, 0, len(genres))
		for _, g := range genres {
			ors = append(ors, "genres ILIKE "+b.ph("%"+g+"%"))
		}
		where += " AND (" + strings.Join(ors, " OR ") + ")"
	}
	if s.gateShelf {
		where += " AND " + identityClauseSQL
	}
	if sf := scopeFilterSQL(s.effectiveIDsSafe(ctx, user), "", b); sf != "" {
		where += " AND " + sf
	}
	return s.store.queryItems(ctx,
		`SELECT `+itemCols+` FROM emby_items WHERE `+where+
			` ORDER BY coalesce(community_rating, 0) DESC LIMIT `+strconv.Itoa(limit),
		b.args...)
}

// AlternateVersions 对齐 merge_versions_worker.
// get_alternate_versions：主记录 + merged_into_id 传递闭包
// （BFS、深度上限 32、防环），再按每库展示开关过滤（同库看
// merge_same、跨库两边 enable_merge 都开才并）。
func (s *Server) AlternateVersions(ctx context.Context, primaryID int64) []*Item {
	dc := s.newDtoCtx(ctx, nil)
	return dc.alternateVersions(primaryID)
}

// SortVersionsByBitrate 对齐 api._sort_versions_by_bitrate：
// 有效码率（探测值优先、缺失按 size×8÷时长推导）降序，无码率
// 垫底，同码率保持输入次序（稳定排序）。
func (s *Server) SortVersionsByBitrate(items []*Item) []*Item {
	return sortVersionsByBitrate(items)
}

// VersionLabel 对齐 api._version_label。
func (s *Server) VersionLabel(it *Item) string { return versionLabel(it) }

// LibraryMergeSame 对齐 dedup.resolve_library_switches 对单库的
// merge_same 解析（库行缺失/库 id 为空按缺省 (true, false)）。
func (s *Server) LibraryMergeSame(ctx context.Context, libraryID *int64) bool {
	if libraryID == nil {
		return true
	}
	dc := s.newDtoCtx(ctx, nil)
	return dc.switchOf(dc.librarySwitches([]int64{*libraryID}), libraryID).mergeSame
}

// FacetsReady 对齐 facets.ready（水位口径，只读不回填）。
func (s *Server) FacetsReady(ctx context.Context) bool { return s.facetsReady(ctx) }

// facetKindOf 把命名项 kind（Genre/Studio）映射到 facet 关联
// 表 kind；其余 kind 无派生封面。
func facetKindOf(kind string) (string, bool) {
	switch kind {
	case "Genre":
		return "genre", true
	case "Studio":
		return "studio", true
	default:
		return "", false
	}
}

// FacetCoverTag 返回合成 facet 项（Genre/Studio）的派生封面
// ImageTag（只借有海报的成员条目，口径见 facetcover.go）；
// 无可用封面时 ok=false，命名项维持空 ImageTags。与 Python
// _named_items 的有意偏差：Python 恒发空 ImageTags，facet 项
// 在客户端首页拼贴翻车（2026-12-02 实证）后 Go 侧先行补派生
// 封面，Python 冻结期不跟。
func (s *Server) FacetCoverTag(ctx context.Context, kind, name string) (string, bool) {
	fk, ok := facetKindOf(kind)
	if !ok {
		return "", false
	}
	cover := s.facetCoverFor(ctx, fk, name)
	if cover.primaryID == 0 || cover.tag == "" {
		return "", false
	}
	return cover.tag, true
}

// FacetCoverBackdropTag 返回派生封面的 Backdrop ImageTag
// （借有横图的成员条目，挑选与图片端点 facetCoverItem 对
// Backdrop 的出图同源）；无可用横图时 ok=false，命名项维持
// 空 BackdropImageTags。2026-12-07 治本补：此前命名项从不
// 宣告 Backdrop，宽卡客户端拿不到服务端宽图、只能拿分区
// 条目自行拼贴（派拉蒙池多为花絮条目，拼出大半灰格）。
func (s *Server) FacetCoverBackdropTag(ctx context.Context, kind, name string) (string, bool) {
	fk, ok := facetKindOf(kind)
	if !ok {
		return "", false
	}
	cover := s.facetCoverFor(ctx, fk, name)
	if cover.backdropID == 0 || cover.backdropTag == "" {
		return "", false
	}
	return cover.backdropTag, true
}

// KindValues 对齐 facets.kind_values（visible=false）/
// kind_values_visible（visible=true）：关联表 distinct 值
// （DB 返回序、只滤空串），调用方按需排序。
func (s *Server) KindValues(ctx context.Context, kind string, visible bool) []string {
	if visible {
		return s.kindValuesVisible(ctx, kind)
	}
	return s.kindValues(ctx, kind)
}

// ServeViews 直接委托 handleViews：compat 的
// Library/MediaFolders 与 UserViews 两个别名在 Python 侧就是
// user_views("me", user, db) 本人视图，与第 2 步 Views 同一
// 实现，这里整表复用（含其进程内缓存与投影读口径）。
func (s *Server) ServeViews(w http.ResponseWriter, r *http.Request) {
	s.handleViews(w, r, nil)
}

// FiltersPayload 对齐 api._filters_payload 的组装段（原
// handleFilters 本体逐字搬移）：Genres/Tags 在 facets 就绪时走
// kind_values_visible（身份门口径），未就绪走文本列回退；
// OfficialRatings/Years 走单值列 DISTINCT（is_hidden=false、
// 非空、身份门开时叠加 identity_clause）。Python 的进程级
// 缓存（EMBY_FILTERS_CACHE_TTL 默认 300 秒）不在本方法内，
// 由调用方按同一 TTL 口径决定是否缓存（见 proto S2 §8 评估）。
func (s *Server) FiltersPayload(ctx context.Context) (M, error) {
	var genres, tags []string
	if s.facetsReady(ctx) {
		genres = s.kindValuesVisible(ctx, "genre")
		tags = s.kindValuesVisible(ctx, "tag")
	} else {
		where := "is_hidden = false"
		if s.softDelete {
			where += " AND deleted_at IS NULL"
		}
		if s.gateShelf {
			where += " AND " + identityClauseSQL
		}
		rows, err := s.store.pool.Query(ctx,
			`SELECT genres, tags FROM emby_items WHERE `+where)
		if err != nil {
			return nil, err
		}
		gset, tset := map[string]bool{}, map[string]bool{}
		for rows.Next() {
			var g, t *string
			if err := rows.Scan(&g, &t); err != nil {
				rows.Close()
				return nil, err
			}
			for _, v := range strings.Split(strVal(g), ",") {
				if v != "" {
					gset[v] = true
				}
			}
			for _, v := range strings.Split(strVal(t), ",") {
				if v != "" {
					tset[v] = true
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for v := range gset {
			genres = append(genres, v)
		}
		for v := range tset {
			tags = append(tags, v)
		}
	}
	distinct := func(col string) ([]string, error) {
		where := "is_hidden = false AND " + col + " IS NOT NULL"
		if s.softDelete {
			where += " AND deleted_at IS NULL"
		}
		if s.gateShelf {
			where += " AND " + identityClauseSQL
		}
		rows, err := s.store.pool.Query(ctx,
			`SELECT DISTINCT `+col+` FROM emby_items WHERE `+where)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				return nil, err
			}
			if v != "" {
				out = append(out, v)
			}
		}
		return out, rows.Err()
	}
	ratings, err := distinct("official_rating")
	if err != nil {
		return nil, err
	}
	yearRows, err := func() ([]int64, error) {
		where := "is_hidden = false AND production_year IS NOT NULL"
		if s.softDelete {
			where += " AND deleted_at IS NULL"
		}
		if s.gateShelf {
			where += " AND " + identityClauseSQL
		}
		rows, err := s.store.pool.Query(ctx,
			`SELECT DISTINCT production_year FROM emby_items WHERE `+where)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var v int64
			if err := rows.Scan(&v); err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, rows.Err()
	}()
	if err != nil {
		return nil, err
	}
	sortStrings(genres)
	sortStrings(tags)
	sortStrings(ratings)
	sort.Slice(yearRows, func(i, j int) bool { return yearRows[i] > yearRows[j] })
	years := make([]any, 0, len(yearRows))
	for _, y := range yearRows {
		years = append(years, y)
	}
	return M{
		"Genres":          strListAny(genres),
		"Tags":            strListAny(tags),
		"OfficialRatings": strListAny(ratings),
		"Years":           years,
	}, nil
}
