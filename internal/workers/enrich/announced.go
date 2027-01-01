package enrich

// 未播出集占位行（日历数据落地 W5，方案 §5）：
//
// AnnouncedPlaceholderRecovery 每 30 分钟（janitor round%30）跑一
// 轮：对 2024–2026 年有 tmdb_id 的剧，按 series 行 id 水位取 50
// 部，用 TMDB 季载荷比对本地已播出集，对未来 90 天内（今天起，
// 含两端）未播出的集建占位行（is_announced=true）。已播出但本地
// 无行的集不建（Q1 定版）；S00 不建；无 tmdb_id 的剧不建（Q3
// 缺口另立身份决议单）。
//
// 占位行自带 identity_bound/has_identity（过身份门进日历，见
// §4.1 核查）、enrich_status='done'（文字元数据建行时已取全，不进
// 常规认领；海报／背景图建行时从父级抄，TMDB 未播出集无剧照可取）、
// guid 形如 announced:tmdb:<TMDB 单集 id>（TMDB 单集 id 全局唯一，
// 文件 guid 永不取此形）。
//
// 转正（方案 §5.5，建后合并）：扫描正常建真实行后，processOne
// 末尾（scan 侧）与本轮对账（reconcileAnnounced，竞态兜底）把
// 同（series，季，集，库）的占位行合并进真实行（merged_into_id
// ＋软删），并把占位行的 premiere_date/tmdb_id 按 COALESCE 补
// 给真实行（仅当真实行缺失时）。终态只剩一行，无双行。
//
// 开关 enrich_announced_placeholder 默认关；水位键
// announced_placeholder_max_id 走 series 行 id；水位走到表尾
// （本轮候选 0 条）时置 0 重跑，形成持续刷新循环（新季开播、
// 新集定档靠重扫接上；重扫多命中 TMDB 30 天磁盘缓存）。

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// announcedPlaceholderKey 是占位行建行水位键（series 行 id）。
const announcedPlaceholderKey = "announced_placeholder_max_id"

// announcedPlaceholderBatch 是单轮建行剧数上限。
const announcedPlaceholderBatch = 50

// announcedPlaceholderWindowDays 是建行窗口：今天起未来 90 天内。
const announcedPlaceholderWindowDays = 90

// announcedMin/MaxProductionYear 是首期建行剧的 production_year 范围
// （Q1 定版：优先 2024–2026 年有 tmdb_id 的剧）。
const announcedMinProductionYear = 2024
const announcedMaxProductionYear = 2026

// announcedReconcileBatch 是单轮对账合并上限。
const announcedReconcileBatch = 500

// announcedSeries 是建行候选剧（一行 series）。
type announcedSeries struct {
	id        int64
	libraryID int64
	name      string
	sortName  string
	tmdbID    string
}

// announcedEpisode 是季载荷里一集的建行候选。
type announcedEpisode struct {
	TMDBID   int64
	Name     string
	Overview string
	Season   int
	Episode  int
	AirDate  time.Time
}

// announcedGuid 是占位行 guid：announced:tmdb:<TMDB 单集 id>。
func announcedGuid(tmdbEpisodeID int64) string {
	return fmt.Sprintf("announced:tmdb:%d", tmdbEpisodeID)
}

// announcedTodayAt 把任意时刻换算为 Asia/Shanghai 墙钟的当天零点
// （产品口径的“今天”；日历按 premiere_date + 8h 分组，前端按用户
// 浏览器日期）。生产 worker 容器是 UTC，time.Now() 的日期每天约
// 16 小时比上海晚一天——直接用它会把已是上海昨天的集误判进未来
// 90 天窗口。时区库不可用时回退本地时间（与 calendarMonthBounds
// 同口径）。
func announcedTodayAt(now time.Time) time.Time {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.Local
	}
	n := now.In(loc)
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc)
}

// announcedInWindow 判断播出日是否落在 [今天， 今天+90天]（按日
// 期比，含两端；时分丢弃）。
func announcedInWindow(air, today time.Time) bool {
	day := func(t time.Time) string { return t.Format("2006-01-02") }
	return day(air) >= day(today) && day(air) <= day(today.AddDate(0, 0, announcedPlaceholderWindowDays))
}

// announcedSeasonsToCheck 从剧详情载荷（seasons 数组＋
// next_episode_to_air）与本地已有季集合算出要拉季载荷的季号
// （升序）：S00 永不查；满足任一即查——季 air_date 为空、季
// air_date 在近一年内（今天-365 天起）、该季是 next 所在季、
// 该季有本地行（季行或集行）。
func announcedSeasonsToCheck(details map[string]any, localSeasons map[int]bool, today time.Time) []int {
	nextSeason := 0
	if ne, ok := details["next_episode_to_air"].(map[string]any); ok {
		if s, ok := ne["season_number"].(float64); ok {
			nextSeason = int(s)
		}
	}
	cutoff := today.AddDate(0, 0, -365).Format("2006-01-02")
	seen := map[int]bool{}
	var out []int
	add := func(n int) {
		if n == 0 || seen[n] {
			return
		}
		seen[n] = true
		out = append(out, n)
	}
	// 本地已有季必查（兜底：播出中途季、air_date 滞后等）。
	for s := range localSeasons {
		add(s)
	}
	if seasons, ok := details["seasons"].([]any); ok {
		for _, v := range seasons {
			m, ok := v.(map[string]any)
			if !ok {
				continue
			}
			n, _ := m["season_number"].(float64)
			season := int(n)
			if season == 0 {
				continue
			}
			air, _ := m["air_date"].(string)
			air = strings.TrimSpace(air)
			if air == "" || air >= cutoff || season == nextSeason {
				add(season)
			}
		}
	}
	// 升序稳定输出。
	sort.Ints(out)
	return out
}

// announcedEpisodesToBuild 从一季的集载荷算出要建行的集：air_date
// 合法（复用 tmdb.EpisodeAirDate 的严格口径）且落在未来 90 天
// 窗口内、本地无同（季，集）行、集号非空。名空时用“第 N 集”。
func announcedEpisodesToBuild(seasonEps []any, season int, existing map[int]bool, today time.Time) []announcedEpisode {
	var out []announcedEpisode
	for _, v := range seasonEps {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		epNum, _ := m["episode_number"].(float64)
		ep := int(epNum)
		if ep <= 0 || existing[ep] {
			continue
		}
		air := tmdb.EpisodeAirDate(m)
		if air == nil || !announcedInWindow(*air, today) {
			continue
		}
		id, _ := m["id"].(float64)
		if id <= 0 {
			continue
		}
		name, _ := m["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			name = fmt.Sprintf("第 %d 集", ep)
		}
		overview, _ := m["overview"].(string)
		out = append(out, announcedEpisode{
			TMDBID:   int64(id),
			Name:     name,
			Overview: overview,
			Season:   season,
			Episode:  ep,
			AirDate:  *air,
		})
	}
	return out
}

// ensureAnnouncedColumn 幂等建 is_announced 列（与迁移文件逐字
// 同步；失败只记日志，不挡 janitor——读侧 SQL 在该列缺失时会
// 报错重试，建行与对账在列就绪后下一轮接上）。
func (e *Env) ensureAnnouncedColumn(ctx context.Context) {
	if e.Pool == nil {
		return
	}
	// 列已存在时预检跳过 ALTER TABLE（此函数在 janitor 周期路径上
	// 也会被调，旧实现对 emby_items 每轮取一次表锁）。
	if _, err := dbx.EnsureColumns(ctx, e.Pool, "emby_items", []string{"is_announced"}, `
		ALTER TABLE emby_items
		ADD COLUMN IF NOT EXISTS is_announced boolean NOT NULL DEFAULT false`); err != nil {
		e.Log.Error("announced ensure 列失败", "error", err)
	}
}

// AnnouncedPlaceholderRecovery 是占位行建行工人入口：建行＋对账，
// 返回本轮新建占位行数。开关关、TMDB 未配、Env 不完整时返回 0。
func (e *Env) AnnouncedPlaceholderRecovery(ctx context.Context) int {
	if e.Pool == nil || e.Sys == nil || e.Tuning == nil || e.TMDB == nil {
		return 0
	}
	if !e.Tuning.Flag(ctx, "enrich_announced_placeholder") {
		return 0
	}
	e.ensureAnnouncedColumn(ctx)
	built := e.buildAnnouncedPlaceholders(ctx)
	// 对账与建行无关（扫建行交错的双行），每轮都跑。
	if n := e.reconcileAnnounced(ctx); n > 0 {
		e.Log.Info("announced 对账合并", "n", n)
	}
	return built
}

// buildAnnouncedPlaceholders 按水位取 50 部候选剧逐部建行，返回
// 新建占位行数；水位走到表尾时置 0 重跑。
func (e *Env) buildAnnouncedPlaceholders(ctx context.Context) int {
	var watermark int64
	if raw, err := e.Sys.Get(ctx, announcedPlaceholderKey, "0"); err == nil {
		watermark, _ = strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	}
	rows, err := e.Pool.Query(ctx, `
		SELECT id, COALESCE(library_id, 0), COALESCE(name, ''), COALESCE(sort_name, ''), COALESCE(tmdb_id, '')
		FROM emby_items
		WHERE id > $1 AND item_type = 'series' AND deleted_at IS NULL
		  AND merged_into_id IS NULL
		  AND tmdb_id IS NOT NULL AND btrim(tmdb_id) <> ''
		  AND production_year BETWEEN $2 AND $3
		ORDER BY id ASC LIMIT $4`,
		watermark, announcedMinProductionYear, announcedMaxProductionYear, announcedPlaceholderBatch)
	if err != nil {
		e.Log.Error("announced 候选剧查询失败", "error", err)
		return 0
	}
	var cands []announcedSeries
	for rows.Next() {
		var c announcedSeries
		if err := rows.Scan(&c.id, &c.libraryID, &c.name, &c.sortName, &c.tmdbID); err != nil {
			rows.Close()
			e.Log.Error("announced 候选剧读取失败", "error", err)
			return 0
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		e.Log.Error("announced 候选剧读取失败", "error", err)
		return 0
	}
	if len(cands) == 0 {
		// 走到底：水位置 0，下一轮从头重扫（持续刷新）。
		if watermark != 0 {
			if err := e.Sys.Set(ctx, announcedPlaceholderKey, "0",
				"未播出集占位行建行水位（enrich janitor，0=重扫）"); err != nil {
				e.Log.Error("announced 水位复位失败", "error", err)
			}
		}
		return 0
	}
	// “今天”按 Asia/Shanghai 墙钟取（announcedTodayAt）：容器跑 UTC，
	// time.Now() 的日期每天约 16 小时比上海晚一天，直接用会把已是
	// 上海昨天的集误判进窗口。
	today := announcedTodayAt(time.Now())
	built := 0
	for _, c := range cands {
		built += e.buildAnnouncedForSeries(ctx, c, today)
	}
	lastID := cands[len(cands)-1].id
	if err := e.Sys.Set(ctx, announcedPlaceholderKey, strconv.FormatInt(lastID, 10),
		"未播出集占位行建行水位（enrich janitor）"); err != nil {
		e.Log.Error("announced 水位推进失败", "error", err)
	}
	return built
}

// buildAnnouncedForSeries 对一部剧建占位行：拉剧详情→算待查季→
// 逐季拉集载荷→比对本地行→插入。单部剧任何一步出错只跳过该
// 剧，不影响同轮其它剧。
func (e *Env) buildAnnouncedForSeries(ctx context.Context, c announcedSeries, today time.Time) int {
	details, err := e.TMDB.Details(ctx, c.tmdbID, "series")
	if err != nil {
		e.Log.Warn("announced 剧详情失败", "series_id", c.id, "tmdb_id", c.tmdbID, "error", err)
		return 0
	}
	// 本地季/集快照：季行 id（供 parent_id）、本地集号集、本地季集。
	seasonRows := map[int]int64{}
	localEpisodes := map[int]map[int]bool{}
	localSeasons := map[int]bool{}
	rows, err := e.Pool.Query(ctx, `
		SELECT id, season_number FROM emby_items
		WHERE series_id = $1 AND item_type = 'season' AND deleted_at IS NULL
		  AND merged_into_id IS NULL AND season_number IS NOT NULL`,
		c.id)
	if err == nil {
		for rows.Next() {
			var id, season int64
			if err := rows.Scan(&id, &season); err == nil && season != 0 {
				seasonRows[int(season)] = id
				localSeasons[int(season)] = true
			}
		}
		rows.Close()
	}
	rows, err = e.Pool.Query(ctx, `
		SELECT season_number, episode_number FROM emby_items
		WHERE series_id = $1 AND item_type = 'episode' AND deleted_at IS NULL
		  AND merged_into_id IS NULL
		  AND season_number IS NOT NULL AND episode_number IS NOT NULL`,
		c.id)
	if err == nil {
		for rows.Next() {
			var season, ep int64
			if err := rows.Scan(&season, &ep); err == nil {
				if localEpisodes[int(season)] == nil {
					localEpisodes[int(season)] = map[int]bool{}
				}
				localEpisodes[int(season)][int(ep)] = true
				localSeasons[int(season)] = true
			}
		}
		rows.Close()
	}
	sortName := c.sortName
	if sortName == "" {
		sortName = c.name
	}
	built := 0
	for _, season := range announcedSeasonsToCheck(details, localSeasons, today) {
		eps, err := e.TMDB.SeasonEpisodes(ctx, c.tmdbID, season)
		if err != nil {
			e.Log.Warn("announced 季载荷失败", "series_id", c.id, "season", season, "error", err)
			continue
		}
		for _, ep := range announcedEpisodesToBuild(eps, season, localEpisodes[season], today) {
			if e.insertAnnouncedEpisode(ctx, c, seasonRows[season], sortName, ep) {
				built++
			}
		}
	}
	return built
}

// insertAnnouncedEpisode 单条插入占位行；NOT EXISTS 守卫保证同
// （series，季，集）只建一次（语句级原子，重跑不重复）。
func (e *Env) insertAnnouncedEpisode(ctx context.Context, c announcedSeries, parentID int64, sortName string, ep announcedEpisode) bool {
	var parent any
	if parentID != 0 {
		parent = parentID
	}
	tag, err := e.Pool.Exec(ctx, `
		INSERT INTO emby_items
			(guid, library_id, item_type, name, sort_name, overview,
			 production_year, premiere_date, season_number, episode_number,
			 series_id, parent_id, tmdb_id, metadata_source,
			 identity_bound, has_identity, is_hidden, is_announced,
			 enrich_status, date_added, date_modified, pinyin_full, pinyin_initials,
			 pinyin_initials_variants,
			 poster_path, primary_image_url, backdrop_path, backdrop_image_url)
		SELECT $1, $2, 'episode', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 'tmdb',
			true, true, false, true, 'done', NOW(), NOW(), $13, $14, $15,
			COALESCE(NULLIF(season.poster_path, ''), NULLIF(series.poster_path, '')),
			COALESCE(NULLIF(season.primary_image_url, ''), NULLIF(series.primary_image_url, '')),
			COALESCE(NULLIF(season.backdrop_path, ''), NULLIF(series.backdrop_path, '')),
			COALESCE(NULLIF(season.backdrop_image_url, ''), NULLIF(series.backdrop_image_url, ''))
		FROM (SELECT 1) AS dummy
		LEFT JOIN emby_items season
		  ON season.id = $11 AND season.deleted_at IS NULL AND season.merged_into_id IS NULL
		LEFT JOIN emby_items series
		  ON series.id = $10 AND series.deleted_at IS NULL AND series.merged_into_id IS NULL
		WHERE NOT EXISTS (
			SELECT 1 FROM emby_items
			WHERE series_id = $10 AND season_number = $8 AND episode_number = $9
			  AND deleted_at IS NULL AND merged_into_id IS NULL
		)`,
		announcedGuid(ep.TMDBID), c.libraryID, ep.Name, sortName, ep.Overview,
		ep.AirDate.Year(), ep.AirDate, ep.Season, ep.Episode, c.id, parent,
		strconv.FormatInt(ep.TMDBID, 10),
		pinyin.Full(ep.Name), pinyin.Initials(ep.Name),
		pinyin.InitialsVariants(ep.Name))
	if err != nil {
		e.Log.Warn("announced 占位行插入失败", "series_id", c.id, "season", ep.Season, "episode", ep.Episode, "error", err)
		return false
	}
	return tag.RowsAffected() > 0
}

// reconcileAnnounced 是建后对账：把与真实行同（series，季，集，
// 库）的占位行合并进真实行（merged_into_id＋软删），并把占位
// 行的 premiere_date/tmdb_id 按 COALESCE 补给真实行（仅当真
// 实缺失时）。返回合并对数。
func (e *Env) reconcileAnnounced(ctx context.Context) int {
	rows, err := e.Pool.Query(ctx, `
		WITH pairs AS (
			SELECT ph.id AS ph_id, real.id AS real_id,
				ph.premiere_date AS ph_prem, ph.tmdb_id AS ph_tmdb
			FROM emby_items ph
			JOIN emby_items real
			  ON real.series_id = ph.series_id
			 AND real.season_number = ph.season_number
			 AND real.episode_number = ph.episode_number
			 AND real.library_id IS NOT DISTINCT FROM ph.library_id
			 AND real.id <> ph.id
			WHERE ph.is_announced IS TRUE AND ph.item_type = 'episode'
			  AND ph.deleted_at IS NULL AND ph.merged_into_id IS NULL
			  AND real.is_announced IS NOT TRUE AND real.item_type = 'episode'
			  AND real.deleted_at IS NULL AND real.merged_into_id IS NULL
			LIMIT $1
		)
		UPDATE emby_items ph
		SET merged_into_id = pairs.real_id, deleted_at = NOW()
		FROM pairs WHERE ph.id = pairs.ph_id
		RETURNING pairs.ph_id, pairs.real_id, pairs.ph_prem, pairs.ph_tmdb`,
		announcedReconcileBatch)
	if err != nil {
		e.Log.Error("announced 对账查询失败", "error", err)
		return 0
	}
	type pair struct {
		phID, realID int64
		prem         *time.Time
		tmdbID       *string
	}
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.phID, &p.realID, &p.prem, &p.tmdbID); err != nil {
			rows.Close()
			e.Log.Error("announced 对账读取失败", "error", err)
			return 0
		}
		pairs = append(pairs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		e.Log.Error("announced 对账读取失败", "error", err)
		return 0
	}
	for _, p := range pairs {
		if _, err := e.Pool.Exec(ctx, `
			UPDATE emby_items
			SET premiere_date = COALESCE(premiere_date, $2),
				tmdb_id = COALESCE(NULLIF(btrim(tmdb_id), ''), $3)
			WHERE id = $1`,
			p.realID, p.prem, strPtrOrNil(p.tmdbID)); err != nil {
			e.Log.Warn("announced 对账补字段失败", "real_id", p.realID, "error", err)
		}
	}
	return len(pairs)
}

func strPtrOrNil(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}
