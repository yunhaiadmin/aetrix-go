package readapi

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// 本文件是投影程序 C1 的影子对拍（只观测、不切读路径）：
// 普通分支命中 C 家族形态（纯 C / 带 provider 过滤 / 带用户态
// 过滤）时，异步按投影表
// emby_movie_series_sort_projection 复算一遍代表 id 全序列，
// 纯 C 真实流量不发（2026-12-19 生产实证 pure 样本为 0），
// 另有搭便车的限频定向合成采样补 pure 全序列对拍
// （见 maybeSyntheticPureShadow），
// 与 live 序列逐字比对，只记结构化日志（"items projection
// shadow"），响应恒为 live 结果。C2 读路径切换以对拍数据
// 为据，判据（2026-12-22 用户亲批）：累计 ≥1000 条、跨度
// ≥24 小时、true_diff=0、滞后类（same_key_flip/lag_new/
// lag_gone）合计占比 ≤1%（分类见 msShadowResult.DiffClass）。
//
// 投影存全部成员行（见 itemproj/movieseries.go）：近 C 变体
// 先过滤后去重，复算 SQL 与 live 同序——先按形态过滤成员行
// （货架门/provider/用户态），再按 dedup_key 以选主三标记
// 选主，最后 sort_name ASC, item_id ASC（NULL sort_name 按
// PG 缺省 NULLS LAST，与 live 逐字一致）。
//
// 门控与未来 C2 读法同口径（任一不过记 gate 原因、不比对）：
// 白名单覆盖状态表全部库、状态新鲜（projMaxStaleSec 内）、
// 逐库计数对齐且投影无状态表外的库、merge_same 构建模式与
// 库表当前值一致（开关拨动后下一轮重建前回落）、库外无活
// movie/series 候选（library_id 为空或落在状态表外——live
// 全库形态含禁用库条目，投影只含启用非虚拟库）。货架门模式
// 不设门：
// has_identity 随行落库，复算按请求当刻的有效模式过滤
// （provider 等值过滤关门，与 live 同口径）。

// msShadowShape 是 C 家族形态判定的输入（已解析的请求维度，
// 与 itemsShapeInput 同源字段）。
type msShadowShape struct {
	hasParent     bool
	explicitTypes bool
	mappedTypes   []string
	recursive     bool
	sortBy        []string
	desc          bool
	search        string
	hasIDs        bool
	facet         bool
	exclude       bool
	scoped        bool
	dynamic       bool
	provider      bool // 可映射 provider 等值过滤或 HasAnyProviderId=true
	userFilter    bool // 任一 Filters/Is* 用户态过滤在位
}

// msShadowVariant 判定请求是否属 C 家族并给出变体名：
// 类型集恰为 {movie,series}（显式拼写顺序不限，或无
// Recursive 无显式类型的缺省拼写）、单键 SortName 升序、
// 无 ParentId/搜索/Id 集/facet/排除类型/动态库、不限范围；
// provider 与用户态过滤可有可无（两者都在时变体名为
// provider+userfilter，复算口径同样覆盖）。
func msShadowVariant(in msShadowShape) (string, bool) {
	if in.hasParent || in.desc || in.search != "" || in.hasIDs ||
		in.facet || in.exclude || in.scoped || in.dynamic {
		return "", false
	}
	if len(in.sortBy) != 1 || strings.TrimSpace(in.sortBy[0]) != "SortName" {
		return "", false
	}
	if in.explicitTypes {
		set := map[string]bool{}
		for _, t := range in.mappedTypes {
			set[strings.ToLower(strings.TrimSpace(t))] = true
		}
		if len(set) != 2 || !set["movie"] || !set["series"] {
			return "", false
		}
	} else if in.recursive {
		return "", false
	}
	switch {
	case in.provider && in.userFilter:
		return "provider+userfilter", true
	case in.provider:
		return "provider", true
	case in.userFilter:
		return "userfilter", true
	default:
		return "pure", true
	}
}

// providerCond 是一条可映射的 AnyProviderIdEquals 过滤
// （col 只取 tmdb_id/imdb_id/tvdb_id 三列之一）。
type providerCond struct {
	col string
	val string
}

// msShadowParams 是一次对拍的全部输入。shelfEffective 是请求
// 当刻货架门是否实际生效（gateShelf 且无 provider 等值
// 过滤，与 queryItems 的 identity 子句挂载条件逐字一致）。
type msShadowParams struct {
	variant        string
	userID         int64
	filters        map[string]bool
	prov           []providerCond
	hasAnyProvider bool
	shelfEffective bool
	liveIDs        []int64
}

// msShadowResult 是一次对拍结论。Gate 非空表示门控未过、未
// 比对（原因见文件头）；Gate 为空时 Match 是序列逐字比对
// 结果，FirstDiff 是首个差异下标（-1 = 无差异），LiveID/
// ProjID 是该下标两侧的 id（越界侧为 0）。
type msShadowResult struct {
	Gate      string
	Match     bool
	LiveN     int
	ProjN     int
	FirstDiff int
	LiveID    int64
	ProjID    int64
	// DiffClass 是 match=false 时的差异分类（2026-12-22
	// 用户亲批口径）：滞后自愈类三型——same_key_flip =
	// 条数相同且每个差异位两侧都是同一 dedup_key 的不同
	// 代表（选主标记翻转）；lag_new = live 多出的条目资格
	// 生效晚于投影构建（新绑定上架、下一轮重建收进）；
	// lag_gone = 投影多出的条目删除/解绑晚于投影构建。
	// 三型合计设容忍占比。true_diff = 其余一切（缺片/多片/
	// 顺序错/异组/键缺失/证据不足/跨重建仍差异，零容忍）。
	// Match 或 Gate 非空时为空。
	DiffClass string
	// ProjComputedAt 是投影状态表最晚一库的构建时刻
	// （naive 墙钟，与库内 timestamp 同口径）；Gate 非空
	// 且未读到状态表时为零值。滞后判定以它为界：资格/
	// 删除时刻严格晚于它才算滞后。
	ProjComputedAt time.Time
	// DiffLiveIDs/DiffProjIDs 是差集前 8 条 id（live 独有 /
	// 投影独有；无差集但位置差异时为差异位两侧 id），
	// 只在 match=false 时填，供离线定位。
	DiffLiveIDs []int64
	DiffProjIDs []int64
	Ms          int64
}

// shadowLagEvidence 是单条差集 id 的滞后证据判定（纯函数，
// 时刻为 unix 秒、0 = 无证据）：eligible 是条目当刻是否仍具
// 货架资格，eligAt 是资格相关时刻（last_scraped_at 与
// date_modified 取晚者），deletedAt 是软删时刻，projWinner
// 是投影快照里该行已是货架赢家（has_identity 且 is_winner），
// computedAt 是投影构建时刻。保守口径：时刻必须严格晚于
// 构建才算滞后——等于/早于说明跨重建差异仍在，是真差异；
// 投影已是赢家却在复算序列缺席是查询侧问题，不洗滞后。
func shadowLagEvidence(eligible bool, eligAt, deletedAt int64, projWinner bool, computedAt int64) (lagNew, lagGone bool) {
	if computedAt <= 0 {
		return false, false
	}
	if eligible {
		return eligAt > computedAt && !projWinner, false
	}
	goneAt := deletedAt
	if eligAt > goneAt {
		goneAt = eligAt
	}
	return false, goneAt > computedAt
}

// classifyShadowDiff 给一条已确认的序列差异分类。keys 是
// 差异位两侧 id 的 dedup_key（查投影表成员行），lagNew/
// lagGone 是证据层（shadowLagEvidence）对差集 id 的判定。
// 保守口径：只有单一滞后形态且每条差异都有实证才归滞后
// 类——同组翻转须每个差异位实证同组，滞后新增/消失须差集
// 剔除后两序列逐字一致且差集每条有证据；混合形态、顺序
// 错、证据缺一条，一律 true_diff，不让滞后掩盖真差异。
func classifyShadowDiff(liveIDs, projIDs []int64, keys map[int64]string, lagNew, lagGone map[int64]bool) string {
	liveOnly, projOnly, ok := shadowSetDiff(liveIDs, projIDs)
	if !ok {
		return "true_diff"
	}
	if len(liveIDs) == len(projIDs) {
		// 等长先判同组代表翻转：每个差异位两侧实证同组。
		flip := true
		for i := range liveIDs {
			if liveIDs[i] == projIDs[i] {
				continue
			}
			lk, lok := keys[liveIDs[i]]
			pk, pok := keys[projIDs[i]]
			if !lok || !pok || lk == "" || lk != pk {
				flip = false
				break
			}
		}
		if flip {
			return "same_key_flip"
		}
	}
	switch {
	case len(projOnly) == 0:
		if !shadowSeqEqual(shadowWithout(liveIDs, liveOnly), projIDs) {
			return "true_diff"
		}
		for _, id := range liveOnly {
			if !lagNew[id] {
				return "true_diff"
			}
		}
		return "lag_new"
	case len(liveOnly) == 0:
		if !shadowSeqEqual(liveIDs, shadowWithout(projIDs, projOnly)) {
			return "true_diff"
		}
		for _, id := range projOnly {
			if !lagGone[id] {
				return "true_diff"
			}
		}
		return "lag_gone"
	default:
		return "true_diff"
	}
}

// shadowSetDiff 求两序列的差集（保序）。任一序列有重复 id
// 时 ok=false（代表序列本应无重复，重复即形态异常）。
func shadowSetDiff(liveIDs, projIDs []int64) (liveOnly, projOnly []int64, ok bool) {
	liveSet := make(map[int64]bool, len(liveIDs))
	for _, id := range liveIDs {
		if liveSet[id] {
			return nil, nil, false
		}
		liveSet[id] = true
	}
	projSet := make(map[int64]bool, len(projIDs))
	for _, id := range projIDs {
		if projSet[id] {
			return nil, nil, false
		}
		projSet[id] = true
	}
	for _, id := range liveIDs {
		if !projSet[id] {
			liveOnly = append(liveOnly, id)
		}
	}
	for _, id := range projIDs {
		if !liveSet[id] {
			projOnly = append(projOnly, id)
		}
	}
	return liveOnly, projOnly, true
}

func shadowWithout(ids, drop []int64) []int64 {
	dropSet := make(map[int64]bool, len(drop))
	for _, id := range drop {
		dropSet[id] = true
	}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if !dropSet[id] {
			out = append(out, id)
		}
	}
	return out
}

func shadowSeqEqual(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// shadowDiffIDSample 取差集前 n 条 id 供日志定位；无差集
// （纯位置差异）时取差异位两侧 id。
func shadowDiffIDSample(liveIDs, projIDs []int64, n int) (liveSample, projSample []int64) {
	liveOnly, projOnly, ok := shadowSetDiff(liveIDs, projIDs)
	if ok && (len(liveOnly) > 0 || len(projOnly) > 0) {
		if len(liveOnly) > n {
			liveOnly = liveOnly[:n]
		}
		if len(projOnly) > n {
			projOnly = projOnly[:n]
		}
		return liveOnly, projOnly
	}
	m := len(liveIDs)
	if len(projIDs) < m {
		m = len(projIDs)
	}
	for i := 0; i < m && len(liveSample) < n; i++ {
		if liveIDs[i] != projIDs[i] {
			liveSample = append(liveSample, liveIDs[i])
			projSample = append(projSample, projIDs[i])
		}
	}
	return liveSample, projSample
}

// shadowMovieSeries 同步跑一次对拍（门控＋复算＋比对）。
// 任何错误都收敛为 Gate 原因，不抛给调用方。
func (s *Server) shadowMovieSeries(ctx context.Context, p msShadowParams) msShadowResult {
	t0 := time.Now()
	res := msShadowResult{LiveN: len(p.liveIDs), FirstDiff: -1}
	defer func() { res.Ms = time.Since(t0).Milliseconds() }()

	if len(s.projLibs) == 0 {
		res.Gate = "whitelist"
		return res
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT library_id, computed_at, row_count, merge_same
		 FROM emby_movie_series_projection_state`)
	if err != nil {
		res.Gate = "state_read"
		return res
	}
	type stateRow struct {
		computedAt time.Time
		rowCount   int64
		mergeSame  bool
	}
	states := map[int64]stateRow{}
	for rows.Next() {
		var libID int64
		var st stateRow
		if err := rows.Scan(&libID, &st.computedAt, &st.rowCount, &st.mergeSame); err != nil {
			rows.Close()
			res.Gate = "state_read"
			return res
		}
		states[libID] = st
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		res.Gate = "state_read"
		return res
	}
	if len(states) == 0 {
		res.Gate = "state_empty"
		return res
	}
	maxStale := s.projMaxStaleSec
	if maxStale <= 0 {
		maxStale = 900
	}
	counts := map[int64]int64{}
	crows, err := s.store.pool.Query(ctx,
		`SELECT library_id, count(*) FROM emby_movie_series_sort_projection GROUP BY library_id`)
	if err != nil {
		res.Gate = "count_read"
		return res
	}
	for crows.Next() {
		var libID, n int64
		if err := crows.Scan(&libID, &n); err != nil {
			crows.Close()
			res.Gate = "count_read"
			return res
		}
		counts[libID] = n
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		res.Gate = "count_read"
		return res
	}
	for libID, st := range states {
		if st.computedAt.After(res.ProjComputedAt) {
			res.ProjComputedAt = st.computedAt
		}
		if !s.projLibs[libID] {
			res.Gate = "whitelist"
			return res
		}
		if nowWall().Sub(st.computedAt) > time.Duration(maxStale)*time.Second {
			res.Gate = "stale"
			return res
		}
		if counts[libID] != st.rowCount {
			res.Gate = "count_mismatch"
			return res
		}
	}
	for libID := range counts {
		if _, ok := states[libID]; !ok {
			res.Gate = "count_mismatch"
			return res
		}
	}
	// merge_same 构建模式门：开关拨动后、工人下一轮重建前，
	// 投影里的去重键还是旧模式的，记 merge_same_changed。
	{
		libIDs := make([]int64, 0, len(states))
		for libID := range states {
			libIDs = append(libIDs, libID)
		}
		lrows, err := s.store.pool.Query(ctx,
			`SELECT id, merge_same FROM emby_libraries WHERE id = ANY($1)`, libIDs)
		if err != nil {
			res.Gate = "state_read"
			return res
		}
		seen := map[int64]bool{}
		for lrows.Next() {
			var libID int64
			var mergeSame *bool
			if err := lrows.Scan(&libID, &mergeSame); err != nil {
				lrows.Close()
				res.Gate = "state_read"
				return res
			}
			seen[libID] = true
			// merge_same 空按开（与工人/readapi 同口径）。
			if (mergeSame == nil || *mergeSame) != states[libID].mergeSame {
				lrows.Close()
				res.Gate = "merge_same_changed"
				return res
			}
		}
		lrows.Close()
		if err := lrows.Err(); err != nil {
			res.Gate = "state_read"
			return res
		}
		if len(seen) != len(states) {
			res.Gate = "merge_same_changed"
			return res
		}
	}
	// 库外活候选探针：与 live 候选口径一致（未隐藏/未软删/
	// 非占位/未合并；货架门按请求有效模式）。命中即投影
	// 覆盖不全，记 outside、不比对（C2 同样回落 live）。
	var outside bool
	if err := s.store.pool.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM emby_items i
		   WHERE (i.library_id IS NULL
		          OR i.library_id NOT IN (SELECT library_id FROM emby_movie_series_projection_state))
		     AND i.item_type IN ('movie','series')
		     AND i.merged_into_id IS NULL AND i.is_hidden = false
		     AND i.is_announced IS NOT TRUE
		     AND i.deleted_at IS NULL AND ($1 OR i.has_identity IS TRUE)
		 )`, !p.shelfEffective).Scan(&outside); err != nil {
		res.Gate = "outside_read"
		return res
	}
	if outside {
		res.Gate = "outside"
		return res
	}

	projIDs, err := s.movieSeriesProjectionIDs(ctx, p)
	if err != nil {
		res.Gate = "query_error"
		return res
	}
	res.ProjN = len(projIDs)
	res.Match = true
	n := len(p.liveIDs)
	if len(projIDs) < n {
		n = len(projIDs)
	}
	for i := 0; i < n; i++ {
		if p.liveIDs[i] != projIDs[i] {
			res.Match = false
			res.FirstDiff = i
			res.LiveID = p.liveIDs[i]
			res.ProjID = projIDs[i]
			break
		}
	}
	if res.Match && len(p.liveIDs) != len(projIDs) {
		res.Match = false
		res.FirstDiff = n
		if n < len(p.liveIDs) {
			res.LiveID = p.liveIDs[n]
		}
		if n < len(projIDs) {
			res.ProjID = projIDs[n]
		}
	}
	if !res.Match {
		res.DiffLiveIDs, res.DiffProjIDs = shadowDiffIDSample(p.liveIDs, projIDs, 8)
		res.DiffClass = s.shadowDiffClass(ctx, p, projIDs, res.ProjComputedAt)
	}
	return res
}

// shadowDiffClass 只在已差异时查分类证据（投影成员行键与
// 赢家标记、差集条目的资格/删除时刻），正常路径零开销。
// 差异规模过大（差集+差异位 >512）直接 true_diff（大面积
// 错位不可能是快照滞后，也免得病态样本撑大查询）；任一
// 证据查询失败保守记 true_diff。时刻列均为 naive 墙钟，
// pgx 解码为 UTC 位置、墙钟数字不变，直接取 Unix 秒比对
// 与 nowWall 同口径。
func (s *Server) shadowDiffClass(ctx context.Context, p msShadowParams, projIDs []int64, computedAt time.Time) string {
	liveIDs := p.liveIDs
	liveOnly, projOnly, ok := shadowSetDiff(liveIDs, projIDs)
	if !ok {
		return "true_diff"
	}
	var diffIDs []int64
	if len(liveOnly) == 0 && len(projOnly) == 0 {
		for i := range liveIDs {
			if liveIDs[i] != projIDs[i] {
				diffIDs = append(diffIDs, liveIDs[i], projIDs[i])
			}
		}
	} else {
		diffIDs = append(diffIDs, liveOnly...)
		diffIDs = append(diffIDs, projOnly...)
	}
	if len(diffIDs) > 1024 {
		return "true_diff"
	}
	keys := map[int64]string{}
	projWinner := map[int64]bool{}
	rows, err := s.store.pool.Query(ctx,
		`SELECT item_id, dedup_key, has_identity, is_winner
		 FROM emby_movie_series_sort_projection WHERE item_id = ANY($1)`, diffIDs)
	if err != nil {
		return "true_diff"
	}
	for rows.Next() {
		var id int64
		var key string
		var hasIdentity, isWinner bool
		if err := rows.Scan(&id, &key, &hasIdentity, &isWinner); err != nil {
			rows.Close()
			return "true_diff"
		}
		keys[id] = key
		projWinner[id] = hasIdentity && isWinner
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "true_diff"
	}
	lagNew := map[int64]bool{}
	lagGone := map[int64]bool{}
	if len(liveOnly)+len(projOnly) > 0 {
		// 差集条目当刻资格与时刻证据。条目行已不存在（硬删）
		// 无时刻可证，不入判定表，分类层保守归 true_diff。
		irows, err := s.store.pool.Query(ctx,
			`SELECT id, COALESCE(has_identity, false), is_hidden,
			        merged_into_id, deleted_at, last_scraped_at, date_modified
			 FROM emby_items WHERE id = ANY($1)`, diffIDs)
		if err != nil {
			return "true_diff"
		}
		for irows.Next() {
			var id int64
			var hasIdentity, isHidden bool
			var mergedInto *int64
			var deletedAt, lastScrapedAt, dateModified *time.Time
			if err := irows.Scan(&id, &hasIdentity, &isHidden,
				&mergedInto, &deletedAt, &lastScrapedAt, &dateModified); err != nil {
				irows.Close()
				return "true_diff"
			}
			eligible := deletedAt == nil && !isHidden && mergedInto == nil &&
				(hasIdentity || !p.shelfEffective)
			var eligAt, goneAt int64
			for _, ts := range []*time.Time{lastScrapedAt, dateModified} {
				if ts != nil && ts.Unix() > eligAt {
					eligAt = ts.Unix()
				}
			}
			if deletedAt != nil {
				goneAt = deletedAt.Unix()
			}
			newOK, goneOK := shadowLagEvidence(eligible, eligAt, goneAt,
				projWinner[id], computedAt.Unix())
			lagNew[id] = newOK
			lagGone[id] = goneOK
		}
		irows.Close()
		if err := irows.Err(); err != nil {
			return "true_diff"
		}
	}
	return classifyShadowDiff(liveIDs, projIDs, keys, lagNew, lagGone)
}

// movieSeriesProjectionIDs 按投影表复算 C 家族代表 id 全序列：
// 先过滤成员行、再按 dedup_key 选主、最后 SortName 序。
// 过滤口径与 queryItems 普通分支逐字一致。
func (s *Server) movieSeriesProjectionIDs(ctx context.Context, p msShadowParams) ([]int64, error) {
	b := &argBuilder{}
	var conds []string
	if p.shelfEffective {
		conds = append(conds, "p.has_identity IS TRUE")
	}
	if len(p.prov) > 0 {
		var ors []string
		for _, pc := range p.prov {
			ors = append(ors, "p."+pc.col+" = "+b.ph(pc.val))
		}
		conds = append(conds, "("+strings.Join(ors, " OR ")+")")
	}
	if p.hasAnyProvider {
		conds = append(conds, "(p.tmdb_id IS NOT NULL OR p.imdb_id IS NOT NULL OR p.tvdb_id IS NOT NULL)")
	}
	join := ""
	if p.filters["isfavorite"] || p.filters["isplayed"] ||
		p.filters["isunplayed"] || p.filters["isresumable"] {
		join = " LEFT JOIN emby_user_media_data u ON u.item_id = p.item_id AND u.user_id = " + b.ph(p.userID)
		if p.filters["isfavorite"] {
			conds = append(conds, "u.is_favorite = true")
		}
		if p.filters["isplayed"] {
			conds = append(conds, "u.played = true")
		}
		if p.filters["isunplayed"] {
			conds = append(conds, "(u.played = false OR u.played IS NULL)")
		}
		if p.filters["isresumable"] {
			conds = append(conds, "u.playback_position_ticks > 0")
		}
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	rows, err := s.store.pool.Query(ctx,
		`SELECT w.item_id FROM (
		   SELECT DISTINCT ON (p.dedup_key) p.item_id, p.sort_name
		   FROM emby_movie_series_sort_projection p`+join+where+`
		   ORDER BY p.dedup_key, p.has_poster DESC, p.has_tmdb DESC,
		            p.has_overview DESC, p.item_id ASC
		 ) w
		 ORDER BY w.sort_name ASC, w.item_id ASC`, b.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// maybeShadowMovieSeries 在普通分支命中 C 家族形态时异步
// 派发一次对拍：有界并发（信号量满即丢弃本采样，绝不给
// 主链路添堵）、脱离请求上下文（10 秒超时）、只记日志。
// liveIDs/filters 在此复制，调用方后续修改不影响对拍。
func (s *Server) maybeShadowMovieSeries(ctx context.Context, shape msShadowShape, p msShadowParams) {
	if len(s.projLibs) == 0 {
		return // 白名单清空即全关（含对拍），不记日志
	}
	variant, ok := msShadowVariant(shape)
	if !ok {
		return
	}
	p.variant = variant
	p.liveIDs = append([]int64(nil), p.liveIDs...)
	if p.filters != nil {
		f := make(map[string]bool, len(p.filters))
		for k, v := range p.filters {
			f[k] = v
		}
		p.filters = f
	}
	p.prov = append([]providerCond(nil), p.prov...)
	rid := httpx.RequestIDFromContext(ctx)
	select {
	case s.msShadowSem <- struct{}{}:
	default:
		return
	}
	safego.Go(s.log, "readapi-shadow-movie-series", func() {
		defer func() { <-s.msShadowSem }()
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		res := s.shadowMovieSeries(cctx, p)
		s.logShadowResult(cctx, rid, p.variant, res, false)
	})
	// pure 定向合成采样：真实流量无 pure 形态（见
	// maybeSyntheticPureShadow），搭本次 C 家族到达的便车
	// 限频补一条。pure 本身到达时已是真实样本，不合成。
	if variant != "pure" {
		s.maybeSyntheticPureShadow()
	}
}

// logShadowResult 记一条对拍结论日志并聚合落库。synthetic
// 标记定向合成样本（日志可分、聚合表同 variant 计数——
// 合成的是请求形态，live 与投影序列都是真实目录复算）。
func (s *Server) logShadowResult(ctx context.Context, rid, variant string, res msShadowResult, synthetic bool) {
	args := []any{
		"variant", variant,
		"match", res.Match,
		"gate", res.Gate,
		"live_n", res.LiveN,
		"proj_n", res.ProjN,
		"ms", res.Ms,
	}
	if synthetic {
		args = append(args, "synthetic", true)
	}
	if res.FirstDiff >= 0 {
		args = append(args,
			"first_diff", res.FirstDiff,
			"live_id", strconv.FormatInt(res.LiveID, 10),
			"proj_id", strconv.FormatInt(res.ProjID, 10))
	}
	if res.DiffClass != "" {
		args = append(args, "diff_class", res.DiffClass)
	}
	if !res.ProjComputedAt.IsZero() {
		args = append(args, "proj_computed_at",
			res.ProjComputedAt.Format("2006-01-02T15:04:05"))
	}
	if len(res.DiffLiveIDs) > 0 {
		args = append(args, "diff_live_ids", shadowJoinIDs(res.DiffLiveIDs))
	}
	if len(res.DiffProjIDs) > 0 {
		args = append(args, "diff_proj_ids", shadowJoinIDs(res.DiffProjIDs))
	}
	if rid != "" {
		args = append(args, "request_id", rid)
	}
	if res.Gate == "" && !res.Match {
		s.log.Warn("items projection shadow", args...)
	} else {
		s.log.Info("items projection shadow", args...)
	}
	s.recordShadowStats(ctx, variant, res)
}

func shadowJoinIDs(ids []int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

// msShadowPureInterval 是合成 pure 对拍的最小间隔。生产
// 实证（2026-12-19）：影子账本 440 条 pure=0、聚合表
// pure 无行、普通分支形态日志 pure=0——客户端浏览走
// ParentId 单库、首页行带用户态过滤、人物页带 provider
// 过滤，纯 C 形态（无 ParentId 的 movie+series SortName
// 全库列表）真实流量不发。C2 要翻的恰是 pure 读法，只靠
// 真实到达永远攒不到 pure 样本，且已有样本规模极小
// （provider live_n≤2、userfilter 198/199 为空），从未
// 比对过全序列。故定向合成：限频 5 分钟一条，单条成本
// 约一次 pure 普通分支重算（候选约 2.6 万窄行）＋投影
// 复算，异步有界信号量内跑，不给主链路添堵。
const msShadowPureInterval = 5 * time.Minute

// claimSyntheticPure 限频认领一次合成 pure 采样：间隔内
// 只许一条，并发到达只有一个认领成功。
func (s *Server) claimSyntheticPure(now time.Time) bool {
	for {
		next := s.msShadowPureNext.Load()
		if now.UnixNano() < next {
			return false
		}
		if s.msShadowPureNext.CompareAndSwap(next, now.Add(msShadowPureInterval).UnixNano()) {
			return true
		}
	}
}

// maybeSyntheticPureShadow 认领成功且信号量有空位时异步跑
// 一条合成 pure 对拍；信号量满即丢弃并把下次认领提前到
// 30 秒后重试（不占满整个间隔）。
func (s *Server) maybeSyntheticPureShadow() {
	if !s.claimSyntheticPure(time.Now()) {
		return
	}
	select {
	case s.msShadowSem <- struct{}{}:
	default:
		s.msShadowPureNext.Store(time.Now().Add(30 * time.Second).UnixNano())
		return
	}
	safego.Go(s.log, "readapi-shadow-synthetic-pure", func() {
		defer func() { <-s.msShadowSem }()
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := s.syntheticPureShadow(cctx)
		if err != nil {
			s.log.Warn("items projection shadow synthetic", "err", err.Error())
			return
		}
		s.logShadowResult(cctx, "", "pure", res, true)
	})
}

// syntheticPureShadow 同步跑一条合成 pure 对拍：live 序列
// 现场新鲜复算（绕去重缓存——缓存命中样本会因 live 滞后
// 记假差异，真实采样同理跳过命中），投影侧走同一
// shadowMovieSeries 门控与复算。
func (s *Server) syntheticPureShadow(ctx context.Context) (msShadowResult, error) {
	liveIDs, err := s.livePureMovieSeriesIDs(ctx)
	if err != nil {
		return msShadowResult{}, err
	}
	return s.shadowMovieSeries(ctx, msShadowParams{
		variant:        "pure",
		shelfEffective: s.gateShelf,
		liveIDs:        liveIDs,
	}), nil
}

// livePureMovieSeriesIDs 复算 pure 形态 live 代表 id 全序列，
// 条件与 queryItems 普通分支 pure 路径逐字一致：未隐藏/
// 未软删/非占位、merged 行不单独成卡、类型恰 movie+series、
// 货架门开时 identity 子句；排序 sort_name ASC, id ASC 后
// 同一 dedupPrimaryIDs 去重。口径漂移由
// TestSyntheticPureShadowEquivalence 与普通分支全序列钉死。
func (s *Server) livePureMovieSeriesIDs(ctx context.Context) ([]int64, error) {
	where := "i.is_hidden = false AND i.deleted_at IS NULL" +
		" AND i.is_announced IS NOT TRUE AND i.merged_into_id IS NULL" +
		" AND i.item_type IN ('movie','series')"
	if s.gateShelf {
		where += " AND " + identityClauseSQL
	}
	cands, err := s.store.queryCandRows(ctx,
		"SELECT "+candColsAliased("i")+" FROM emby_items i WHERE "+where+
			" ORDER BY i.sort_name ASC, i.id ASC")
	if err != nil {
		return nil, err
	}
	return s.dedupPrimaryIDs(ctx, cands)
}

// recordShadowStats 把对拍结论聚合落库（variant×gate×match
// 一行计数＋首末时刻＋最近一次规模/首差下标）。容器日志随
// 发版重建清空，C2 判据（24h＋≥1000 采样＋true_diff=0＋滞后类占比 ≤1%）不能只
// 靠日志攒——2026-12-15 查数时 step98→110 多次重建把 27
// 小时样本抹到只剩当前容器 15 分钟 10 条，故落库持久化。
// 失败只记日志，绝不影响主链路（本函数本就在异步 goroutine）。
func (s *Server) recordShadowStats(ctx context.Context, variant string, res msShadowResult) {
	if !s.msShadowStatsReady.Load() {
		if _, err := s.store.pool.Exec(ctx, msShadowStatsDDL); err != nil {
			s.log.Warn("items projection shadow stats ddl", "err", err.Error())
			return
		}
		s.msShadowStatsReady.Store(true)
	}
	_, err := s.store.pool.Exec(ctx,
		`INSERT INTO emby_ms_projection_shadow_stats
		   (variant, gate, match, samples, first_at, last_at,
		    last_live_n, last_proj_n, last_first_diff, last_live_id, last_proj_id)
		 VALUES ($1,$2,$3,1,now(),now(),$4,$5,$6,$7,$8)
		 ON CONFLICT (variant, gate, match) DO UPDATE SET
		   samples = emby_ms_projection_shadow_stats.samples + 1,
		   last_at = now(),
		   last_live_n = EXCLUDED.last_live_n,
		   last_proj_n = EXCLUDED.last_proj_n,
		   last_first_diff = EXCLUDED.last_first_diff,
		   last_live_id = EXCLUDED.last_live_id,
		   last_proj_id = EXCLUDED.last_proj_id`,
		variant, res.Gate, res.Match, res.LiveN, res.ProjN,
		res.FirstDiff, res.LiveID, res.ProjID)
	if err != nil {
		s.log.Warn("items projection shadow stats", "err", err.Error())
	}
}

const msShadowStatsDDL = `
CREATE TABLE IF NOT EXISTS emby_ms_projection_shadow_stats (
	variant text NOT NULL,
	gate text NOT NULL DEFAULT '',
	match boolean NOT NULL DEFAULT false,
	samples bigint NOT NULL DEFAULT 0,
	first_at timestamptz NOT NULL DEFAULT now(),
	last_at timestamptz NOT NULL DEFAULT now(),
	last_live_n bigint NOT NULL DEFAULT 0,
	last_proj_n bigint NOT NULL DEFAULT 0,
	last_first_diff bigint NOT NULL DEFAULT -1,
	last_live_id bigint NOT NULL DEFAULT 0,
	last_proj_id bigint NOT NULL DEFAULT 0,
	PRIMARY KEY (variant, gate, match)
)`
