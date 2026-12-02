package seeksvc

// api/admin_missing_episodes.py 的移植：缺集总览/汇总/补集通道
// 配置（mp_episode_fill 家族）。

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/extsvc"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/missingepisodes"
)

// paginationParams 对齐 admin_missing_episodes.pagination_params。
func paginationParams(limitRaw, offsetRaw *int64, defLimit, maxLimit int64) (int64, int64) {
	limit := defLimit
	if limitRaw != nil {
		limit = *limitRaw
	}
	if limit < 1 {
		limit = 1
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	var offset int64
	if offsetRaw != nil {
		offset = *offsetRaw
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// missPageRow 是缺集 open 行的页面面。
type missPageRow struct {
	seriesID      int64
	name          string
	tmdb          string
	libraryID     *int64
	detail        map[int][]int
	count         int64
	firstDetected *time.Time
	lastChecked   *time.Time
}

// MissingList 对齐 GET /api/admin/missing-episodes。
func (s *Service) MissingList(ctx context.Context, query string, libraryID *int64, sortParam *string, limitRaw, offsetRaw *int64) (*Obj, error) {
	pool := s.deps.Pool
	limit, offset := paginationParams(limitRaw, offsetRaw, 50, 200)
	where := ` WHERE status = 'open'`
	args := []any{}
	n := 1
	qt := strings.TrimSpace(query)
	if qt != "" {
		where += ` AND series_name ILIKE $` + strconv.Itoa(n)
		args = append(args, "%"+qt+"%")
		n++
	}
	if libraryID != nil {
		where += ` AND library_id = $` + strconv.Itoa(n)
		args = append(args, *libraryID)
		n++
	}
	var total int64
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_missing_episode_records`+where, args...).Scan(&total); err != nil {
		return nil, err
	}
	order := ` ORDER BY missing_count DESC, first_detected_at ASC NULLS LAST, id ASC`
	if sortParam != nil && *sortParam == "first_detected_at" {
		order = ` ORDER BY first_detected_at ASC NULLS LAST, id ASC`
	}
	rows, err := pool.Query(ctx,
		`SELECT series_item_id, series_name, tmdb_id, library_id, missing_detail,
		 missing_count, first_detected_at, last_checked_at
		 FROM emby_missing_episode_records`+where+order+` LIMIT $`+strconv.Itoa(n)+` OFFSET $`+strconv.Itoa(n+1),
		append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []missPageRow
	for rows.Next() {
		var name, tmdb, detailRaw *string
		var libID *int64
		var cnt *int64
		mr := missPageRow{}
		if err := rows.Scan(&mr.seriesID, &name, &tmdb, &libID, &detailRaw, &cnt, &mr.firstDetected, &mr.lastChecked); err != nil {
			return nil, err
		}
		mr.name = strOr(name, "")
		mr.tmdb = strOr(tmdb, "")
		mr.libraryID = libID
		if cnt != nil {
			mr.count = *cnt
		}
		mr.detail = normalizeDetailAny(decodeJSONAny(strOr(detailRaw, "")))
		list = append(list, mr)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 库名批量
	libNames := map[int64]string{}
	libIDs := []int64{}
	for _, mr := range list {
		if mr.libraryID != nil {
			libIDs = append(libIDs, *mr.libraryID)
		}
	}
	if len(libIDs) > 0 {
		lrows, err := pool.Query(ctx,
			`SELECT id, name FROM emby_libraries WHERE id = ANY($1)`, libIDs)
		if err != nil {
			return nil, err
		}
		defer lrows.Close()
		for lrows.Next() {
			var id int64
			var nm *string
			if err := lrows.Scan(&id, &nm); err != nil {
				return nil, err
			}
			libNames[id] = strOr(nm, "")
		}
		if err := lrows.Err(); err != nil {
			return nil, err
		}
	}
	requesters, err := s.missingRequesters(ctx, list)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(list))
	for _, mr := range list {
		detailObj := NewObj()
		for _, sn := range sortedSeasonKeys(mr.detail) {
			eps := make([]any, len(mr.detail[sn]))
			for i, e := range mr.detail[sn] {
				eps[i] = int64(e)
			}
			detailObj.Set(strconv.Itoa(sn), eps)
		}
		libName := ""
		if mr.libraryID != nil {
			libName = libNames[*mr.libraryID]
		}
		items = append(items, NewObj().
			Set("series_item_id", mr.seriesID).
			Set("series_name", mr.name).
			Set("tmdb_id", mr.tmdb).
			Set("library_id", int64OrNil(mr.libraryID)).
			Set("library_name", libName).
			Set("missing_detail", detailObj).
			Set("missing_count", mr.count).
			Set("missing_text", MissingText(mr.detail)).
			Set("first_detected_at", pyISO(mr.firstDetected)).
			Set("last_checked_at", pyISO(mr.lastChecked)).
			Set("requesters", requesters[mr.seriesID]))
	}
	return NewObj().Set("total", total).Set("items", items), nil
}

// missingRequesters 对齐 _requesters_by_series：全量 ACTIVE 的
// missing 类求片逐行归属到本页剧行（快照 series_item_id 优先；
// 无快照时按 tmdb 在本页唯一命中归属），计数 1 + vote_count。
func (s *Service) missingRequesters(ctx context.Context, page []missPageRow) (map[int64]int64, error) {
	out := map[int64]int64{}
	pageIDs := map[int64]bool{}
	tmdbToSeries := map[string]map[int64]bool{}
	for _, mr := range page {
		pageIDs[mr.seriesID] = true
		out[mr.seriesID] = 0
		if mr.tmdb != "" {
			if tmdbToSeries[mr.tmdb] == nil {
				tmdbToSeries[mr.tmdb] = map[int64]bool{}
			}
			tmdbToSeries[mr.tmdb][mr.seriesID] = true
		}
	}
	pool := s.deps.Pool
	rows, err := pool.Query(ctx,
		`SELECT tmdb_id, request_detail, vote_count FROM movie_requests
		 WHERE request_kind = 'missing_episodes'
		   AND status IN ('pending', 'approved')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tmdb, detail *string
		var votes *int64
		if err := rows.Scan(&tmdb, &detail, &votes); err != nil {
			return nil, err
		}
		weight := int64(1)
		if votes != nil {
			weight += *votes
		}
		var target *int64
		if sid, ok := missingepisodes.SnapshotSeriesID(strOr(detail, "")); ok {
			if pageIDs[sid] {
				v := sid
				target = &v
			}
		} else if tmdb != nil && *tmdb != "" {
			if set := tmdbToSeries[*tmdb]; len(set) == 1 {
				for sid := range set {
					v := sid
					target = &v
				}
			}
		}
		if target != nil {
			out[*target] += weight
		}
	}
	return out, rows.Err()
}

// MissingSummary 对齐 GET /api/admin/missing-episodes/summary。
func (s *Service) MissingSummary(ctx context.Context) (*Obj, error) {
	pool := s.deps.Pool
	var openSeries, totalMissing, skipped int64
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_missing_episode_records WHERE status = 'open'`).Scan(&openSeries); err != nil {
		return nil, err
	}
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(missing_count), 0) FROM emby_missing_episode_records WHERE status = 'open'`).Scan(&totalMissing); err != nil {
		return nil, err
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_items
		 WHERE item_type = 'series' AND deleted_at IS NULL AND merged_into_id IS NULL
		   AND (tmdb_id IS NULL OR tmdb_id = '')`).Scan(&skipped); err != nil {
		return nil, err
	}
	// 全部库 + 按库 open 计数
	libRows, err := pool.Query(ctx, `SELECT id, name FROM emby_libraries ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer libRows.Close()
	type libInfo struct {
		id   int64
		name string
	}
	var libs []libInfo
	for libRows.Next() {
		var li libInfo
		var nm *string
		if err := libRows.Scan(&li.id, &nm); err != nil {
			return nil, err
		}
		li.name = strOr(nm, "")
		libs = append(libs, li)
	}
	if err := libRows.Err(); err != nil {
		return nil, err
	}
	countRows, err := pool.Query(ctx,
		`SELECT library_id, count(*) FROM emby_missing_episode_records
		 WHERE status = 'open' AND library_id IS NOT NULL GROUP BY library_id`)
	if err != nil {
		return nil, err
	}
	defer countRows.Close()
	perLib := map[int64]int64{}
	for countRows.Next() {
		var lid, cnt int64
		if err := countRows.Scan(&lid, &cnt); err != nil {
			return nil, err
		}
		perLib[lid] = cnt
	}
	if err := countRows.Err(); err != nil {
		return nil, err
	}
	libObjs := make([]any, 0, len(libs))
	for _, li := range libs {
		libObjs = append(libObjs, NewObj().
			Set("id", li.id).
			Set("name", li.name).
			Set("open_series", perLib[li.id]))
	}
	worker := s.missingWorkerStatus(ctx)
	return NewObj().
		Set("open_series", openSeries).
		Set("total_missing", totalMissing).
		Set("skipped_no_tmdb", skipped).
		Set("libraries", libObjs).
		Set("worker", worker), nil
}

// missingWorkerStatus 对齐 missing_episodes_worker.status_snapshot
// 在 biz 进程的可见面：无本进程工人线程 → 先读 Redis 快照
// （rb:aetrix:missing_episodes:status，CacheManager 口径），有则 source="worker"；否则
// runtime 形态 + source="none"。
func (s *Service) missingWorkerStatus(ctx context.Context) *Obj {
	enabled := missingEpisodesEnabled(s.envGet("MISSING_EPISODES_ENABLED", ""))
	if redis, rerr := workers.RedisFromURL(s.envGet("REDIS_URL", "")); rerr == nil && redis != nil {
		if raw, found, err := redis.Get(ctx, "rb:aetrix:missing_episodes:status"); err == nil && found && raw != "" {
			var data map[string]any
			dec := json.NewDecoder(strings.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(&data); err == nil && data != nil {
				out := NewObj()
				for _, k := range sortedKeysAny(data) {
					out.Set(k, data[k])
				}
				out.Set("source", "worker")
				return out
			}
		}
	}
	return NewObj().
		Set("running", false).
		Set("enabled", enabled).
		Set("last_round", nil).
		Set("reported_at", wallNow().Format("2006-01-02T15:04:05")).
		Set("source", "none")
}

// missingEpisodesEnabled 对齐 missing_episodes_config 的 enabled
// 口径（env MISSING_EPISODES_ENABLED，缺省开，_env_on 解析）。
func missingEpisodesEnabled(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// ---------------- fill-config ----------------

// FillConfigView 对齐 _fill_config_view（mp_fill_config_payload 去
// token 明文 + token_set 标记）。
func (s *Service) FillConfigView(ctx context.Context) (*Obj, error) {
	src := poolConfigSource{s: s}
	cfg := extsvc.MPFillConfigPayload(ctx, src)
	return NewObj().
		Set("mp_download_base", cfg.Base).
		Set("mp_episode_fill_enabled", cfg.Enabled).
		Set("mp_episode_fill_daily_cap", cfg.DailyCap).
		Set("mp_episode_fill_cooldown_hours", cfg.CooldownHours).
		Set("mp_download_token_set", strings.TrimSpace(cfg.Token) != ""), nil
}

// poolConfigSource 把 seeksvc 的热读口径适配成 extsvc.ConfigSource。
type poolConfigSource struct{ s *Service }

func (p poolConfigSource) GetValues(ctx context.Context, keys []string, defaults map[string]string) map[string]string {
	out := map[string]string{}
	for _, k := range keys {
		out[k] = p.s.cfgGet(ctx, p.s.deps.Pool, k, defaults[k])
	}
	return out
}

// mpFillSchema 对齐 MP_EPISODE_FILL_CONFIG_SCHEMA。
type mpFillSpec struct {
	Kind string
	Lo   int64
	Hi   int64
	Has  bool // 是否带范围
}

var mpFillSchema = map[string]mpFillSpec{
	"mp_download_base":               {Kind: "str"},
	"mp_download_token":              {Kind: "str"},
	"mp_episode_fill_enabled":        {Kind: "bool"},
	"mp_episode_fill_daily_cap":      {Kind: "int", Lo: 0, Hi: 500, Has: true},
	"mp_episode_fill_cooldown_hours": {Kind: "int", Lo: 1, Hi: 720, Has: true},
}

var mpFillKeyOrder = []string{
	"mp_download_base", "mp_download_token", "mp_episode_fill_enabled",
	"mp_episode_fill_daily_cap", "mp_episode_fill_cooldown_hours",
}

// normalizeFillValue 对齐 config_schema.normalize 在本家族的形态
// （str/bool/int 三类）：回 (落库值, 删除行?, err)。
func normalizeFillValue(key string, spec mpFillSpec, value any) (*string, bool, error) {
	if value == nil {
		return nil, true, nil
	}
	if str, isStr := value.(string); isStr && strings.TrimSpace(str) == "" {
		return nil, true, nil
	}
	switch spec.Kind {
	case "str":
		v := strOf(value)
		return &v, false, nil
	case "bool":
		if b, ok := value.(bool); ok {
			if b {
				v := "true"
				return &v, false, nil
			}
			v := "false"
			return &v, false, nil
		}
		if n, ok := intOf(value); ok && (n == 0 || n == 1) {
			if n == 1 {
				v := "true"
				return &v, false, nil
			}
			v := "false"
			return &v, false, nil
		}
		s := strings.ToLower(strings.TrimSpace(strOf(value)))
		switch s {
		case "1", "true", "yes", "on":
			v := "true"
			return &v, false, nil
		case "0", "false", "no", "off":
			v := "false"
			return &v, false, nil
		}
		return nil, false, &Error{Status: 400, Detail: key + " 必须是开关值（true/false 或 1/0）"}
	case "int":
		if _, isBool := value.(bool); isBool {
			return nil, false, &Error{Status: 400, Detail: key + " 必须是整数"}
		}
		if f, ok := value.(float64); ok {
			if f != float64(int64(f)) {
				return nil, false, &Error{Status: 400, Detail: key + " 必须是整数"}
			}
			value = int64(f)
		}
		var n int64
		if iv, ok := intOf(value); ok {
			n = iv
		} else {
			parsed, perr := strconv.ParseInt(strings.TrimSpace(strOf(value)), 10, 64)
			if perr != nil {
				return nil, false, &Error{Status: 400, Detail: key + " 必须是整数"}
			}
			n = parsed
		}
		if spec.Has && (n < spec.Lo || n > spec.Hi) {
			return nil, false, &Error{Status: 400, Detail: key + " 需在 " + strconv.FormatInt(spec.Lo, 10) + "~" + strconv.FormatInt(spec.Hi, 10) + " 之间"}
		}
		v := strconv.FormatInt(n, 10)
		return &v, false, nil
	}
	return nil, false, &Error{Status: 400, Detail: key}
}

// SaveFillConfig 对齐 PUT /missing-episodes/fill-config 的保存段
// （config_service.save_config(schema="mp_episode_fill")）：values
// 只含请求里出现的键（调用方按 fields_set 传入，保序）。
func (s *Service) SaveFillConfig(ctx context.Context, admin *UserRef, values *Obj, ip string) ([]string, *Error) {
	pool := s.deps.Pool
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	saved := []string{}
	for _, key := range values.Keys {
		spec, ok := mpFillSchema[key]
		if !ok {
			return nil, Errf(400, "mp_episode_fill 家族未知配置键：%s", key)
		}
		v, _ := values.Get(key)
		stored, del, nerr := normalizeFillValue(key, spec, v)
		if nerr != nil {
			if he, ok := nerr.(*Error); ok {
				return nil, he
			}
			return nil, Errf(400, "%s", nerr.Error())
		}
		if del {
			if _, err := tx.Exec(ctx, `DELETE FROM system_configs WHERE key = $1`, key); err != nil {
				return nil, Errf(500, "%s", err.Error())
			}
		} else {
			if _, err := tx.Exec(ctx,
				`INSERT INTO system_configs (key, value, description)
				 VALUES ($1, $2, '缺集补集通道配置（MP 手动下载）')
				 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
				key, *stored); err != nil {
				return nil, Errf(500, "%s", err.Error())
			}
		}
		saved = append(saved, key)
	}
	if s.deps.Cfg != nil && len(saved) > 0 {
		s.deps.Cfg.Invalidate(saved...)
	}
	if s.deps.Audit != nil && admin != nil {
		targetType := "system"
		keysAny := make([]any, len(saved))
		for i, k := range saved {
			keysAny[i] = k
		}
		details := map[string]any{"keys": keysAny}
		_ = s.deps.Audit(ctx, tx, admin.ID, "missing_update_fill_config", targetType, nil, details, ip)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, Errf(500, "%s", err.Error())
	}
	committed = true
	return saved, nil
}

var _ = pgx.ErrNoRows
