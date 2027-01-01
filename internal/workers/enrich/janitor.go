package enrich

// janitor.go 对应 enrich_worker 的 janitor 环：租约回收（claim.go）、
// none/failed 定时回捞、P5 field_refill 回捞、奇偶归一（写库触发 + 巡检）、
// fake_done / merged_pending / dirty_done 巡检、图片补下载、BlurHash 补算、
// 启动 _suppress_flood。Drive 分享巡检不在 S2 范围（D-S2-6 只留调用位）；
// stage_stats Redis 发布无 Go 侧 Redis 客户端，跳过（D-S2-16）。

import (
	"context"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/episodestill"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// ---------- 奇偶双倍编号归一 ----------

var (
	parityMu   sync.Mutex
	parityDone = map[[2]int64]bool{}
)

func parityMark(key [2]int64) bool {
	parityMu.Lock()
	defer parityMu.Unlock()
	if parityDone[key] {
		return false
	}
	if len(parityDone) >= 5000 {
		parityDone = map[[2]int64]bool{}
	}
	parityDone[key] = true
	return true
}

func parityUnmark(key [2]int64) {
	parityMu.Lock()
	delete(parityDone, key)
	parityMu.Unlock()
}

// maybeParityRenumberSeason 对应 _maybe_parity_renumber_season（写库触发点）。
// 异常时清掉 DONE 标记以便下轮重试（与 Python apply 侧兜底同口径）。
func (e *Env) maybeParityRenumberSeason(ctx context.Context, q Querier, it *Item) {
	defer func() {
		if recover() != nil {
			if sid, sno := it.Int("series_id"), it.Int("season_number"); sid != 0 {
				parityUnmark([2]int64{sid, sno})
			}
		}
	}()
	sid, sno := it.Int("series_id"), it.Int("season_number")
	if sid == 0 || it.Get("season_number") == nil {
		return
	}
	_, _ = e.parityRenumberSeason(ctx, q, sid, sno)
}

// parityRenumberSeason 归一本体（巡检与写库共用）。返回是否执行了归一。
func (e *Env) parityRenumberSeason(ctx context.Context, q Querier, seriesID, seasonNo int64) (bool, error) {
	key := [2]int64{seriesID, seasonNo}
	if !parityMark(key) {
		return false, nil
	}
	series, err := LoadItem(ctx, q, seriesID)
	if err != nil || series == nil {
		return false, nil
	}
	tmdbID := strings.TrimSpace(series.Str("tmdb_id"))
	if tmdbID == "" {
		return false, nil
	}
	eps, err := e.TMDB.SeasonEpisodes(ctx, tmdbID, int(seasonNo))
	if err != nil || len(eps) == 0 {
		return false, nil
	}
	tmdbNums := map[int64]bool{}
	for _, ep := range eps {
		epm, _ := ep.(map[string]any)
		if v := anyInt(epm["episode_number"]); v != nil {
			tmdbNums[int64(*v)] = true
		}
	}
	n := int64(len(tmdbNums))
	if n <= 0 {
		return false, nil
	}
	rows, err := q.Query(ctx, `
		SELECT id, episode_number, COALESCE(duration_ticks,0),
		       COALESCE(metadata_runtime_ticks,0)
		FROM emby_items
		WHERE item_type='episode' AND series_id=$1 AND season_number=$2
		  AND deleted_at IS NULL AND merged_into_id IS NULL
		  AND episode_number IS NOT NULL`, seriesID, seasonNo)
	if err != nil {
		return false, err
	}
	type sib struct {
		id, num, dur, ref int64
	}
	var sibs []sib
	seen := map[int64]bool{}
	dup := false
	for rows.Next() {
		var s sib
		if err := rows.Scan(&s.id, &s.num, &s.dur, &s.ref); err != nil {
			rows.Close()
			return false, err
		}
		if seen[s.num] {
			dup = true
		}
		seen[s.num] = true
		sibs = append(sibs, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if dup {
		return false, nil
	}
	cnt := int64(len(sibs))
	localEvenHalf := cnt > 0
	for i := int64(1); i <= cnt; i++ {
		if !seen[2*i] {
			localEvenHalf = false
			break
		}
	}
	tmdbFullSeq := true
	for i := int64(1); i <= 2*cnt; i++ {
		if !tmdbNums[i] {
			tmdbFullSeq = false
			break
		}
	}
	applyRenumber := func(path, evidence string) (bool, error) {
		sort.Slice(sibs, func(a, b int) bool { return sibs[a].num < sibs[b].num })
		e.Log.Info("[parity-renumber] 奇偶双倍编号归一", "path", path,
			"series_id", seriesID, "season", seasonNo, "tmdb", tmdbID,
			"n", cnt, "evidence", evidence)
		for idx, s := range sibs {
			e.Log.Info("[parity-renumber] 集号归一", "item_id", s.id,
				"from", s.num, "to", idx+1)
			if _, err := q.Exec(ctx, `
				UPDATE emby_items SET episode_number=$1 WHERE id=$2`,
				int64(idx+1), s.id); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	// 路径 A：TMDB 集数 == 可见行数且集号恰为偶数列
	if cnt == n && localEvenHalf {
		return applyRenumber("A", "")
	}
	// 路径 B：TMDB 集数 == 2×行数 + 时长证据
	if cnt >= 2 && n == 2*cnt && tmdbFullSeq && localEvenHalf {
		var pairs [][2]int64
		for _, s := range sibs {
			if s.dur > 0 && s.ref > 0 {
				pairs = append(pairs, [2]int64{s.dur, s.ref})
			}
		}
		nc := int64(len(pairs))
		if nc >= 3 && nc*2 >= cnt {
			hit := int64(0)
			for _, p := range pairs {
				if p[0]*2 >= p[1]*3 {
					hit++
				}
			}
			if hit*3 >= nc*2 {
				return applyRenumber("B", "duration")
			}
		}
		return false, nil
	}
	return false, nil
}

// ParityPatrolRescue 对应 parity_patrol_rescue：预筛偶数列季、逐季强制重判。
func (e *Env) ParityPatrolRescue(ctx context.Context) int {
	rows, err := e.Pool.Query(ctx, `
		SELECT series_id, season_number
		FROM emby_items
		WHERE item_type='episode' AND deleted_at IS NULL
		  AND merged_into_id IS NULL AND series_id IS NOT NULL
		  AND season_number IS NOT NULL AND episode_number IS NOT NULL
		GROUP BY series_id, season_number
		HAVING COUNT(*) >= 2
		   AND COUNT(DISTINCT episode_number) = COUNT(*)
		   AND MIN(episode_number) = 2
		   AND MAX(episode_number) = 2 * COUNT(*)
		   AND SUM(episode_number) = COUNT(*) * (COUNT(*) + 1)
		   AND bool_and(episode_number % 2 = 0)
		LIMIT 200`)
	if err != nil {
		return 0
	}
	var seasons [][2]int64
	for rows.Next() {
		var s, n int64
		if err := rows.Scan(&s, &n); err == nil {
			seasons = append(seasons, [2]int64{s, n})
		}
	}
	rows.Close()
	done := 0
	for _, sn := range seasons {
		parityUnmark(sn)
		ok, err := e.parityRenumberSeason(ctx, e.Pool, sn[0], sn[1])
		if err == nil && ok {
			done++
		}
	}
	return done
}

// ---------- 假完成 / 合并副本巡检 ----------

// FakeDonePatrol 对应 fake_done_patrol。
func (e *Env) FakeDonePatrol(ctx context.Context) int {
	tag, err := e.Pool.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_attempts=0,
			enrich_next_retry_at=NULL, enrich_priority=50
		WHERE id IN (
			SELECT id FROM emby_items
			WHERE enrich_status='done' AND last_scraped_at IS NULL
			  AND item_type IN ('series','movie')
			  AND deleted_at IS NULL AND merged_into_id IS NULL
			  AND metadata_locked IS NOT TRUE AND manual_unbound IS NOT TRUE
			ORDER BY id ASC LIMIT 1000)`)
	if err != nil {
		return 0
	}
	return int(tag.RowsAffected())
}

// MergedPendingPatrol 对应 merged_pending_patrol。
func (e *Env) MergedPendingPatrol(ctx context.Context) int {
	tag, err := e.Pool.Exec(ctx, `
		UPDATE emby_items SET enrich_status='done'
		WHERE id IN (
			SELECT id FROM emby_items
			WHERE merged_into_id IS NOT NULL AND enrich_status='pending'
			ORDER BY id ASC LIMIT 2000)`)
	if err != nil {
		return 0
	}
	return int(tag.RowsAffected())
}

// ---------- 干净度巡检 ----------

// DirtyDonePatrol 对应 dirty_done_patrol：候选逐行拉 details 复核。
func (e *Env) DirtyDonePatrol(ctx context.Context) (int, int) {
	if !e.Tuning.Flag(ctx, "enrich_dirty_done_patrol") {
		return 0, 0
	}
	rows, err := e.Pool.Query(ctx, `
		SELECT id FROM emby_items
		WHERE enrich_status='done' AND item_type IN ('series','movie')
		  AND deleted_at IS NULL AND merged_into_id IS NULL
		  AND metadata_locked IS NOT TRUE AND manual_unbound IS NOT TRUE
		  AND (COALESCE(file_fingerprint, '') <> '' OR repair_requested_at IS NOT NULL)
		  AND (last_scraped_at IS NULL
		       OR last_scraped_at <= now() - interval '7 days'
		       OR repair_requested_at IS NOT NULL)
		ORDER BY last_scraped_at ASC NULLS FIRST, id ASC LIMIT 200`)
	if err != nil {
		return 0, 0
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	configured := e.TMDB.Configured(ctx)
	scanned, requeued := 0, 0
	for _, id := range ids {
		it, err := LoadItem(ctx, e.Pool, id)
		if err != nil || it == nil {
			continue
		}
		scanned++
		kind := itemKind(it.Str("item_type"))
		hasPoster := it.PosterPath() != "" || it.PrimaryImageURL() != ""
		reason := ""
		clearTmdb := false
		if tid := strings.TrimSpace(it.Str("tmdb_id")); tid != "" && configured {
			details, derr := e.TMDB.Details(ctx, tid, kind)
			if derr != nil || details == nil {
				continue // 瞬态/异常跳过
			}
			if r := tmdb.BindingRejectReason(details, kind, KnownItemYear(it)); r != "" {
				reason = "bind_" + r
				clearTmdb = true
			} else if mStr(details, "poster_path") == "" && !hasPoster {
				reason = "no_poster"
			}
		} else if tid == "" {
			if !hasPoster {
				reason = "no_tmdb_no_poster"
			} else {
				reason = "no_tmdb"
			}
		} else if !hasPoster {
			// TMDB 未配置：只判 no_poster（按条目自身图）
			reason = "no_poster"
		}
		if reason == "" {
			continue
		}
		sets := `enrich_status='pending', enrich_attempts=0,
			enrich_next_retry_at=now(), enrich_priority=50`
		args := []any{id}
		if clearTmdb {
			sets += `, tmdb_id=NULL`
		}
		if _, err := e.Pool.Exec(ctx,
			`UPDATE emby_items SET `+sets+` WHERE id=$1`, args...); err == nil {
			requeued++
			e.Log.Info("enrich 干净度巡检翻回", "id", id, "reason", reason)
		}
	}
	return scanned, requeued
}

// ---------- 图片补下载 / BlurHash 补算 ----------

var (
	imageCooldownMu sync.Mutex
	imageCooldown   = map[int64]time.Time{}
)

func imageInCooldown(id int64) bool {
	imageCooldownMu.Lock()
	defer imageCooldownMu.Unlock()
	until, ok := imageCooldown[id]
	return ok && time.Now().Before(until)
}

func imageSetCooldown(id int64) {
	imageCooldownMu.Lock()
	defer imageCooldownMu.Unlock()
	if len(imageCooldown) > 10000 {
		now := time.Now()
		for k, v := range imageCooldown {
			if now.After(v) {
				delete(imageCooldown, k)
			}
		}
	}
	imageCooldown[id] = time.Now().Add(1800 * time.Second)
}

// playSignal 对应 image_backlog 的播放信号门。
func (e *Env) playSignal(ctx context.Context, it *Item) bool {
	signal := func(itemID int64) (bool, error) {
		var has bool
		err := e.Pool.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM emby_user_media_data
				WHERE item_id=$1 AND (played OR playback_position_ticks > 0
					OR play_count > 0))`, itemID).Scan(&has)
		return has, err
	}
	typ := it.Str("item_type")
	switch typ {
	case "series":
		var has bool
		err := e.Pool.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM emby_user_media_data umd
				JOIN emby_items ep ON ep.id = umd.item_id
				WHERE ep.series_id=$1 AND (umd.played
					OR umd.playback_position_ticks > 0 OR umd.play_count > 0))`,
			it.ID()).Scan(&has)
		return err == nil && has
	case "episode", "season":
		sid := it.Int("series_id")
		if sid == 0 {
			return false
		}
		var has bool
		err := e.Pool.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM emby_user_media_data umd
				JOIN emby_items ep ON ep.id = umd.item_id
				WHERE ep.series_id=$1 AND (umd.played
					OR umd.playback_position_ticks > 0 OR umd.play_count > 0))`,
			sid).Scan(&has)
		if err == nil && has {
			return true
		}
		var followed bool
		err = e.Pool.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM emby_series_follows
				WHERE series_item_id=$1 AND status='active')`, sid).Scan(&followed)
		return err == nil && followed
	default:
		has, err := signal(it.ID())
		return err == nil && has
	}
}

// imageBackfillPredicate 是封面补全巡检「图片 URL 有值、本地路径还空」
// 的筛选条件，ImageBacklogPatrol 的 SELECT 与部分索引谓词共用同一份
// 字面量：planner 只有在查询 WHERE 能证明蕴含索引 WHERE 时才会选中
// 部分索引，两处表达式必须逐字一致（大小写、COALESCE 写法都不能变）。
const imageBackfillPredicate = `deleted_at IS NULL AND merged_into_id IS NULL
			  AND ((COALESCE(primary_image_url,'') <> '' AND COALESCE(poster_path,'') = '')
			    OR (COALESCE(backdrop_image_url,'') <> '' AND COALESCE(backdrop_path,'') = ''))`

// imageBackfillIndexDDL 是封面补全巡检的部分索引（只收匹配行；线上
// 41.8 万行里只剩几十条，巡检从主键倒序全表过滤 1.1–1.4s 慢查询变成
// 几十条索引项的 Index Only Scan）。存档见 deploy/migrations/
// 20261225_image_backfill_index.sql，两处须同步。
const imageBackfillIndexDDL = `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_image_backfill
  ON emby_items (id DESC)
  WHERE ` + imageBackfillPredicate

// ensureImageBackfillIndex 幂等建封面补全巡检部分索引（worker 启动
// 时建一次；失败只记日志不挡启动，与其它 ensure 同口径）。
func (e *Env) ensureImageBackfillIndex(ctx context.Context) {
	if e.Pool == nil {
		return
	}
	if _, err := dbx.EnsureIndex(ctx, e.Pool, "idx_item_image_backfill", imageBackfillIndexDDL); err != nil {
		if e.Log != nil {
			e.Log.Error("image_backfill ensure index 失败", "error", err)
		}
	}
}

// ImageBacklogPatrol 对应 image_backlog_patrol。
func (e *Env) ImageBacklogPatrol(ctx context.Context) int {
	if !LocalizeEnabled() || !BackfillEnabled() {
		return 0
	}
	const perRound, chunk, scanCap = 60, 240, 2400
	done, scanned := 0, 0
	var lastID int64 = -1
	for scanned < scanCap && done < perRound {
		pgRows, err := e.Pool.Query(ctx, `
			SELECT id FROM emby_items
			WHERE `+imageBackfillPredicate+`
			  AND ($1 < 0 OR id < $1)
			ORDER BY id DESC LIMIT $2`, lastID, chunk)
		if err != nil {
			break
		}
		var ids []int64
		for pgRows.Next() {
			var id int64
			if err := pgRows.Scan(&id); err == nil {
				ids = append(ids, id)
			}
		}
		pgRows.Close()
		if len(ids) == 0 {
			break
		}
		for _, id := range ids {
			scanned++
			lastID = id
			if done >= perRound || scanned > scanCap {
				break
			}
			if imageInCooldown(id) {
				continue
			}
			imageSetCooldown(id)
			it, err := LoadItem(ctx, e.Pool, id)
			if err != nil || it == nil {
				continue
			}
			if !e.playSignal(ctx, it) {
				continue
			}
			var urls []string
			if it.PrimaryImageURL() != "" {
				urls = append(urls, it.PrimaryImageURL())
			}
			if it.Str("backdrop_image_url") != "" {
				urls = append(urls, it.Str("backdrop_image_url"))
			}
			Prewarm(ctx, urls)
			landed := false
			if it.PosterPath() == "" && it.PrimaryImageURL() != "" {
				if local := Localize(ctx, it.PrimaryImageURL(), false, 1); local != "" {
					it.Set("poster_path", local)
					if h := episodestill.EncodeBlurHashFile(local); h != nil {
						it.Set("poster_blur_hash", *h)
					}
					landed = true
				}
			}
			if it.Str("backdrop_path") == "" && it.Str("backdrop_image_url") != "" {
				if local := Localize(ctx, it.Str("backdrop_image_url"), false, 1); local != "" {
					it.Set("backdrop_path", local)
					if h := episodestill.EncodeBlurHashFile(local); h != nil {
						it.Set("backdrop_blur_hash", *h)
					}
					landed = true
				}
			}
			if landed {
				if err := SaveItem(ctx, e.Pool, it); err == nil {
					done++
				}
			}
		}
	}
	return done
}

// BlurhashPatrol 对应 blurhash_patrol。
func (e *Env) BlurhashPatrol(ctx context.Context) int {
	rows, err := e.Pool.Query(ctx, `
		SELECT id FROM emby_items
		WHERE deleted_at IS NULL AND merged_into_id IS NULL
		  AND ((COALESCE(poster_path,'') <> '' AND poster_blur_hash IS NULL)
		    OR (COALESCE(backdrop_path,'') <> '' AND backdrop_blur_hash IS NULL))
		ORDER BY id DESC LIMIT 60`)
	if err != nil {
		return 0
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	done := 0
	for _, id := range ids {
		it, err := LoadItem(ctx, e.Pool, id)
		if err != nil || it == nil {
			continue
		}
		changed := false
		if it.PosterPath() != "" && it.Get("poster_blur_hash") == nil {
			if h := BlurHashForFile(it.PosterPath()); h != nil {
				it.Set("poster_blur_hash", *h)
				changed = true
			}
		}
		if it.Str("backdrop_path") != "" && it.Get("backdrop_blur_hash") == nil {
			if h := BlurHashForFile(it.Str("backdrop_path")); h != nil {
				it.Set("backdrop_blur_hash", *h)
				changed = true
			}
		}
		if changed {
			if err := SaveItem(ctx, e.Pool, it); err == nil {
				done++
			}
		}
	}
	return done
}

// ---------- none / failed 定时回捞 ----------

var (
	noneEmptyMu    sync.Mutex
	noneEmptyUntil time.Time
)

// invalidateSearchCache 清 TMDB 阴性搜索缓存（回捞配套，best-effort）。
func (e *Env) invalidateSearchCache(ctx context.Context, cands []rescueCand) {
	for _, c := range cands {
		e.TMDB.InvalidateSearch(ctx, c.name, c.year, c.kind)
	}
}

type rescueCand struct {
	id   int64
	name string
	year *int
	kind string
}

func (e *Env) scanRescueCands(ctx context.Context, sql string, args ...any) []rescueCand {
	rows, err := e.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []rescueCand
	for rows.Next() {
		var c rescueCand
		var y *int64
		if err := rows.Scan(&c.id, &c.name, &y, &c.kind); err == nil {
			if y != nil {
				v := int(*y)
				c.year = &v
			}
			out = append(out, c)
		}
	}
	return out
}

// NoneRescue 对应 enrich_none_auto_reschedule。
// 2026-12-28 生产证据修：旧谓词把 enrich_next_retry_at IS NULL
// 当立即到期，而 apply 的 done 分支会把 next_retry 清空——
// none 行被 janitor 每轮回捞、轮数冲到 2892。现口径：常规轮
// 以 next_retry（存量 NULL 行回落 last_scraped_at）为锚、须
// 过周期才捞；长尾轮（>=上限）周期按 30d×2^n 指数退避（封顶
// 365d）且总轮数硬上限为上限+6，超限永久终态。复核门拒绝类
// 在 apply 侧直接记终态（轮数置上限+6），不再回捞。
// 指纹口径与 biz enrich-none-stats 的 reschedulable_now 统一：
// 空串与 NULL 同为「无文件指纹」（COALESCE 后与空串比较），
// 此前 janitor 用 IS NOT NULL 把空串算有指纹、统计侧不算，两边
// 候选集不一致。janitor 其余指纹判定（DirtyDonePatrol /
// SuppressFlood）同此口径。
func (e *Env) NoneRescue(ctx context.Context) int {
	if !e.Tuning.Flag(ctx, "enrich_none_auto_reschedule") {
		return 0
	}
	noneEmptyMu.Lock()
	if time.Now().Before(noneEmptyUntil) {
		noneEmptyMu.Unlock()
		return 0
	}
	noneEmptyMu.Unlock()
	days := e.Tuning.Int(ctx, "enrich_none_reschedule_days")
	maxRounds := e.Tuning.Int(ctx, "enrich_none_max_reschedules")
	longtailDays := e.Tuning.Int(ctx, "enrich_none_longtail_days")
	now := time.Now()
	cutoff := now.AddDate(0, 0, -days)
	// 2026-12-28 生产证据：长尾分支段尾少一个右括号，PG 每轮报 syntax
	// error 被 scanRescueCands 吞掉，回捞从未跑成；补括号后 $3 在扩展
	// 协议下会被推断成 interval，显式 ::timestamp 定参型。真库回归见
	// none_rescue_sql_test.go。
	cands := e.scanRescueCands(ctx, `
		SELECT id, COALESCE(name,''), production_year, item_type
		FROM emby_items
		WHERE enrich_status='done' AND deleted_at IS NULL
		  AND (metadata_source='none' OR metadata_source IS NULL)
		  AND (poster_path IS NULL OR poster_path='')
		  AND (primary_image_url IS NULL OR primary_image_url='')
		  AND tmdb_id IS NULL AND item_type IN ('series','movie')
		  AND (COALESCE(file_fingerprint, '') <> '' OR (item_type='series' AND EXISTS (
			SELECT 1 FROM emby_items c WHERE c.series_id = emby_items.id
			  AND c.item_type='episode' AND c.deleted_at IS NULL
			  AND c.merged_into_id IS NULL AND COALESCE(c.file_fingerprint, '') <> '')))
		  AND merged_into_id IS NULL AND metadata_locked IS NOT TRUE
		  AND manual_unbound IS NOT TRUE
		  AND ((COALESCE(enrich_none_reschedules,0) < $1
		        AND COALESCE(enrich_next_retry_at, last_scraped_at) IS NOT NULL
		        AND COALESCE(enrich_next_retry_at, last_scraped_at) <= $2)
		    OR (COALESCE(enrich_none_reschedules,0) >= $1
		        AND COALESCE(enrich_none_reschedules,0) < $1 + 6
		        AND enrich_next_retry_at IS NOT NULL
		        AND enrich_next_retry_at <= $3::timestamp - make_interval(days =>
		            LEAST(365, $4 * (1 << LEAST(GREATEST(COALESCE(enrich_none_reschedules,0) - $1, 0), 5))))))
		ORDER BY enrich_next_retry_at ASC NULLS FIRST, id ASC LIMIT 2000`,
		maxRounds, cutoff, now, longtailDays)
	if len(cands) == 0 {
		noneEmptyMu.Lock()
		noneEmptyUntil = time.Now().Add(
			time.Duration(envx.IntPlain(os.Getenv("ENRICH_NONE_EMPTY_CACHE_SECONDS"), 600)) * time.Second)
		noneEmptyMu.Unlock()
		return 0
	}
	ids := make([]int64, 0, len(cands))
	for _, c := range cands {
		ids = append(ids, c.id)
	}
	tag, err := e.Pool.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_attempts=0,
			enrich_none_reschedules = COALESCE(enrich_none_reschedules,0)+1,
			enrich_next_retry_at=$1, enrich_priority=50
		WHERE id = ANY($2) AND enrich_status='done'
		  AND deleted_at IS NULL AND merged_into_id IS NULL
		  AND metadata_locked IS NOT TRUE AND manual_unbound IS NOT TRUE`, now, ids)
	if err != nil {
		return 0
	}
	n := int(tag.RowsAffected())
	if n > 0 {
		e.Log.Info("enrich none 定时回捞", "n", n, "days", days, "max_rounds", maxRounds)
		e.invalidateSearchCache(ctx, cands)
	}
	return n
}

// FailedRescue 对应 enrich_failed_auto_reschedule（轮数裸比较，NULL 不捞）。
func (e *Env) FailedRescue(ctx context.Context) int {
	if !e.Tuning.Flag(ctx, "enrich_failed_auto_reschedule") {
		return 0
	}
	days := e.Tuning.Int(ctx, "enrich_failed_reschedule_days")
	maxRounds := e.Tuning.Int(ctx, "enrich_failed_max_reschedules")
	cutoff := time.Now().AddDate(0, 0, -days)
	cands := e.scanRescueCands(ctx, `
		SELECT id, COALESCE(name,''), production_year, item_type
		FROM emby_items
		WHERE enrich_status='failed' AND deleted_at IS NULL
		  AND merged_into_id IS NULL
		  AND enrich_failed_reschedules < $1
		  AND manual_unbound IS NOT TRUE
		  AND (enrich_next_retry_at IS NULL OR enrich_next_retry_at <= $2)
		ORDER BY enrich_next_retry_at ASC NULLS FIRST, id ASC LIMIT 2000`,
		maxRounds, cutoff)
	if len(cands) == 0 {
		return 0
	}
	ids := make([]int64, 0, len(cands))
	for _, c := range cands {
		ids = append(ids, c.id)
	}
	tag, err := e.Pool.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_attempts=0,
			enrich_failed_reschedules = enrich_failed_reschedules+1,
			enrich_next_retry_at=$1, enrich_priority=50
		WHERE id = ANY($2)`, time.Now(), ids)
	if err != nil {
		return 0
	}
	n := int(tag.RowsAffected())
	if n > 0 {
		e.Log.Info("enrich failed 定时回捞", "n", n, "days", days, "max_rounds", maxRounds)
		e.invalidateSearchCache(ctx, cands)
	}
	return n
}

// FieldRefillRecovery 对应 enrich_field_refill_recovery（P5 存量回捞）。
func (e *Env) FieldRefillRecovery(ctx context.Context) int {
	rows, err := e.Pool.Query(ctx, `
		SELECT id FROM emby_libraries
		WHERE upstream_source_ids IS NOT NULL AND upstream_source_ids <> ''
		  AND upstream_source_ids <> '[]'`)
	if err != nil {
		return 0
	}
	var libs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			libs = append(libs, id)
		}
	}
	rows.Close()
	if len(libs) == 0 {
		return 0
	}
	cands := e.scanRescueCands(ctx, `
		SELECT id, COALESCE(name,''), production_year, item_type
		FROM emby_items
		WHERE enrich_status='done' AND deleted_at IS NULL
		  AND merged_into_id IS NULL AND metadata_locked IS NOT TRUE
		  AND manual_unbound IS NOT TRUE AND library_id = ANY($1)
		  AND enrich_field_refill_done IS NOT TRUE
		  AND (metadata_source IS NULL OR metadata_source <> 'none')
		  AND ((tmdb_id IS NOT NULL AND tmdb_id <> '')
		    OR ((CASE WHEN COALESCE(btrim(name),'')<>'' THEN 1 ELSE 0 END)
		      + (CASE WHEN production_year IS NOT NULL THEN 1 ELSE 0 END)
		      + (CASE WHEN COALESCE(btrim(poster_path),'')<>''
		             OR COALESCE(btrim(primary_image_url),'')<>'' THEN 1 ELSE 0 END)) >= 2)
		  AND (overview IS NULL OR btrim(overview)=''
		    OR genres IS NULL OR btrim(genres)=''
		    OR NOT EXISTS (SELECT 1 FROM emby_people p WHERE p.item_id = emby_items.id))
		ORDER BY id ASC LIMIT 2000`, libs)
	if len(cands) == 0 {
		return 0
	}
	ids := make([]int64, 0, len(cands))
	for _, c := range cands {
		ids = append(ids, c.id)
	}
	tag, err := e.Pool.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_attempts=0,
			enrich_next_retry_at=NULL, enrich_priority=-10,
			enrich_field_refill_done=true
		WHERE id = ANY($1)`, ids)
	if err != nil {
		return 0
	}
	n := int(tag.RowsAffected())
	if n > 0 {
		e.Log.Info("enrich P5 存量回捞", "n", n)
		e.invalidateSearchCache(ctx, cands)
	}
	return n
}

// studiosBackfillKey 是 studios 存量回填的 id 水位键
// （system_configs）：只前进不后退，每条候选至多被本通道翻
// 一次；运维把该键置 0 可整表重跑一轮。
const studiosBackfillKey = "studios_backfill_max_id"

// studiosBackfillBatch 是单轮回捞上限（与 FieldRefillRecovery
// 的 2000 同口径）：翻 pending 后由认领批（ENRICH_BATCH）与
// TMDB 客户端限流自然定速，本处不再另造节流。
const studiosBackfillBatch = 2000

// studiosRescueBatch 是自愈腿单轮上限（与主腿 2000 同口径）。
const studiosRescueBatch = 2000

// rescueEatenStudiosFlips 是 studios 回填的自愈腿：翻回水位之下
// 被 SuppressFlood 吃掉的受害行。受害行可精确识别：done +
// studios 空 + 已绑定 + 优先级 -10（回填翻出时打的标记，
// 工人正常处理完会复位为 0）。2026-12-09 实证 1,254 条
// series 残留正是此形——主腿水位已过、永不再翻，不补这
// 条腿只修机理也救不回它们。只翻一次：翻回后工人处理完
// 优先级复位 0，不再符合本腿条件；TMDB 确无公司的行翻一
// 次、处理完同样复位，不循环烧配额。调用方须先修好
// SuppressFlood（跳过 -10/-20），否则翻回又被吃。
func (e *Env) rescueEatenStudiosFlips(ctx context.Context) int {
	cands := e.scanRescueCands(ctx, `
		SELECT id, COALESCE(name,''), production_year, item_type
		FROM emby_items
		WHERE enrich_status='done' AND deleted_at IS NULL
		  AND merged_into_id IS NULL AND metadata_locked IS NOT TRUE
		  AND manual_unbound IS NOT TRUE
		  AND item_type IN ('movie','series')
		  AND tmdb_id IS NOT NULL AND btrim(tmdb_id) <> ''
		  AND (studios IS NULL OR btrim(studios) = '')
		  AND enrich_priority = -10
		ORDER BY id ASC LIMIT $1`, studiosRescueBatch)
	if len(cands) == 0 {
		return 0
	}
	ids := make([]int64, 0, len(cands))
	for _, c := range cands {
		ids = append(ids, c.id)
	}
	tag, err := e.Pool.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_attempts=0,
			enrich_next_retry_at=NULL, enrich_priority=-10
		WHERE id = ANY($1) AND enrich_status='done'
		  AND (studios IS NULL OR btrim(studios)='')`, ids)
	if err != nil {
		return 0
	}
	n := int(tag.RowsAffected())
	if n > 0 {
		e.Log.Info("enrich studios 存量回填自愈（翻回被吃掉的行）", "n", n)
		e.invalidateSearchCache(ctx, cands)
	}
	return n
}

// StudiosBackfillRecovery 是 2026-12-07 播出平台治本的存量
// 回填通道。病根：TMDB production_companies 此前从不落
// studios 列（全站仅 NFO 来源的百余条有值），存量里「有
// tmdb_id、studios 为空」的 done 条目靠本通道按 id 水位分批
// 翻回 pending，让常规 enrich 一轮把公司名只填空写回（详情
// 落库门 detailsNeededFor 已含 studios 缺失；写入 FillStudios）。
// 写回经 SaveItem bump date_modified，facet 同步（janitor 的
// FacetsResyncModified 按 date_modified 水位重扫分类列）随之
// 重建 kind='studio' 的 facet 行，无需另加触发点。
//
// 开关 enrich_studios_backfill 默认关：上线后由运维置 1 触发，
// 按「studios 有值条数 / studio facet 行数」前后计数验收。
// 水位与翻状态同事务提交：TMDB 侧确无公司的条目也只会被翻
// 一次，不会轮轮重捞烧配额；翻状态的 UPDATE 再叠一层
// done+studios 空的守卫，水位万一回退也不会重复翻已入队条目。
// 不动 enrich_field_refill_done（那是字段完整度回填的一次性
// 标记，本通道的候选八成已置 true，借用会漏掉大半存量）。
// 自愈腿（2026-12-09 残留修复）：主腿之前先翻回水位之下被
// SuppressFlood 吃掉的受害行（rescueEatenStudiosFlips，
// done/-10/studios 空可精确识别、只翻一次）；主腿水位不动。
// 另：水位已过、优先级已复位 0 的 stranded 行（工人处理过
// 仍为空），由运维把 studios_backfill_max_id 置 0 重跑一轮
// 兜底（与播出日期回填 #187 同口径），本函数不自动复位
// 水位——TMDB 确无公司的行翻一次即止，不许轮轮重捞。
func (e *Env) StudiosBackfillRecovery(ctx context.Context) int {
	if e.Sys == nil || !e.Tuning.Flag(ctx, "enrich_studios_backfill") {
		return 0
	}
	// 自愈腿先行：翻回水位之下被 SuppressFlood 吃掉的受害行
	// （见 rescueEatenStudiosFlips）；主腿水位不动。
	rescued := e.rescueEatenStudiosFlips(ctx)
	var watermark int64
	if raw, err := e.Sys.Get(ctx, studiosBackfillKey, "0"); err == nil {
		watermark, _ = strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	}
	cands := e.scanRescueCands(ctx, `
		SELECT id, COALESCE(name,''), production_year, item_type
		FROM emby_items
		WHERE id > $1 AND enrich_status='done' AND deleted_at IS NULL
		  AND merged_into_id IS NULL AND metadata_locked IS NOT TRUE
		  AND manual_unbound IS NOT TRUE
		  AND item_type IN ('movie','series')
		  AND tmdb_id IS NOT NULL AND btrim(tmdb_id) <> ''
		  AND (studios IS NULL OR btrim(studios) = '')
		ORDER BY id ASC LIMIT $2`, watermark, studiosBackfillBatch)
	if len(cands) == 0 {
		return rescued
	}
	ids := make([]int64, 0, len(cands))
	for _, c := range cands {
		ids = append(ids, c.id)
	}
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return rescued
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_attempts=0,
			enrich_next_retry_at=NULL, enrich_priority=-10
		WHERE id = ANY($1) AND enrich_status='done'
		  AND (studios IS NULL OR btrim(studios)='')`, ids)
	if err != nil {
		return rescued
	}
	if err := e.Sys.SetTx(ctx, tx, studiosBackfillKey,
		strconv.FormatInt(ids[len(ids)-1], 10),
		"studios 存量回填 id 水位（enrich janitor）"); err != nil {
		return rescued
	}
	if err := tx.Commit(ctx); err != nil {
		return rescued
	}
	n := int(tag.RowsAffected())
	if n > 0 {
		e.Log.Info("enrich studios 存量回填入队", "n", n,
			"watermark", ids[len(ids)-1])
		e.invalidateSearchCache(ctx, cands)
	}
	return rescued + n
}

// networksBackfillKey 是 networks 存量回填的 id 水位键
// （system_configs）：只前进不后退，每条候选至多被本通道翻
// 一次；运维把该键置 0 可整表重跑一轮。
const networksBackfillKey = "networks_backfill_max_id"

// networksBackfillBatch 是单轮回捞上限（与 studios 的 2000
// 同口径）：翻 pending 后由认领批（ENRICH_BATCH）与 TMDB
// 客户端限流自然定速，本处不再另造节流。
const networksBackfillBatch = 2000

// ensureNetworksColumn 幂等建 networks 列（与迁移文件逐字
// 同步；失败只记日志，不挡 janitor——读侧 SQL 在该列缺失时
// 会报错重试，建行与回填在列就绪后下一轮接上）。
func (e *Env) ensureNetworksColumn(ctx context.Context) {
	if e.Pool == nil {
		return
	}
	// 列已存在时预检跳过 ALTER TABLE（不取表锁、不触发慢查询）。
	if _, err := dbx.EnsureColumns(ctx, e.Pool, "emby_items", []string{"networks"}, `
		ALTER TABLE emby_items
		ADD COLUMN IF NOT EXISTS networks text`); err != nil {
		e.Log.Error("networks ensure 列失败", "error", err)
	}
}

// NetworksBackfillRecovery 是 2026-12-09 播出平台 PR-2 的存量
// 回填通道，与 StudiosBackfillRecovery 同构。病根：TMDB
// networks 此前从不落库，存量里「有 tmdb_id、networks 为空」
// 的 done 剧靠本通道按 id 水位分批翻回 pending，让常规
// enrich 一轮把网络名只填空写回（取数决策 wantDetailsForNFO
// 与落库门 detailsNeededFor 均已含 networks 缺失（仅剧）；
// 写入 FillNetworks 与两段式 ApplyFill）。
// 写回经 SaveItem bump date_modified，facet 同步（janitor 的
// FacetsResyncModified 按 date_modified 水位重扫分类列）随之
// 重建 kind='network' 的 facet 行，无需另加触发点。
//
// 只翻剧：电影详情天生无 networks 字段，翻了也白跑。
// 开关 enrich_networks_backfill 默认关：上线后由运维置 1 触发，
// 按「networks 有值条数 / network facet 行数」前后计数验收。
// 水位与翻状态同事务提交：TMDB 侧确无网络的条目也只会被翻
// 一次，不会轮轮重捞烧配额；翻状态的 UPDATE 再叠一层
// done+networks 空的守卫，水位万一回退也不会重复翻已入队条目。
// 不自动复位水位：水位已过、优先级已复位 0 的 stranded 行，
// 由运维把 networks_backfill_max_id 置 0 重跑一轮兜底（与
// studios / 播出日期回填同口径）。
// 无自愈腿：networks 列是新列，不存在水位之下被 SuppressFlood
// 吃掉的旧受害行；翻队统一打 -10，SuppressFlood 已跳过
// -10/-20，不动它。
func (e *Env) NetworksBackfillRecovery(ctx context.Context) int {
	if e.Sys == nil || !e.Tuning.Flag(ctx, "enrich_networks_backfill") {
		return 0
	}
	e.ensureNetworksColumn(ctx)
	var watermark int64
	if raw, err := e.Sys.Get(ctx, networksBackfillKey, "0"); err == nil {
		watermark, _ = strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	}
	cands := e.scanRescueCands(ctx, `
		SELECT id, COALESCE(name,''), production_year, item_type
		FROM emby_items
		WHERE id > $1 AND enrich_status='done' AND deleted_at IS NULL
		  AND merged_into_id IS NULL AND metadata_locked IS NOT TRUE
		  AND manual_unbound IS NOT TRUE
		  AND item_type = 'series'
		  AND tmdb_id IS NOT NULL AND btrim(tmdb_id) <> ''
		  AND (networks IS NULL OR btrim(networks) = '')
		ORDER BY id ASC LIMIT $2`, watermark, networksBackfillBatch)
	if len(cands) == 0 {
		return 0
	}
	ids := make([]int64, 0, len(cands))
	for _, c := range cands {
		ids = append(ids, c.id)
	}
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return 0
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_attempts=0,
			enrich_next_retry_at=NULL, enrich_priority=-10
		WHERE id = ANY($1) AND enrich_status='done'
		  AND (networks IS NULL OR btrim(networks)='')`, ids)
	if err != nil {
		return 0
	}
	if err := e.Sys.SetTx(ctx, tx, networksBackfillKey,
		strconv.FormatInt(ids[len(ids)-1], 10),
		"networks 存量回填 id 水位（enrich janitor）"); err != nil {
		return 0
	}
	if err := tx.Commit(ctx); err != nil {
		return 0
	}
	n := int(tag.RowsAffected())
	if n > 0 {
		e.Log.Info("enrich networks 存量回填入队", "n", n,
			"watermark", ids[len(ids)-1])
		e.invalidateSearchCache(ctx, cands)
	}
	return n
}

// logosBackfillKey 是厂牌 logo 存量回填的 id 水位键
// （system_configs）：只前进不后退，每条候选至多被本通道翻
// 一次；运维把该键置 0 可整表重跑一轮。
const logosBackfillKey = "logos_backfill_max_id"

// logosBackfillBatch 是单轮回捞上限（与 studios/networks 的
// 2000 同口径）：翻 pending 后由认领批（ENRICH_BATCH）与 TMDB
// 客户端限流自然定速，本处不再另造节流。
const logosBackfillBatch = 2000

// ensureLogosColumns 幂等建 studios_logos / networks_logos 列
// （与迁移文件逐字同步；失败只记日志，不挡 janitor——读侧
// SQL 在该列缺失时会报错重试，建行与回填在列就绪后下一轮接上）。
func (e *Env) ensureLogosColumns(ctx context.Context) {
	if e.Pool == nil {
		return
	}
	if _, err := dbx.EnsureColumns(ctx, e.Pool, "emby_items",
		[]string{"studios_logos", "networks_logos"}, `
		ALTER TABLE emby_items
		ADD COLUMN IF NOT EXISTS studios_logos text,
		ADD COLUMN IF NOT EXISTS networks_logos text`); err != nil {
		e.Log.Error("logos ensure 列失败", "error", err)
	}
}

// ensureTvdbIDColumn 幂等建 tvdb_id 列（2026-12-11 TVDB 真查到：
// enrich 认领 SELECT（ItemColumns）与 scan Store（itemColumns）
// 均含 tvdb_id，列未建时认领/加载整轮报错；与 ensureNetworksColumn
// / ensureLogosColumns 同口径，失败只记日志不挡启动；索引由
// biz 侧 ensure 建回）。
func (e *Env) ensureTvdbIDColumn(ctx context.Context) {
	if e.Pool == nil {
		return
	}
	if _, err := dbx.EnsureColumns(ctx, e.Pool, "emby_items", []string{"tvdb_id"}, `
		ALTER TABLE emby_items
		ADD COLUMN IF NOT EXISTS tvdb_id text`); err != nil {
		e.Log.Error("tvdb_id ensure 列失败", "error", err)
	}
}

// ensurePinyinVariantsColumn 幂等建 pinyin_initials_variants 列
// （2027-01-01 多音字变体：enrich 认领 SELECT（ItemColumns）与
// scan Store（itemColumns）均含本列，列未建时认领/加载整轮
// 报错；与 ensureTvdbIDColumn 同口径，失败只记日志不挡启动；
// 索引与存量回填由 biz 侧 deferred DDL 建回/执行）。
func (e *Env) ensurePinyinVariantsColumn(ctx context.Context) {
	if e.Pool == nil {
		return
	}
	if _, err := dbx.EnsureColumns(ctx, e.Pool, "emby_items",
		[]string{"pinyin_initials_variants"}, `
		ALTER TABLE emby_items
		ADD COLUMN IF NOT EXISTS pinyin_initials_variants text`); err != nil {
		e.Log.Error("pinyin_initials_variants ensure 列失败", "error", err)
	}
}

// LogosBackfillRecovery 是 2026-12-09 播出平台 PR-3 的存量
// 回填通道，与 StudiosBackfillRecovery /
// NetworksBackfillRecovery 同构。病根：TMDB logo_path 此前
// 从不落库，存量里「有 tmdb_id、logo 空」的 done 条目靠本
// 通道按 id 水位分批翻回 pending，让常规 enrich 一轮把 logo
// 只填空写回（取数决策 wantDetailsForNFO 与落库门
// detailsNeededFor 均已含 logo 缺失；写入 FillStudiosLogos /
// FillNetworksLogos 与两段式 ApplyFill）。
// 写回经 SaveItem bump date_modified，facet 同步随之重建，
// 无需另加触发点；/Studios 的 logo 映射是读时现算（进程内
// 缓存 60 秒），新写回的 logo 最多一分钟后见效。
//
// 候选：movie/series 且 studios_logos 空，或剧且
// networks_logos 空。电影不认 networks_logos（详情天生无
// networks 字段，翻了也白跑）。开关 enrich_logos_backfill
// 默认关：上线后由运维置 1 触发，按「studios_logos /
// networks_logos 有值条数」前后计数验收。
// 水位与翻状态同事务提交：TMDB 侧确无 logo 的条目也只会被翻
// 一次，不会轮轮重捞烧配额；翻状态的 UPDATE 再叠一层
// done+logo 空的守卫，水位万一回退也不会重复翻已入队条目。
// 不自动复位水位：水位已过、优先级已复位 0 的 stranded 行，
// 由运维把 logos_backfill_max_id 置 0 重跑一轮兜底（与
// studios / networks / 播出日期回填同口径）。
// 无自愈腿：两列是新列，不存在水位之下被 SuppressFlood
// 吃掉的旧受害行；翻队统一打 -10，SuppressFlood 已跳过
// -10/-20，不动它。
func (e *Env) LogosBackfillRecovery(ctx context.Context) int {
	if e.Sys == nil || !e.Tuning.Flag(ctx, "enrich_logos_backfill") {
		return 0
	}
	e.ensureLogosColumns(ctx)
	var watermark int64
	if raw, err := e.Sys.Get(ctx, logosBackfillKey, "0"); err == nil {
		watermark, _ = strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	}
	cands := e.scanRescueCands(ctx, `
		SELECT id, COALESCE(name,''), production_year, item_type
		FROM emby_items
		WHERE id > $1 AND enrich_status='done' AND deleted_at IS NULL
		  AND merged_into_id IS NULL AND metadata_locked IS NOT TRUE
		  AND manual_unbound IS NOT TRUE
		  AND item_type IN ('movie','series')
		  AND tmdb_id IS NOT NULL AND btrim(tmdb_id) <> ''
		  AND ((studios_logos IS NULL OR btrim(studios_logos) = '')
		    OR (item_type = 'series' AND (networks_logos IS NULL OR btrim(networks_logos) = '')))
		ORDER BY id ASC LIMIT $2`, watermark, logosBackfillBatch)
	if len(cands) == 0 {
		return 0
	}
	ids := make([]int64, 0, len(cands))
	for _, c := range cands {
		ids = append(ids, c.id)
	}
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return 0
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_attempts=0,
			enrich_next_retry_at=NULL, enrich_priority=-10
		WHERE id = ANY($1) AND enrich_status='done'
		  AND ((studios_logos IS NULL OR btrim(studios_logos)='')
		    OR (item_type = 'series' AND (networks_logos IS NULL OR btrim(networks_logos)='')))`, ids)
	if err != nil {
		return 0
	}
	if err := e.Sys.SetTx(ctx, tx, logosBackfillKey,
		strconv.FormatInt(ids[len(ids)-1], 10),
		"logos 存量回填 id 水位（enrich janitor）"); err != nil {
		return 0
	}
	if err := tx.Commit(ctx); err != nil {
		return 0
	}
	n := int(tag.RowsAffected())
	if n > 0 {
		e.Log.Info("enrich logos 存量回填入队", "n", n,
			"watermark", ids[len(ids)-1])
		e.invalidateSearchCache(ctx, cands)
	}
	return n
}

// airdateBackfillKey 是播出日期存量回填的 id 水位键
// （system_configs）：只前进不后退；运维把该键置 0 可整表重跑一轮。
const airdateBackfillKey = "airdate_backfill_max_id"

// airdateBackfillBatch 是单轮回捞上限（与 studios 的 2000 同口径）：
// 翻 pending 后由认领批（ENRICH_BATCH）与 TMDB 客户端限流自然定速，
// 本处不再另造节流。
const airdateBackfillBatch = 2000

// airdateSkipped 是回填跳过计数（诊断用，不控流）：四类行
// 首期不翻——缺集号、S00 特别篇、父级剧无 tmdb_id、双倍编号组。
type airdateSkipped struct {
	noEpisodeNumber int64 // 单集缺 episode_number，无法按集号匹配季载荷
	seasonZero      int64 // S00 特别篇，编号与 TMDB 对不上
	noParentTMDB    int64 // 单集父级剧无 tmdb_id，调不了季接口（Q3 缺口）
	doubled         int64 // 双倍编号组（见 AirdateBackfillRecovery 注释）
}

func (s airdateSkipped) total() int64 {
	return s.noEpisodeNumber + s.seasonZero + s.noParentTMDB + s.doubled
}

// airdateSkippedCounts 一次聚合查四类跳过数（尽力口径：
// 查失败返回零值，不挡回填）。四桶按“除该原因外均符合候选”
// 计；no_parent_tmdb 与 doubled 两桶可有少量重叠（同属
// 双倍编号组且父级无 tmdb_id 的行），数字只作诊断。
func (e *Env) airdateSkippedCounts(ctx context.Context) airdateSkipped {
	var out airdateSkipped
	err := e.Pool.QueryRow(ctx, `
		WITH base AS (
		  SELECT id, item_type, episode_number, season_number, series_id
		  FROM emby_items
		  WHERE enrich_status='done' AND deleted_at IS NULL AND merged_into_id IS NULL
		    AND metadata_locked IS NOT TRUE AND manual_unbound IS NOT TRUE
		    AND premiere_date IS NULL
		), doubled AS (
		  SELECT series_id, season_number FROM base
		  WHERE item_type='episode' AND episode_number IS NOT NULL
		    AND series_id IS NOT NULL AND season_number IS NOT NULL
		  GROUP BY series_id, season_number
		  HAVING MIN(episode_number) = 2
		    AND MAX(episode_number) = 2*COUNT(*)
		    AND COUNT(DISTINCT episode_number) = COUNT(*)
		    AND SUM(episode_number % 2) = 0
		)
		SELECT
		  (SELECT COUNT(*) FROM base WHERE item_type='episode' AND episode_number IS NULL),
		  (SELECT COUNT(*) FROM base WHERE item_type='episode' AND episode_number IS NOT NULL AND season_number = 0),
		  (SELECT COUNT(*) FROM base b WHERE b.item_type='episode' AND b.episode_number IS NOT NULL AND b.season_number <> 0
		     AND NOT EXISTS (SELECT 1 FROM emby_items s WHERE s.id = b.series_id AND s.tmdb_id IS NOT NULL AND btrim(s.tmdb_id) <> '')
		     AND (b.series_id, b.season_number) NOT IN (SELECT series_id, season_number FROM doubled)),
		  (SELECT COUNT(*) FROM base b WHERE b.item_type='episode' AND (b.series_id, b.season_number) IN (SELECT series_id, season_number FROM doubled))`,
	).Scan(&out.noEpisodeNumber, &out.seasonZero, &out.noParentTMDB, &out.doubled)
	if err != nil {
		return airdateSkipped{}
	}
	return out
}

// AirdateBackfillRecovery 是 2026-12-09 日历数据落地的存量回填通道
// （W2 单集＋W3 剧/电影首播日期，同扫荡、同水位）。病根：317,151 条
// 单集里 premiere_date 有值的为 0——enrich/scan 两条写路径都只读
// 剧/电影的 first_air_date / release_date，从不读单集 air_date；
// ApplyEpisodeTmdb 取回后也直接丢弃。W1 改后：单集走 fetchEpisodeTMDB
// ＋ApplyEpisodeTmdb 写 air_date，剧/电影走 detailsNeededFor（含
// premiere_date 缺失）＋FillAirDates。本通道按 id 水位分批把缺
// premiere_date 的 done 条目翻回 pending，让常规 enrich 一轮把日期
// 只填空写回（增量与存量同一条代码）。
//
// 候选（单轮 2000）：id > 水位 AND done AND 未删未合并 AND 未锁定
// 未解绑 AND premiere_date IS NULL，且：
//   - 剧/电影：有 tmdb_id（无 tmdb_id 的 2,045 部剧首期接受缺口，
//     身份决议另立单，不在本批翻——翻了也决议不了）；
//   - 单集：episode_number 非空、season_number 非 0（S00 特别篇
//     编号与 TMDB 对不上，跳过）、父级剧有 tmdb_id（无父级 tmdb_id
//     的集调不了季接口，首期接受缺口）、不在双倍编号组（见下）。
//
// 双倍编号组：本地集号恰为偶数列 {2,4,…,2n} 的（剧，季）组——
// parityRenumberSeason 会把这类组重编号；EnrichApply 里写 air_date
// 在重编号之前跑，错号会把别集的日期写错，故整组跳过并计数。
// 奇偶巡检改号后水位置 0 可重跑一轮接上。
//
// 重复组：同一（剧，季，集）多版本行共享播出日期；候选只按 id 水位
// 取 2000，组内其余行一并翻（同组全部行一起写），否则组内 id 较小
// 的行会被水位甩下永不再入队。
//
// 水位与翻状态同事务提交；翻状态的 UPDATE 再叠一层 done＋premiere_date
// 空的守卫，水位万一回退也不会重复翻已入队条目。开关
// enrich_airdate_backfill 默认关：上线后由运维在低峰置 1 触发，
// 按 §4.5 验收计数（单集 ≥243,916、剧 ≥7,500、电影 ≥13,500）验收；
// 与线上 enrich 共用 4/s 限流，开关随时可停，水位断点续跑。
func (e *Env) AirdateBackfillRecovery(ctx context.Context) int {
	if e.Sys == nil || !e.Tuning.Flag(ctx, "enrich_airdate_backfill") {
		return 0
	}
	var watermark int64
	if raw, err := e.Sys.Get(ctx, airdateBackfillKey, "0"); err == nil {
		watermark, _ = strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	}
	cands := e.scanRescueCands(ctx, `
		SELECT id, COALESCE(name,''), production_year, item_type
		FROM emby_items
		WHERE id > $1 AND enrich_status='done' AND deleted_at IS NULL
		  AND merged_into_id IS NULL AND metadata_locked IS NOT TRUE
		  AND manual_unbound IS NOT TRUE
		  AND premiere_date IS NULL
		  AND (
		    (item_type IN ('movie','series')
		     AND tmdb_id IS NOT NULL AND btrim(tmdb_id) <> '')
		    OR
		    (item_type = 'episode'
		     AND episode_number IS NOT NULL
		     AND season_number IS NOT NULL AND season_number <> 0
		     AND EXISTS (SELECT 1 FROM emby_items s
		                 WHERE s.id = emby_items.series_id
		                   AND s.tmdb_id IS NOT NULL AND btrim(s.tmdb_id) <> '')
		     AND (series_id, season_number) NOT IN (
		       SELECT series_id, season_number FROM emby_items
		       WHERE item_type='episode' AND deleted_at IS NULL AND merged_into_id IS NULL
		         AND episode_number IS NOT NULL
		         AND series_id IS NOT NULL AND season_number IS NOT NULL
		       GROUP BY series_id, season_number
		       HAVING MIN(episode_number) = 2
		         AND MAX(episode_number) = 2*COUNT(*)
		         AND COUNT(DISTINCT episode_number) = COUNT(*)
		         AND SUM(episode_number % 2) = 0
		     )
		    )
		  )
		ORDER BY id ASC LIMIT $2`, watermark, airdateBackfillBatch)
	if len(cands) == 0 {
		return 0
	}
	ids := make([]int64, 0, len(cands))
	seen := map[int64]bool{}
	for _, c := range cands {
		ids = append(ids, c.id)
		seen[c.id] = true
	}
	// 展开：同组（剧，季，集）全部行一起翻。行值 IN 含 NULL 分量
	// 时永不匹配，故剧/电影候选不会误扩；S00/缺集号行因（季，集）
	// 不同组也扩不进来。
	if len(ids) > 0 {
		for _, c := range e.scanRescueCands(ctx, `
			SELECT id, COALESCE(name,''), production_year, item_type
			FROM emby_items
			WHERE item_type='episode' AND enrich_status='done' AND deleted_at IS NULL
			  AND merged_into_id IS NULL AND metadata_locked IS NOT TRUE
			  AND manual_unbound IS NOT TRUE AND premiere_date IS NULL
			  AND (series_id, season_number, episode_number) IN (
			    SELECT series_id, season_number, episode_number
			    FROM emby_items WHERE id = ANY($1)
			  )`, ids) {
			if !seen[c.id] {
				seen[c.id] = true
				ids = append(ids, c.id)
			}
		}
	}
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return 0
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, `
		UPDATE emby_items SET enrich_status='pending', enrich_attempts=0,
			enrich_next_retry_at=NULL, enrich_priority=-10
		WHERE id = ANY($1) AND enrich_status='done'
		  AND premiere_date IS NULL`, ids)
	if err != nil {
		return 0
	}
	if err := e.Sys.SetTx(ctx, tx, airdateBackfillKey,
		strconv.FormatInt(cands[len(cands)-1].id, 10),
		"播出日期存量回填 id 水位（enrich janitor）"); err != nil {
		return 0
	}
	if err := tx.Commit(ctx); err != nil {
		return 0
	}
	n := int(tag.RowsAffected())
	if n > 0 {
		skipped := e.airdateSkippedCounts(ctx)
		e.Log.Info("enrich 播出日期回填入队", "n", n,
			"watermark", cands[len(cands)-1].id,
			"skip_no_episode_number", skipped.noEpisodeNumber,
			"skip_season_zero", skipped.seasonZero,
			"skip_no_parent_tmdb", skipped.noParentTMDB,
			"skip_doubled_numbering", skipped.doubled)
		e.invalidateSearchCache(ctx, cands)
	}
	return n
}

// ---------- 启动洪水抑制 ----------

// SuppressFlood 对应 _suppress_flood：已绑定但从未真刮的 pending 行翻 done。
// 不碰回填通道故意翻回的行：enrich_priority=-10（字段/ studios /播出
// 日期回填）与 -20（豆瓣补刮）是 janitor「请再刮一次」的标记——
// 2026-12-09 实证：studios 回填翻出的 pending 行在工人重启时被
// 本函数整批直翻 done（1,254 条 series 残留全是 -10、未被真刮
// 过），水位已过、永不再翻。启动洪水行（扫描建行、优先级 0）
// 不受影响，仍照旧翻 done。
func (e *Env) SuppressFlood(ctx context.Context) int {
	total := 0
	for {
		rows, err := e.Pool.Query(ctx, `
			SELECT id FROM emby_items
			WHERE enrich_status='pending' AND COALESCE(file_fingerprint, '') = ''
			  AND last_scraped_at IS NOT NULL
			  AND enrich_priority <> -10 AND enrich_priority <> -20
			  AND (COALESCE(btrim(tmdb_id),'') <> ''
			    OR COALESCE(btrim(imdb_id),'') <> ''
			    OR (external_ids IS NOT NULL AND (`+externalBoundSQL("external_ids")+`)))
			ORDER BY id ASC LIMIT 500`)
		if err != nil {
			return total
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
		if len(ids) == 0 {
			return total
		}
		tag, err := e.Pool.Exec(ctx, `
			UPDATE emby_items SET
				tmdb_id = CASE WHEN btrim(tmdb_id)='' THEN NULL ELSE tmdb_id END,
				imdb_id = CASE WHEN btrim(imdb_id)='' THEN NULL ELSE imdb_id END,
				enrich_status='done'
			WHERE id = ANY($1)`, ids)
		if err != nil {
			return total
		}
		total += int(tag.RowsAffected())
		if len(ids) < 500 {
			return total
		}
	}
}

// ---------- janitor 主环 ----------

// JanitorRound 跑一轮 janitor（round 自 1 起计）。整轮兜底不杀循环。
func (e *Env) JanitorRound(ctx context.Context, round int64) {
	defer func() { _ = recover() }()
	e.TMDB.RefreshKeys(ctx)
	if n, err := e.ReclaimStale(ctx, nil); err == nil && n > 0 {
		e.Log.Info("enrich janitor 回收超时租约", "n", n)
	}
	if n := e.NoneRescue(ctx); n > 0 {
		e.Log.Info("enrich janitor 回捞超期 none", "n", n)
	}
	if n := e.FailedRescue(ctx); n > 0 {
		e.Log.Info("enrich janitor 回捞超期 failed", "n", n)
	}
	if round%30 == 0 {
		if n := e.ParityPatrolRescue(ctx); n > 0 {
			e.Log.Info("enrich janitor 奇偶巡检归一", "seasons", n)
		}
		if n := e.FakeDonePatrol(ctx); n > 0 {
			e.Log.Info("enrich janitor 假完成巡检翻回", "n", n)
		}
		if n := e.MergedPendingPatrol(ctx); n > 0 {
			e.Log.Info("enrich janitor 合并副本巡检结算", "n", n)
		}
		func() {
			defer func() { _ = recover() }()
			if n := e.FieldRefillRecovery(ctx); n > 0 {
				e.Log.Info("enrich janitor P5 回捞", "n", n)
			}
		}()
		func() {
			defer func() { _ = recover() }()
			if n := e.StudiosBackfillRecovery(ctx); n > 0 {
				e.Log.Info("enrich janitor studios 回填", "n", n)
			}
		}()
		func() {
			defer func() { _ = recover() }()
			if n := e.NetworksBackfillRecovery(ctx); n > 0 {
				e.Log.Info("enrich janitor networks 回填", "n", n)
			}
		}()
		func() {
			defer func() { _ = recover() }()
			if n := e.LogosBackfillRecovery(ctx); n > 0 {
				e.Log.Info("enrich janitor logos 回填", "n", n)
			}
		}()
		func() {
			defer func() { _ = recover() }()
			if n := e.AirdateBackfillRecovery(ctx); n > 0 {
				e.Log.Info("enrich janitor 播出日期回填", "n", n)
			}
		}()
		func() {
			defer func() { _ = recover() }()
			if n := e.AnnouncedPlaceholderRecovery(ctx); n > 0 {
				e.Log.Info("enrich janitor 未播出集占位行", "n", n)
			}
		}()
	}
	if round%1440 == 0 {
		func() {
			defer func() { _ = recover() }()
			e.DirtyDonePatrol(ctx)
		}()
	}
	func() {
		defer func() { _ = recover() }()
		if n := e.ImageBacklogPatrol(ctx); n > 0 {
			e.Log.Info("enrich janitor 图片补下载", "n", n)
		}
	}()
	func() {
		defer func() { _ = recover() }()
		if n := e.BlurhashPatrol(ctx); n > 0 {
			e.Log.Info("enrich janitor BlurHash 补算", "n", n)
		}
	}()
	// round%120: drive_share 巡检不在 S2 范围（D-S2-6），仅留调用位。
	// stage_stats Redis 发布：Go noteStage 只有计数、无阶段耗时统计，
	// payload 形状与 Python stage_stats() 不同，宁可不发也不发错形状（D-S2-16）。
}
