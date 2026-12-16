package readapi

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
)

// errSeriesKeyMissing 是 playedSiblings 在系列行缺失时返回的哨兵
// 错误：组无法确定，调用方 fail-closed 回落原分支。
var errSeriesKeyMissing = errors.New("readapi: series key missing")

// playedHeadHits 是已播段头快路径的接管计数（可观测性：快路径
// 是否真的在触发形态下接管，而非静默回落原分支）。
var playedHeadHits atomic.Int64

// playedHeadHitsForTests 供测试读接管计数；resetPlayedHeadHitsForTests
// 供测试清零（与 httpx.resetTimingForTests 同口径的测试钩子）。
func playedHeadHitsForTests() int64 { return playedHeadHits.Load() }
func resetPlayedHeadHitsForTests()  { playedHeadHits.Store(0) }

// 本文件是 L-078 的已播段头快路径：全库 DatePlayed 降序、无
// ParentId、无 IncludeItemTypes（MediaTypes=Video 后端未解析，
// 候选集为全部类型）形态下，原分支对 35 万行候选全量排序＋全取
// 再 Go 侧去重（生产指纹 130 次调用均值 3.8s、最大 7.7s；
// scratch 复现：work_mem 16MB 下外排 1.6–1.8s）。
//
// 快路径只接管“请求页落在已播段内（含恰贴满且段外确有主记录）”的情形：已播段由 UMD 小表
// （生产全表 372 行、单用户 ≤72 行）驱动，约 0.3ms；页一旦触及
// 未播段、或任一环节不可用（查询失败、同组关系无法确定、已播行
// 过多），一律回落原分支，结果逐字不变。总数口径：
// EnableTotalRecordCount 关时总数 = 本页条数、HasMore 在接管时恒 true（段内有余、或恰贴满时已证段外有主记录）。
//
// 去重等价性：已播段的去重与 live 原分支共用 dedupPrimaryIDs，
// 同组行（含非主副本）由 playedSiblings 按与 dedupKeepIDs 逐字
// 同口径的组键取回——非主副本播过不提升该组（主记录未播则该组
// 落未播段），与第三步投影注释的 live 语义一致。

// playedGroupKey 返回候选行在 live 去重中的组键（与 dedupKeepIDs
// 逐字同口径），ok=false 表示该行不参与分组（单件组，无需找同组）
// 或组无法确定（剧集的系列行不在 skm 里——调用方须 fail-closed
// 回落原分支，不得按单件组处理）。
func playedGroupKey(r *candRow, skm map[int64]string) (string, bool) {
	switch {
	case r.ItemType == "movie" || r.ItemType == "series":
		k, ok := dedupKeyFor(r.LibraryID, r.ItemType, r.TmdbID, r.Name, r.ProductionYear)
		if !ok {
			return "", false
		}
		return k, true
	case r.ItemType == "episode":
		skey := "__raw__|0"
		if r.SeriesID != nil {
			v, ok := skm[*r.SeriesID]
			if !ok {
				return "", false
			}
			skey = v
		}
		return "episode|" + skey + "|" + strconv.FormatInt(intVal(r.SeasonNumber), 10) +
			"|" + strconv.FormatInt(intVal(r.EpisodeNumber), 10), true
	default:
		return "", false
	}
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
		if tmdb := strings.TrimSpace(strVal(r.TmdbID)); tmdb != "" {
			lib, typ := intVal(r.LibraryID), r.ItemType
			return s.sibRows(ctx, where, baseArgs, func(a *sibArgs) string {
				return "i.library_id = " + a.ph(lib) +
					" AND i.item_type = " + a.ph(typ) +
					" AND i.tmdb_id = " + a.ph(tmdb)
			}, nil)
		}
		norm := normalizeName(strVal(r.Name))
		if norm == "" {
			return nil, nil
		}
		lib, typ, year := intVal(r.LibraryID), r.ItemType, intVal(r.ProductionYear)
		return s.sibRows(ctx, where, baseArgs, func(a *sibArgs) string {
			return "i.library_id = " + a.ph(lib) +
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
			// 系列行缺失：组无法确定，fail-closed 由调用方回落。
			return nil, errSeriesKeyMissing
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
		rows, err := s.store.pool.Query(ctx,
			`SELECT id FROM emby_items WHERE library_id = $1 AND item_type = 'series' AND tmdb_id = $2`,
			intVal(libID), tmdb)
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
	rows, err := s.store.pool.Query(ctx,
		`SELECT id, name, production_year FROM emby_items
		  WHERE library_id = $1 AND item_type = 'series'
		    AND (production_year = $2 OR (production_year IS NULL AND $2 = 0))`,
		intVal(libID), y)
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

// playedDatePlayedHead 取全库 DatePlayed 降序形态中已播段去重后的
// 主记录 id（按 last_played_at DESC, item_id ASC），再按
// [start, start+limit) 切页。仅当页落在已播段内（len(played) > start+limit，或恰相等且
// EXISTS 证段外有主记录，此时 HasMore 恒 true）时返回
// ok=true；其余情形（无已播、页跨段/落未播段、已播行超过上限、
// 任一查询失败、同组关系无法确定）一律 ok=false，由调用方走原分支。
func (s *Server) playedDatePlayedHead(ctx context.Context, user *User,
	where string, whereArgs []any, start, limit int) (pageIDs []int64, ok bool) {
	if user == nil || start < 0 || limit <= 0 {
		return nil, false
	}
	// 只带 where 实际引用的参数（见 maxWherePlaceholder）。
	n := maxWherePlaceholder(where)
	if n > len(whereArgs) {
		return nil, false
	}
	baseArgs := whereArgs[:n]
	// 1. 已播候选行：UMD 小表驱动，按 last_played_at 降序。
	a := &sibArgs{args: append([]any(nil), baseArgs...)}
	userPh := a.ph(user.ID)
	played, err := s.store.queryCandRows(ctx,
		`SELECT `+candColsAliased("i")+` FROM emby_items i`+
			` JOIN emby_user_media_data u ON u.item_id = i.id AND u.user_id = `+userPh+
			` WHERE u.last_played_at IS NOT NULL AND `+where+
			` ORDER BY u.last_played_at DESC, i.id ASC`,
		a.args...)
	if err != nil {
		return nil, false
	}
	// 生产单用户 UMD 行 ≤72；超过上限说明数据形态异常，回落原分支。
	if len(played) == 0 || len(played) > 500 {
		return nil, false
	}
	// 2. 系列键表；任一已播剧集的系列行缺失 → 组无法确定，回落。
	needSeries := map[int64]bool{}
	for _, r := range played {
		if r.ItemType == "episode" && r.SeriesID != nil {
			needSeries[*r.SeriesID] = true
		}
	}
	skm, err := s.seriesKeyMap(ctx, needSeries)
	if err != nil {
		return nil, false
	}
	for _, r := range played {
		if r.ItemType == "episode" && r.SeriesID != nil {
			if _, ok := skm[*r.SeriesID]; !ok {
				return nil, false
			}
		}
	}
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
		sibs, err := s.playedSiblings(ctx, r, skm, where, baseArgs)
		if err != nil {
			return nil, false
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
		return nil, false
	}
	keptSet := map[int64]bool{}
	for _, id := range kept {
		keptSet[id] = true
	}
	var playedSeq []int64
	for _, r := range played {
		if keptSet[r.ID] {
			playedSeq = append(playedSeq, r.ID)
		}
	}
	if len(playedSeq) < start+limit {
		return nil, false
	}
	if len(playedSeq) == start+limit {
		// 页恰贴满已播段：HasMore 恒 true 的前提是段外还有主
		// 记录。旧门控在此一律回落——单已播用户 Limit=1 轮询
		// （生产用户 63 只有 1 条已播，2026-12-16 晚高峰两条
		// 2.5–3.0s）正落此格、全库排序。段外任一候选行必属
		// 已播组之外的组（同组行已全量并入 union），其组主
		// 记录必在段外，故 EXISTS 一行即证 HasMore；查不到或
		// 查询失败回落原分支，结果逐字不变。
		unionIDs := make([]int64, 0, len(union))
		for _, r := range union {
			unionIDs = append(unionIDs, r.ID)
		}
		ea := &sibArgs{args: append([]any(nil), baseArgs...)}
		var more bool
		if err := s.store.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM emby_items i WHERE `+where+
				` AND i.id <> ALL(`+ea.ph(unionIDs)+`))`,
			ea.args...).Scan(&more); err != nil || !more {
			return nil, false
		}
	}
	return playedSeq[start : start+limit], true
}
