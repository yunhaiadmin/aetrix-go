package readapi

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/yunhaiadmin/aetrix-go/internal/dedup"
)

// playedHeadHits 是 DatePlayed 头部快路径的接管计数（可观测性：快路径
// 是否真的在触发形态下接管，而非静默回落原分支）。
var playedHeadHits atomic.Int64

// playedHeadMisses 是门控命中（形态可接管）但快路径仍回落原分支的次数；
// 与 playedHeadHits 一起构成命中率 hits/(hits+misses)。
var playedHeadMisses atomic.Int64

// playedHeadHitsForTests 供测试读接管计数；resetPlayedHeadHitsForTests
// 供测试清零（与 httpx.resetTimingForTests 同口径的测试钩子）。
func playedHeadHitsForTests() int64   { return playedHeadHits.Load() }
func playedHeadMissesForTests() int64 { return playedHeadMisses.Load() }
func resetPlayedHeadHitsForTests() {
	playedHeadHits.Store(0)
	playedHeadMisses.Store(0)
}

// playedHeadMissReason 是 DatePlayed 头部快路径静默回落（ok=false）的
// 原因常量。只做诊断打点（miss 日志与 Redis 统计键
// items:list:stats:played_head_miss:<reason>），不参与任何判定——
// 每个出口的查询逻辑与返回值逐字不变。
type playedHeadMissReason string

// playedHeadMiss 是一次回落的原因与上下文：reason 为空表示没有回落
// （成功）；played 是已播段查询返回的行数（失败发生在查询之前时为 0）。
type playedHeadMiss struct {
	reason playedHeadMissReason
	played int
}

func newPlayedHeadMiss(reason playedHeadMissReason, played int) playedHeadMiss {
	return playedHeadMiss{reason: reason, played: played}
}

const (
	// ---- datePlayedFastPage 出口 ----
	phMissBadArgs              playedHeadMissReason = "bad_args"
	phMissWhereArgsShort       playedHeadMissReason = "where_args_short"
	phMissPlayedQueryErr       playedHeadMissReason = "played_query_err"
	phMissPlayedRowsOverBudget playedHeadMissReason = "played_rows_over_budget"
	phMissGroupBudgetPrecheck  playedHeadMissReason = "group_budget_precheck"
	phMissSeriesKeyMapErr      playedHeadMissReason = "series_key_map_err"
	phMissPlayedSiblingsErr    playedHeadMissReason = "played_siblings_err"
	phMissDedupPrimaryIDsErr   playedHeadMissReason = "dedup_primary_ids_err"
	phMissPlayedMoreProbeErr   playedHeadMissReason = "played_more_probe_err"
	phMissPlayedNoMore         playedHeadMissReason = "played_no_more_without_extra"

	// ---- unplayedDatePlayedPage 出口 ----
	phMissUnplayedBadArgs             playedHeadMissReason = "unplayed_bad_args"
	phMissUnplayedGroupBudgetPrecheck playedHeadMissReason = "unplayed_group_budget_precheck"
	phMissUnplayedBatchQueryErr       playedHeadMissReason = "unplayed_batch_query_err"
	phMissUnplayedScanBudget          playedHeadMissReason = "unplayed_scan_budget"
	phMissUnplayedSeriesKeyMapErr     playedHeadMissReason = "unplayed_series_key_map_err"
	phMissUnplayedGroupBudget         playedHeadMissReason = "unplayed_group_budget"
	phMissUnplayedSiblingsErr         playedHeadMissReason = "unplayed_siblings_err"
	phMissUnplayedSelfNotInGroup      playedHeadMissReason = "unplayed_self_not_in_group"
	phMissUnplayedGroupWinnerErr      playedHeadMissReason = "unplayed_group_winner_err"

	// ---- datePlayedHeadTotal 出口（投影门原因见 items_projection.go /
	// items_dateplayed_total.go 的 proj_ep_* / proj_mv_* 常量） ----
	phMissTotalNoTypes       playedHeadMissReason = "total_no_types"
	phMissTotalSoftDeleteOff playedHeadMissReason = "total_softdelete_off"

	// ---- 形态门控（items.go，DatePlayed 单键/多键形态命中但门不过） ----
	phGateTypesUnsupported           playedHeadMissReason = "gate_types_unsupported"
	phGateFiltersUnsupported         playedHeadMissReason = "gate_filters_unsupported"
	phGateScopedWantTotal            playedHeadMissReason = "gate_scoped_want_total"
	phGateNoProjectionLibs           playedHeadMissReason = "gate_no_projection_libs"
	phGateWantTotalNoExplicitTypes   playedHeadMissReason = "gate_want_total_needs_explicit_types"
	phGateWantTotalWithFilters       playedHeadMissReason = "gate_want_total_with_filters"
	phGateMultiKeyScoped             playedHeadMissReason = "gate_multikey_scoped"
	phGateMultiKeyNoProjectionLibs   playedHeadMissReason = "gate_multikey_no_projection_libs"
	phGateMultiKeyTypesUnsupported   playedHeadMissReason = "gate_multikey_types_unsupported"
	phGateMultiKeyNoExplicitTypes    playedHeadMissReason = "gate_multikey_no_explicit_types"
	phGateMultiKeyFiltersUnsupported playedHeadMissReason = "gate_multikey_filters_unsupported"
	phGateMultiKeyOrderUnsupported   playedHeadMissReason = "gate_multikey_order_unsupported"
)

// notePlayedHeadMiss 在快路径回落原分支时打一条 WARN 日志（带 reason、
// start/limit/wantTotal/len(played) 等上下文）并记 Redis 统计键
// played_head_miss:<reason>（经 dedupCacheStat 带 7 天 TTL）。s.log
// 未设（极简测试 Server）时只记统计，日志绝不影响请求。
func (s *Server) notePlayedHeadMiss(ctx context.Context, path string, miss playedHeadMiss,
	start, limit int, wantTotal, desc, isUnplayed bool) {
	if miss.reason == "" {
		return
	}
	if s.log != nil {
		s.log.Warn("DatePlayed head fast path fallback",
			"path", path,
			"reason", string(miss.reason),
			"start", start,
			"limit", limit,
			"wantTotal", wantTotal,
			"played", miss.played,
			"desc", desc,
			"isUnplayed", isUnplayed)
	}
	s.dedupCacheStat(ctx, "played_head_miss:"+string(miss.reason))
}

// notePlayedHeadGateMiss 记形态门控未接管的诊断（未进入快路径，
// 不改 playedHeadMisses 计数口径）。
func (s *Server) notePlayedHeadGateMiss(ctx context.Context, reason playedHeadMissReason,
	start, limit int, wantTotal bool) {
	if reason == "" {
		return
	}
	if s.log != nil {
		s.log.Warn("DatePlayed head fast path gate skip",
			"reason", string(reason),
			"start", start,
			"limit", limit,
			"wantTotal", wantTotal)
	}
	s.dedupCacheStat(ctx, "played_head_miss:"+string(reason))
}

// headWantTotalMissReason 在 single-key 头路径门控因 wantTotal 条件
// 不满足而跳过时给出具体原因。
func headWantTotalMissReason(wantTotal bool, allowed idSet, projLibsLen int, headTotalTypesOK bool, filtersLen int) playedHeadMissReason {
	if !wantTotal {
		return ""
	}
	switch {
	case allowed != nil:
		return phGateScopedWantTotal
	case projLibsLen == 0:
		return phGateNoProjectionLibs
	case !headTotalTypesOK:
		return phGateWantTotalNoExplicitTypes
	case filtersLen != 0:
		return phGateWantTotalWithFilters
	}
	return ""
}

// 本文件是 L-078 的 DatePlayed 头部快路径：全库 DatePlayed 单键、无
// ParentId、无 IncludeItemTypes（MediaTypes=Video 后端未解析，
// 候选集为全部类型）或 IncludeItemTypes 只含 movie/episode
// （where 已带 i.item_type = ANY(...) 约束）形态下，原分支对 35 万行
// 候选全量排序＋全取再 Go 侧去重（生产指纹 130 次调用均值 3.8s、
// 最大 7.7s；scratch 复现：work_mem 16MB 下外排 1.6–1.8s）。
//
// live 排序口径为 (u.last_played_at IS NULL) ASC, u.last_played_at
// {DESC|ASC}, i.id ASC：有 last_played_at（非 NULL）的“已播段 P”在前，
// 其余“未播段 U”在后按 i.id 升序。去重对全候选按此序做，输出=各
// 组主记录按自己在排序中的位置出现。
//
// 快路径按段拆开、逐段等价复现：
//   - 已播段 P：UMD 小表驱动（生产全表 372 行、单用户 ≤72 行）取行，
//     同组候选行由 playedSiblings 取回，并集交 dedupPrimaryIDs（与 live
//     同一实现）选主；页严格落在 P 内或恰贴满（EXISTS 证段外有候选）
//     时直接返回。
//   - 未播段 U：按主键索引 i.id 升序分批取候选，逐行只在首次遇到该
//     组键时用 playedSiblings 取全组候选、按与 dedupKeepIDs 同口径选主，
//     只输出“自己是组主记录”的行；取满 start+limit(+1) 即停。零已播
//     （P 空、全库都是 U）与 Filters=IsUnplayed（P= played=false 且
//     last_played_at 非空的行；U 为其余满足未播条件的行）都走这套。
//
// 任一环节不可用（查询失败、扫描/组数超预算、已播行过多）一律回落
// 原分支，结果逐字不变。剧集的系列行缺失不再算“组无法确定”：live
// dedupGroups 会按 __raw__|<series_id> 成键，快路径逐字复现（见
// episodeGroupKey）。总数口径：EnableTotalRecordCount 关时总数 = 本页
// 条数，HasMore 由 P/U 是否还有下一条主记录决定；EnableTotalRecordCount
// 开时总数由 datePlayedHeadTotal 从投影状态表取（见该函数注释）。
//
// 去重等价性：已播段直接复用 dedupPrimaryIDs；未播段每组的候选成员
// 由 playedSiblings 按与 dedupGroups 逐字同口径的组键（movie/series
// tmdb 优先否则归一化名＋年；episode 系列键＋季＋集）取回，选主复用
// dedup.SelectWinner / fillWinnerInputs（含 N4-3 关库门控：merge_same
// 关的库内每行各自保留，与 dedupPrimaryIDs 后缀一致）。非主副本播过
// 不提升该组——主记录未播则该组落未播段。
const (
	// playedHeadMaxRows：单用户 UMD 已播行超过此数视为数据形态异常，回落。
	playedHeadMaxRows = 500
	// unplayedHeadBatch：未播段按 id 升序扫描的单批候选行数。
	unplayedHeadBatch = 128
	// unplayedHeadScanBudget / unplayedHeadGroupBudget：未播段快取
	// 的扫描行数/组解析上限（典型 Limit=1 只需 1–2 行、1 组；超出
	// 说明翻页很深或数据异常，回落原分支保结果一致）。
	unplayedHeadScanBudget  = 4000
	unplayedHeadGroupBudget = 256
)

// datePlayedHeadOverGroupBudget 按 start+limit 预判未播段组解析预算
// 是否必然不够：返回本页并判 HasMore 须枚举 start+limit+1 条主记录，
// 已播段至多贡献 playedRows 条（去重后只会更少），故未播段至少要
// 枚举 start+limit+1-playedRows 条；分组形态下每条未播主记录对应
// 一次组解析，超过 unplayedHeadGroupBudget 时快路径注定在解析满
// 预算后回落。预判命中即直接回落原分支，不先做 256 次同组回取的
// 无用功（如 Limit=500、单用户已播 ≤72 行时至少要枚举 429 条未播
// 主记录）。单件组形态本可绕过组预算，此处一并回落——结果由原
// 分支逐字给出，只是大页不走快路径。
func datePlayedHeadOverGroupBudget(start, limit, playedRows int) bool {
	return start+limit-playedRows >= unplayedHeadGroupBudget
}

// playedGroupKey 返回候选行在 live 去重中的组键（与 dedupKeepIDs
// 逐字同口径），ok=false 表示该行不参与分组（单件组，无需找同组）。
func playedGroupKey(r *candRow, skm map[int64]string) (string, bool) {
	switch {
	case r.ItemType == "movie" || r.ItemType == "series":
		k, ok := dedupKeyFor(r.LibraryID, r.ItemType, r.TmdbID, r.Name, r.ProductionYear)
		if !ok {
			return "", false
		}
		return k, true
	case r.ItemType == "episode":
		return episodeGroupKey(r, skm), true
	default:
		return "", false
	}
}

// episodeGroupKey 返回剧集候选在 dedupGroups 里的组键（逐字同口径）：
// 系列键＋季＋集。系列行在 skm 里缺失时（系列行已被清理/从未落库），
// live dedupGroups 按 __raw__|<series_id> 回落成键（不是单件组，也不是
// 失败）——这里必须逐字复现，否则快路径会对含此类行的请求 fail-closed
// 永久回落原分支（生产实测 CapyPlayer Limit=1 轮询 6/6 全部回落 2.6–3.1s）。
func episodeGroupKey(r *candRow, skm map[int64]string) string {
	skey := "__raw__|0"
	if r.SeriesID != nil {
		sid := *r.SeriesID
		if v, ok := skm[sid]; ok {
			skey = v
		} else {
			skey = "__raw__|" + strconv.FormatInt(sid, 10)
		}
	}
	return "episode|" + skey + "|" + strconv.FormatInt(intVal(r.SeasonNumber), 10) +
		"|" + strconv.FormatInt(intVal(r.EpisodeNumber), 10)
}

// maxWherePlaceholder 返回 where 引用过的最大占位符序号。where 只
// 引用 conds 的参数（$1..$k）；调用方 argBuilder 里 where 之外的
// 参数（如 from 中 UMD 联结的用户 id）不得带入本查询——PG 无法
// 推断未引用参数的类型，会报 42P18。where 中的 $ 一律是占位符
// （值全走参数，不内插），故直接扫描 $ 后数字即可。
func maxWherePlaceholder(where string) int {
	max := 0
	for i := 0; i < len(where); i++ {
		if where[i] != '$' || i+1 >= len(where) || where[i+1] < '0' || where[i+1] > '9' {
			continue
		}
		n := 0
		for j := i + 1; j < len(where) && where[j] >= '0' && where[j] <= '9'; j++ {
			n = n*10 + int(where[j]-'0')
		}
		if n > max {
			max = n
		}
	}
	return max
}

// 快路径各查询用自己的 sibArgs 副本，绝不改动调用方的 argBuilder，
// 回落原分支时原参数序列不受影响。
type sibArgs struct{ args []any }

func (a *sibArgs) ph(v any) string {
	a.args = append(a.args, v)
	return "$" + strconv.Itoa(len(a.args))
}

// numPred 生成“数值列等于 v（含 NULL 视同 0，与 intVal 口径一致）”
// 的条件片段。
func numPred(a *sibArgs, col string, v int64) string {
	ph := a.ph(v)
	return "(" + col + " = " + ph + " OR (" + col + " IS NULL AND " + ph + " = 0))"
}

// sibRows 在候选口径 where 之上附加谓词取窄行；filter 非空时在
// Go 侧再筛（归一化名比对无法下推 SQL，与 findDuplicateIDs 同法）。
func (s *Server) sibRows(ctx context.Context, where string, baseArgs []any,
	buildPred func(a *sibArgs) string, filter func(*candRow) bool) ([]*candRow, error) {
	a := &sibArgs{args: append([]any(nil), baseArgs...)}
	pred := buildPred(a)
	rows, err := s.store.queryCandRows(ctx,
		`SELECT `+candColsAliased("i")+` FROM emby_items i WHERE `+where+` AND `+pred, a.args...)
	if err != nil {
		return nil, err
	}
	if filter == nil {
		return rows, nil
	}
	out := rows[:0]
	for _, r := range rows {
		if filter(r) {
			out = append(out, r)
		}
	}
	return out, nil
}

// playedSiblings 取一行在 live 去重中的全部同组候选行（含自身所在的
// 组，不含组外行）。仅返回满足 where（可见性/货架门/范围）的候选行；
// 任一查询失败返回 error，调用方回落原分支。单件组返回 nil。
func (s *Server) playedSiblings(ctx context.Context, r *candRow, skm map[int64]string,
	where string, baseArgs []any) ([]*candRow, error) {
	switch {
	case r.ItemType == "movie" || r.ItemType == "series":
		lib, typ := intVal(r.LibraryID), r.ItemType
		if tmdb := strings.TrimSpace(strVal(r.TmdbID)); tmdb != "" {
			return s.sibRows(ctx, where, baseArgs, func(a *sibArgs) string {
				return numPred(a, "i.library_id", lib) +
					" AND i.item_type = " + a.ph(typ) +
					" AND TRIM(i.tmdb_id) = " + a.ph(tmdb)
			}, nil)
		}
		norm := normalizeName(strVal(r.Name))
		if norm == "" {
			return nil, nil
		}
		year := intVal(r.ProductionYear)
		return s.sibRows(ctx, where, baseArgs, func(a *sibArgs) string {
			return numPred(a, "i.library_id", lib) +
				" AND i.item_type = " + a.ph(typ) +
				" AND " + numPred(a, "i.production_year", year)
		}, func(c *candRow) bool {
			return normalizeName(strVal(c.Name)) == norm &&
				intVal(c.ProductionYear) == year
		})
	case r.ItemType == "episode":
		season, ep := intVal(r.SeasonNumber), intVal(r.EpisodeNumber)
		seasonEp := func(a *sibArgs) string {
			return numPred(a, "i.season_number", season) + " AND " + numPred(a, "i.episode_number", ep)
		}
		if r.SeriesID == nil {
			return s.sibRows(ctx, where, baseArgs, func(a *sibArgs) string {
				return "i.item_type = 'episode' AND i.series_id IS NULL AND " + seasonEp(a)
			}, nil)
		}
		skey, ok := skm[*r.SeriesID]
		if !ok {
			// 系列行缺失：与 live dedupGroups 同口径按 __raw__|<sid>
			// 成键，同组行 = 同 series_id、同季同集的剧集（下面
			// __raw__ 分支），不再 fail-closed。
			skey = "__raw__|" + strconv.FormatInt(*r.SeriesID, 10)
		}
		if strings.HasPrefix(skey, "__raw__|") {
			sid := *r.SeriesID
			return s.sibRows(ctx, where, baseArgs, func(a *sibArgs) string {
				return "i.item_type = 'episode' AND i.series_id = " + a.ph(sid) + " AND " + seasonEp(a)
			}, nil)
		}
		// 系列键来自系列行本身：重读该行，按 dedupKeyFor 分 tmdb 键/
		// 名键两路找同键系列，再取其下同季同集。
		var libID *int64
		var tmdb, name *string
		var year *int64
		if err := s.store.pool.QueryRow(ctx,
			`SELECT library_id, tmdb_id, name, production_year FROM emby_items WHERE id = $1`,
			*r.SeriesID).Scan(&libID, &tmdb, &name, &year); err != nil {
			return nil, err
		}
		seriesIDs, err := s.siblingSeriesIDs(ctx, libID, tmdb, name, year)
		if err != nil {
			return nil, err
		}
		if len(seriesIDs) == 0 {
			return nil, nil
		}
		return s.sibRows(ctx, where, baseArgs, func(a *sibArgs) string {
			return "i.item_type = 'episode' AND i.series_id = ANY(" + a.ph(seriesIDs) + ") AND " + seasonEp(a)
		}, nil)
	default:
		return nil, nil
	}
}

// siblingSeriesIDs 取与给定系列行同去重键的全部系列行 id（键按
// dedupKeyFor；名键用粗筛＋Go 侧归一化名精确比对，与
// findDuplicateIDs 同法；键取不到时回单系列行本身）。
func (s *Server) siblingSeriesIDs(ctx context.Context, libID *int64, tmdb, name *string, year *int64) ([]int64, error) {
	if tmdb := strings.TrimSpace(strVal(tmdb)); tmdb != "" {
		a := &sibArgs{}
		q := `SELECT id FROM emby_items WHERE ` + numPred(a, "library_id", intVal(libID)) +
			` AND item_type = 'series' AND TRIM(tmdb_id) = ` + a.ph(tmdb)
		rows, err := s.store.pool.Query(ctx, q, a.args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			out = append(out, id)
		}
		return out, rows.Err()
	}
	norm := normalizeName(strVal(name))
	if norm == "" {
		return nil, nil
	}
	y := intVal(year)
	a := &sibArgs{}
	q := `SELECT id, name, production_year FROM emby_items WHERE ` +
		numPred(a, "library_id", intVal(libID)) +
		` AND item_type = 'series' AND ` + numPred(a, "production_year", y)
	rows, err := s.store.pool.Query(ctx, q, a.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		var nm *string
		var yr *int64
		if err := rows.Scan(&id, &nm, &yr); err != nil {
			return nil, err
		}
		if normalizeName(strVal(nm)) == norm && intVal(yr) == y {
			out = append(out, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// playedDatePlayedHead 是旧调用口径的薄包装（测试用）：等价于
// datePlayedFastPage(desc=true, isUnplayed=false) 的 (pageIDs, ok)。
func (s *Server) playedDatePlayedHead(ctx context.Context, user *User,
	where string, whereArgs []any, start, limit int) (pageIDs []int64, ok bool) {
	ids, _, ok := s.datePlayedFastPage(ctx, user, where, whereArgs, start, limit, true, false)
	return ids, ok
}

// datePlayedFastPage 是 DatePlayed 单键全库列表的快路径一页：
//   - baseWhere 只含 emby_items i 上的条件（占位符 $1..$n 与 whereArgs
//     前 n 个参数一一对应），不含 UMD 过滤条件（调用方在追加用户态
//     过滤前捕获）；
//   - desc=SortOrder 为 Descending（false=Ascending）；
//   - isUnplayed=Filters=IsUnplayed（或 IsUnplayed=true）形态：候选
//     须满足 UMD 无效/played 非 true，且已播段 P 只含 played 非 true
//     的行。
//
// 返回 (pageIDs, hasMore, ok)；ok=false 时调用方回落原分支。
func (s *Server) datePlayedFastPage(ctx context.Context, user *User,
	baseWhere string, whereArgs []any, start, limit int, desc, isUnplayed bool) (pageIDs []int64, hasMore bool, ok bool) {
	ids, hm, miss := s.datePlayedFastPageDiag(ctx, user, baseWhere, whereArgs, start, limit, desc, isUnplayed)
	return ids, hm, miss.reason == ""
}

// datePlayedFastPageDiag 是 datePlayedFastPage 的带原因版本：miss.reason
// 非空表示回落原分支（原因见 playedHeadMissReason 常量）。
func (s *Server) datePlayedFastPageDiag(ctx context.Context, user *User,
	baseWhere string, whereArgs []any, start, limit int, desc, isUnplayed bool) (pageIDs []int64, hasMore bool, miss playedHeadMiss) {
	if user == nil || start < 0 || limit <= 0 {
		return nil, false, newPlayedHeadMiss(phMissBadArgs, 0)
	}
	// 只带 baseWhere 实际引用的参数（见 maxWherePlaceholder）。
	n := maxWherePlaceholder(baseWhere)
	if n > len(whereArgs) {
		return nil, false, newPlayedHeadMiss(phMissWhereArgsShort, 0)
	}
	baseArgs := append([]any(nil), whereArgs[:n]...)

	// 候选口径（兄弟回取用）：isUnplayed 时附加“不存在该用户 played=true
	// 的 UMD 行”（等价于 live LEFT JOIN 后 (u.played = false OR u.played
	// IS NULL)，依赖 UMD(user_id,item_id) 唯一的现行表约定）。
	candWhere := baseWhere
	candArgs := baseArgs
	if isUnplayed {
		a := &sibArgs{args: append([]any(nil), baseArgs...)}
		uidPh := a.ph(user.ID)
		candWhere = baseWhere + " AND NOT EXISTS (SELECT 1 FROM emby_user_media_data up" +
			" WHERE up.user_id = " + uidPh + " AND up.item_id = i.id AND up.played = true)"
		candArgs = a.args
	}

	// 1. 已播段 P：UMD 小表驱动（last_played_at 非 NULL），按 live 同序。
	pa := &sibArgs{args: append([]any(nil), baseArgs...)}
	userPh := pa.ph(user.ID)
	pSQL := `SELECT ` + candColsAliased("i") + ` FROM emby_items i` +
		` JOIN emby_user_media_data u ON u.item_id = i.id AND u.user_id = ` + userPh +
		` WHERE u.last_played_at IS NOT NULL AND ` + baseWhere
	if isUnplayed {
		pSQL += ` AND (u.played = false OR u.played IS NULL)`
	}
	if desc {
		pSQL += ` ORDER BY u.last_played_at DESC, i.id ASC`
	} else {
		pSQL += ` ORDER BY u.last_played_at ASC, i.id ASC`
	}
	played, err := s.store.queryCandRows(ctx, pSQL, pa.args...)
	if err != nil {
		return nil, false, newPlayedHeadMiss(phMissPlayedQueryErr, 0)
	}
	playedN := len(played)
	// 生产单用户 UMD 行 ≤72；超过上限说明数据形态异常，回落原分支。
	if len(played) > playedHeadMaxRows {
		return nil, false, newPlayedHeadMiss(phMissPlayedRowsOverBudget, playedN)
	}
	// 大页预判：start+limit 扣掉已播段至多能贡献的条数后，未播段
	// 仍必然超组解析预算时直接回落，不先做已播同组回取与未播段
	// 256 次组解析再回落（见 datePlayedHeadOverGroupBudget）。
	if datePlayedHeadOverGroupBudget(start, limit, len(played)) {
		return nil, false, newPlayedHeadMiss(phMissGroupBudgetPrecheck, playedN)
	}

	var pSeq []int64
	var unionIDs []int64
	if len(played) > 0 {
		// 2. 系列键表；系列行缺失的行走 __raw__|<series_id> 键（同 live）。
		needSeries := map[int64]bool{}
		for _, r := range played {
			if r.ItemType == "episode" && r.SeriesID != nil {
				needSeries[*r.SeriesID] = true
			}
		}
		skm, err := s.seriesKeyMap(ctx, needSeries)
		if err != nil {
			return nil, false, newPlayedHeadMiss(phMissSeriesKeyMapErr, playedN)
		}
		// 系列行缺失的行由 episodeGroupKey / playedSiblings 按 live
		// dedupGroups 的 __raw__|<series_id> 键处理，不在此 fail-closed。
		// 3. 逐 distinct 组取同组候选行，与已播行并集后走同一去重。
		seenGroup := map[string]bool{}
		union := append([]*candRow(nil), played...)
		seenID := map[int64]bool{}
		for _, r := range played {
			seenID[r.ID] = true
		}
		for _, r := range played {
			key, grouped := playedGroupKey(r, skm)
			if !grouped || seenGroup[key] {
				continue
			}
			seenGroup[key] = true
			sibs, err := s.playedSiblings(ctx, r, skm, candWhere, candArgs)
			if err != nil {
				return nil, false, newPlayedHeadMiss(phMissPlayedSiblingsErr, playedN)
			}
			for _, sb := range sibs {
				if !seenID[sb.ID] {
					seenID[sb.ID] = true
					union = append(union, sb)
				}
			}
		}
		kept, err := s.dedupPrimaryIDs(ctx, union)
		if err != nil {
			return nil, false, newPlayedHeadMiss(phMissDedupPrimaryIDsErr, playedN)
		}
		keptSet := map[int64]bool{}
		for _, id := range kept {
			keptSet[id] = true
		}
		for _, r := range played {
			if keptSet[r.ID] {
				pSeq = append(pSeq, r.ID)
			}
		}
		unionIDs = make([]int64, 0, len(union))
		for _, r := range union {
			unionIDs = append(unionIDs, r.ID)
		}
	}

	Lp := len(pSeq)
	if start < Lp {
		pEnd := start + limit
		if pEnd < Lp {
			return pSeq[start:pEnd], true, newPlayedHeadMiss("", playedN)
		}
		if pEnd == Lp {
			// 页恰贴满已播段：HasMore 恒 true 的前提是段外还有主
			// 记录。段外任一候选行必属已播组之外的组（同组行已全量
			// 并入 union），其组主记录必在段外，故 EXISTS 一行即证
			// HasMore；查不到或查询失败回落原分支，结果逐字不变。
			ea := &sibArgs{args: append([]any(nil), candArgs...)}
			var more bool
			if err := s.store.pool.QueryRow(ctx,
				`SELECT EXISTS(SELECT 1 FROM emby_items i WHERE `+candWhere+
					` AND i.id <> ALL(`+ea.ph(unionIDs)+`))`,
				ea.args...).Scan(&more); err != nil {
				return nil, false, newPlayedHeadMiss(phMissPlayedMoreProbeErr, playedN)
			} else if !more {
				return nil, false, newPlayedHeadMiss(phMissPlayedNoMore, playedN)
			}
			return pSeq[start:pEnd], true, newPlayedHeadMiss("", playedN)
		}
		// 跨段页：P 剩余 + U 段从 0 起。
		pPart := pSeq[start:Lp]
		uNeed := limit - len(pPart)
		uPage, uMore, uReason := s.unplayedDatePlayedPageDiag(ctx, candWhere, candArgs, user.ID, 0, uNeed)
		if uReason != "" {
			return nil, false, newPlayedHeadMiss(uReason, playedN)
		}
		out := make([]int64, 0, len(pPart)+len(uPage))
		out = append(out, pPart...)
		out = append(out, uPage...)
		return out, uMore, newPlayedHeadMiss("", playedN)
	}
	// 整页落在未播段 U（含零已播：Lp=0）。
	uPage, uMore, uReason := s.unplayedDatePlayedPageDiag(ctx, candWhere, candArgs, user.ID, start-Lp, limit)
	if uReason != "" {
		return nil, false, newPlayedHeadMiss(uReason, playedN)
	}
	return uPage, uMore, newPlayedHeadMiss("", playedN)
}

// unplayedDatePlayedPage 在未播段 U 中按 i.id 升序快取“组主记录”序列的
// [start, start+limit) 页：分批按主键索引取候选，逐行只在首次遇到该
// 组键时用 playedSiblings 取全组候选按与 dedupKeepIDs 同口径选主；行是
// 自己组的主记录才计入输出。取满 start+limit+1 条即停（多取 1 条判
// HasMore）；扫描行/解析组数超预算、查询失败、组关系不确定时 ok=false
// 由调用方回落原分支。
func (s *Server) unplayedDatePlayedPage(ctx context.Context, candWhere string, candArgs []any,
	userID int64, start, limit int) (page []int64, hasMore bool, ok bool) {
	p, hm, reason := s.unplayedDatePlayedPageDiag(ctx, candWhere, candArgs, userID, start, limit)
	return p, hm, reason == ""
}

// unplayedDatePlayedPageDiag 是 unplayedDatePlayedPage 的带原因版本。
func (s *Server) unplayedDatePlayedPageDiag(ctx context.Context, candWhere string, candArgs []any,
	userID int64, start, limit int) (page []int64, hasMore bool, reason playedHeadMissReason) {
	if start < 0 || limit <= 0 {
		return nil, false, phMissUnplayedBadArgs
	}
	// 与 datePlayedFastPage 同口径预判（此处已播贡献为 0）：本段要
	// 枚举的主记录数必然超组预算时不扫描、直接回落。
	if datePlayedHeadOverGroupBudget(start, limit, 0) {
		return nil, false, phMissUnplayedGroupBudgetPrecheck
	}
	target := start + limit + 1
	resolved := map[string]int64{} // 组键 → 组主记录 id
	skmCache := map[int64]string{}
	// 与 dedupPrimaryIDs 同口径的 N4-3 关库门控：merge_same 关的库内每行
	// 各自主保留（baseWhere 已含 merged_into_id IS NULL）。
	offLibs, _ := s.dedupOffLibraries(ctx)
	winners := make([]int64, 0, target)
	cursor := int64(math.MinInt64)
	scanned, groupsResolved := 0, 0
	for len(winners) < target {
		batch, err := s.fetchUnplayedCandBatch(ctx, candWhere, candArgs, userID, cursor, unplayedHeadBatch)
		if err != nil {
			return nil, false, phMissUnplayedBatchQueryErr
		}
		if len(batch) == 0 {
			break
		}
		cursor = batch[len(batch)-1].ID
		scanned += len(batch)
		if scanned > unplayedHeadScanBudget {
			return nil, false, phMissUnplayedScanBudget
		}
		needSeries := map[int64]bool{}
		for _, r := range batch {
			if r.ItemType == "episode" && r.SeriesID != nil {
				if _, hit := skmCache[*r.SeriesID]; !hit {
					needSeries[*r.SeriesID] = true
				}
			}
		}
		if len(needSeries) > 0 {
			m, err := s.seriesKeyMap(ctx, needSeries)
			if err != nil {
				return nil, false, phMissUnplayedSeriesKeyMapErr
			}
			for k, v := range m {
				skmCache[k] = v
			}
		}
		for _, r := range batch {
			var winner int64
			if r.LibraryID != nil && offLibs[*r.LibraryID] {
				winner = r.ID
			} else {
				key, grouped := unplayedGroupKey(r, skmCache)
				if !grouped {
					winner = r.ID
				} else if w, hit := resolved[key]; hit {
					winner = w
				} else {
					groupsResolved++
					if groupsResolved > unplayedHeadGroupBudget {
						return nil, false, phMissUnplayedGroupBudget
					}
					sibs, err := s.playedSiblings(ctx, r, skmCache, candWhere, candArgs)
					if err != nil {
						return nil, false, phMissUnplayedSiblingsErr
					}
					// 自身须在组内（组谓词与组键不一致时 fail-closed）。
					selfIn := false
					for _, sb := range sibs {
						if sb.ID == r.ID {
							selfIn = true
							break
						}
					}
					if !selfIn {
						return nil, false, phMissUnplayedSelfNotInGroup
					}
					w, err := s.groupWinner(ctx, key, sibs)
					if err != nil {
						return nil, false, phMissUnplayedGroupWinnerErr
					}
					resolved[key] = w
					winner = w
				}
			}
			if r.ID == winner {
				winners = append(winners, r.ID)
				if len(winners) >= target {
					break
				}
			}
		}
		if len(batch) < unplayedHeadBatch && len(winners) < target {
			break
		}
	}
	if len(winners) <= start {
		return nil, false, ""
	}
	end := start + limit
	if end > len(winners) {
		end = len(winners)
	}
	return winners[start:end], len(winners) > end, ""
}

// fetchUnplayedCandBatch 按主键索引顺序取未播段下一批候选行：满足
// candWhere 且不存在该用户 last_played_at 非空的 UMD 行，id > cursor。
func (s *Server) fetchUnplayedCandBatch(ctx context.Context, candWhere string, candArgs []any,
	userID int64, cursor int64, batch int) ([]*candRow, error) {
	a := &sibArgs{args: append([]any(nil), candArgs...)}
	uidPh := a.ph(userID)
	curPh := a.ph(cursor)
	sql := `SELECT ` + candColsAliased("i") + ` FROM emby_items i WHERE ` + candWhere +
		` AND NOT EXISTS (SELECT 1 FROM emby_user_media_data ul WHERE ul.user_id = ` + uidPh +
		` AND ul.item_id = i.id AND ul.last_played_at IS NOT NULL)` +
		` AND i.id > ` + curPh + ` ORDER BY i.id ASC LIMIT ` + strconv.Itoa(batch)
	return s.store.queryCandRows(ctx, sql, a.args...)
}

// unplayedGroupKey 返回未播段候选行的去重组键（与 dedupGroups 同
// 口径）：grouped=false 表示该行自成单件组（主记录即自身）；剧集
// 统一经 episodeGroupKey（含系列行缺失的 raw 键回落）。
func unplayedGroupKey(r *candRow, skm map[int64]string) (key string, grouped bool) {
	switch {
	case r.ItemType == "movie" || r.ItemType == "series":
		k, ok := dedupKeyFor(r.LibraryID, r.ItemType, r.TmdbID, r.Name, r.ProductionYear)
		if !ok {
			return "", false
		}
		return k, true
	case r.ItemType == "episode":
		return episodeGroupKey(r, skm), true
	default:
		return "", false
	}
}

// groupWinner 在与 keepFromGroups/dedupPrimaryIDs 同口径下选组主记录：
// 多成员组先回填 has_poster/has_overview（fillWinnerInputs），再按
// dedup.SelectWinner（有海报＞有 tmdb＞有简介＞id 小）。
func (s *Server) groupWinner(ctx context.Context, key string, sibs []*candRow) (int64, error) {
	if len(sibs) == 1 {
		return sibs[0].ID, nil
	}
	groups := map[string][]*candRow{key: sibs}
	if err := s.fillWinnerInputs(ctx, groups); err != nil {
		return 0, err
	}
	members := make([]dedup.Member, 0, len(sibs))
	for _, r := range sibs {
		members = append(members, dedup.Member{
			ID:       r.ID,
			Poster:   r.HasPoster,
			Tmdb:     strings.TrimSpace(strVal(r.TmdbID)) != "",
			Overview: r.HasOverview,
		})
	}
	best, ok := dedup.SelectWinner(members)
	if !ok {
		return 0, errors.New("readapi: empty dedup group")
	}
	return best.ID, nil
}
