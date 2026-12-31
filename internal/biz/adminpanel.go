package biz

// GET /api/panel/server（R-13 裁定随 S5a 搬）：用户端服务器页数据。
// 对齐 api/panel.py panel_server + _radar_tasks + main._collect_health
// （health_report.collect 的 level/status/enrich_backlog 子集）。
//
// 鉴权 get_current_user（任意登录用户）；_guard：PANEL_V4_ENABLED=0 →
// 403「面板 v4 未启用」。响应信封 {code:0, msg:"ok", data:{...}}。

import (
	"context"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/clockutil"
	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
)

func panelV4Enabled() bool {
	return os.Getenv("PANEL_V4_ENABLED") != "0"
}

func (s *Server) hPanelServer(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if !panelV4Enabled() {
		writeDetail(w, http.StatusForbidden, "面板 v4 未启用")
		return
	}
	user, herr := s.currentUser(r.Context(), r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	ctx := r.Context()
	data := newPyObj()

	// vitals（health 失败回 unknown 占位）。
	vitals := newPyObj()
	vitals.Set("status", "unknown")
	vitals.Set("backlog", PyNum{Raw: "0"})
	vitals.Set("online", PyNum{Raw: "0"})
	vitals.Set("version", "")
	var backlog int64
	if level, bl, ok := s.healthLevel(ctx); ok {
		backlog = bl
		vitals = newPyObj()
		vitals.Set("status", healthStatusOf(level))
		vitals.Set("level", level)
		vitals.Set("backlog", PyNum{Raw: itoa64(bl)})
		vitals.Set("version", appVersionBiz())
	}
	data.Set("vitals", vitals)

	// eco：每库 movie/series 条目数（merged 排除；软删走钩子口径）。
	eco := []any{}
	{
		rows, err := s.pool.Query(ctx,
			`SELECT library_id, count(id) FROM emby_items
			 WHERE item_type IN ('movie','series') AND merged_into_id IS NULL
			 AND deleted_at IS NULL
			 GROUP BY library_id`)
		if err == nil {
			names := map[int64]string{}
			if nrows, nerr := s.pool.Query(ctx, `SELECT id, name FROM emby_libraries`); nerr == nil {
				for nrows.Next() {
					var id int64
					var name string
					if err := nrows.Scan(&id, &name); err == nil {
						names[id] = name
					}
				}
				nrows.Close()
			}
			type ecoRow struct {
				libID *int64
				cnt   int64
			}
			list := []ecoRow{}
			for rows.Next() {
				var lid *int64
				var cnt int64
				if err := rows.Scan(&lid, &cnt); err == nil {
					list = append(list, ecoRow{lid, cnt})
				}
			}
			rows.Close()
			sort.SliceStable(list, func(i, j int) bool { return list[i].cnt > list[j].cnt })
			for _, e := range list {
				o := newPyObj()
				o.Set("library_id", intOrNil(e.libID))
				name := ""
				if e.libID != nil {
					if n, ok := names[*e.libID]; ok {
						name = n
					} else {
						name = "库 " + itoa64(*e.libID)
					}
				} else {
					name = "库 None"
				}
				o.Set("name", name)
				o.Set("count", PyNum{Raw: itoa64(e.cnt)})
				eco = append(eco, o)
			}
		}
	}
	data.Set("eco", eco)

	// growth：过去 7 天（上海自然日）每天新入库数。
	growth := []any{}
	{
		weekStart := clockutil.TodayStartUTCNaive().AddDate(0, 0, -6)
		byDay := map[string]int64{}
		rows, err := s.pool.Query(ctx,
			`SELECT date_added, count(id) FROM emby_items
			 WHERE date_added >= $1 AND item_type IN ('movie','series')
			 AND merged_into_id IS NULL AND deleted_at IS NULL
			 GROUP BY date_added`, weekStart)
		if err == nil {
			for rows.Next() {
				var ts *time.Time
				var cnt int64
				if err := rows.Scan(&ts, &cnt); err != nil || ts == nil {
					continue
				}
				key := ts.Add(8 * time.Hour).Format("2006-01-02")
				byDay[key] += cnt
			}
			rows.Close()
			nowLocal := shanghaiNowNaive()
			today := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(),
				0, 0, 0, 0, time.UTC)
			weekdays := []string{"一", "二", "三", "四", "五", "六", "日"}
			for i := 6; i >= 0; i-- {
				day := today.AddDate(0, 0, -i)
				o := newPyObj()
				o.Set("date", day.Format("01-02"))
				wd := (int(day.Weekday()) + 6) % 7 // Mon=0
				o.Set("weekday", weekdays[wd])
				o.Set("count", PyNum{Raw: itoa64(byDay[day.Format("2006-01-02")])})
				growth = append(growth, o)
			}
		}
	}
	data.Set("growth", growth)

	data.Set("radar_tasks", s.radarTasks(ctx, backlog))
	data.Set("is_admin", user.IsStaff)

	out := newPyObj()
	out.Set("code", PyNum{Raw: "0"})
	out.Set("msg", "ok")
	out.Set("data", data)
	writeJSON(w, http.StatusOK, out)
}

// radarTasks 对齐 panel._radar_tasks。
func (s *Server) radarTasks(ctx context.Context, backlog int64) []any {
	tasks := []any{}
	enrich := newPyObj()
	enrich.Set("key", "enrich")
	enrich.Set("name", "刮削")
	enrich.Set("active", backlog != 0)
	tasks = append(tasks, enrich)
	// probe
	func() {
		snap := s.probeStatusSnapshot(ctx, true)
		enabled, _ := snap.Vals["enabled"].(bool)
		if !enabled {
			return
		}
		var inFlight float64
		if rt, ok := snap.Vals["runtime"].(*PyObj); ok && rt != nil {
			inFlight = pyFloatOf(rt.Vals["in_flight"])
		}
		probing := int64(0)
		if c, ok := snap.Vals["counts"].(*PyObj); ok && c != nil {
			probing = pyIntOf(c.Vals["probing"])
		}
		paused, _ := snap.Vals["paused"].(bool)
		active := !paused && (inFlight > 0 || probing > 0)
		o := newPyObj()
		o.Set("key", "probe")
		o.Set("name", "探针")
		o.Set("active", active)
		tasks = append(tasks, o)
	}()
	// scan
	func() {
		var running int64
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM emby_scan_runs WHERE status='running'`).Scan(&running); err != nil {
			s.log.Warn("radar scan running count read failed", "error", err)
		}
		active := running > 0
		if !active {
			var n int64
			if err := s.pool.QueryRow(ctx,
				`SELECT count(*) FROM emby_libraries WHERE is_scanning IS TRUE`).Scan(&n); err != nil {
				s.log.Warn("radar libraries scanning count read failed", "error", err)
			}
			active = n > 0
		}
		o := newPyObj()
		o.Set("key", "scan")
		o.Set("name", "扫描")
		o.Set("active", active)
		tasks = append(tasks, o)
	}()
	// night
	func() {
		cfg := s.episodeNightConfig(ctx)
		if !cfg.Enabled {
			return
		}
		inWindow := cfg.InWindow
		o := newPyObj()
		o.Set("key", "night")
		o.Set("name", "单集")
		o.Set("active", inWindow)
		tasks = append(tasks, o)
	}()
	return tasks
}

func healthStatusOf(level string) string {
	switch level {
	case "ok":
		return "healthy"
	case "warn":
		return "degraded"
	}
	return "unhealthy"
}

// appVersionBiz 对齐 version.app_version：AETRIX_APP_VERSION 环境变量
// 优先，其次 CWD 下 VERSION 文件首行（去注释），缺失回 "0.0.0"。
func appVersionBiz() string {
	if v := strings.TrimSpace(os.Getenv("AETRIX_APP_VERSION")); v != "" {
		return v
	}
	data, err := os.ReadFile("VERSION")
	if err != nil {
		return "0.0.0"
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		if line != "" {
			return line
		}
	}
	return "0.0.0"
}

// healthLevel 对齐 health_report.collect 的 level 与 enrich_backlog
// 子集（vitals 只消费这两项 + status 映射）。任一段失败按 Python 的
// 段内吞错口径跳过；整体不可用（DB 挂）时 ok=false 由调用方回占位——
// Python collect 本身不抛（段内全吞），DB 挂时 database 段 bump down。
func (s *Server) healthLevel(ctx context.Context) (string, int64, bool) {
	level := "ok"
	bump := func(l string) {
		order := map[string]int{"ok": 0, "warn": 1, "down": 2}
		if order[l] > order[level] {
			level = l
		}
	}
	// database
	{
		var one int
		if err := s.pool.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil {
			bump("down")
		}
	}
	// redis
	{
		if rc := svcRedis(); rc != nil {
			if _, err := rc.do("PING"); err != nil {
				bump("warn")
			}
		}
	}
	// disk
	{
		if _, pct := diskFreeBytes(); pct < 15.0 {
			bump("warn")
		}
	}
	// probe 失败率：复用 probeHealthCounts（内部走 probe_status 分布
	// 共享短 TTL 缓存；旧写法逐状态 4 条 count(*) 每次 4 次索引扫描，
	// 线上累计 13.9 万次、均值 70ms）。
	{
		done, degraded, noDur, failed := s.probeHealthCounts(ctx)
		total := done + degraded + noDur + failed
		if total >= 20 {
			ratio := float64(failed) / float64(total)
			if ratio >= 0.30 {
				bump("warn")
			}
		}
	}
	// probe worker 状态
	{
		snap := s.probeStatusSnapshot(ctx, false)
		enabled, _ := snap.Vals["enabled"].(bool)
		paused, _ := snap.Vals["paused"].(bool)
		pendingReady := pyIntOf(snap.Vals["pending_ready"])
		stale := pyIntOf(snap.Vals["stale_probing"])
		running := false
		breakerOpen := false
		if rt, ok := snap.Vals["runtime"].(*PyObj); ok && rt != nil {
			running, _ = rt.Vals["running"].(bool)
			if br, ok2 := rt.Vals["breakers"].(*PyObj); ok2 && br != nil {
				for _, k := range br.Keys {
					if bo, ok3 := br.Vals[k].(*PyObj); ok3 && bo != nil {
						if pyFloatOf(bo.Vals["open_for_sec"]) != 0 {
							breakerOpen = true
						}
					}
				}
			}
		}
		if enabled && !paused && pendingReady > 0 && !running {
			bump("warn")
		}
		if stale > 0 {
			bump("warn")
		}
		if breakerOpen {
			bump("warn")
		}
	}
	// enrich 失败率 + 积压
	var backlog int64
	{
		counts, err := s.enrichStatusCounts(ctx)
		if err == nil {
			done := counts["done"]
			failed := counts["failed"]
			backlog = counts["pending"] + counts["enriching"]
			etotal := done + failed
			if etotal >= 20 && float64(failed)/float64(etotal) >= 0.30 {
				bump("warn")
			}
			floor := envx.Int64Plain(os.Getenv("HEALTH_ENRICH_BACKLOG_FLOOR"), 500)
			if backlog >= floor {
				windowMin := envx.Int64Plain(os.Getenv("HEALTH_ENRICH_PROGRESS_MIN"), 10)
				recentDone := s.enrichRecentDone(ctx, int(windowMin))
				snapState := "unknown"
				if snap := s.enrichWorkerSnapshot(ctx); snap != nil {
					snapState = enrichSnapshotProgress(snap, int(windowMin))
				}
				progressing := recentDone > 0 || snapState == "progressing"
				stalled := snapState == "stalled"
				switch {
				case progressing:
					bump("warn")
				case stalled:
					bump("down")
				default:
					bump("warn")
				}
				if !progressing && enrichEnabledEnv() && backlog >= floor {
					if stalled {
						bump("down")
					} else {
						bump("warn")
					}
				}
			}
		}
	}
	// enrich 翻转监控
	{
		var sum *int64
		err := s.pool.QueryRow(ctx,
			`SELECT sum(flip_count) FROM enrich_flip_events
			 WHERE created_at >= $1 AND trigger NOT IN ('retry_unmatched')`,
			nowNaive().Add(-time.Hour)).Scan(&sum)
		if err == nil && sum != nil && *sum > 0 {
			bump("warn")
		}
	}
	// 扫描失败
	{
		var failed int64
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM emby_libraries WHERE scan_status='failed'`).Scan(&failed); err != nil {
			s.log.Warn("health failed libraries count read failed", "error", err)
		}
		if failed > 0 {
			bump("warn")
		}
	}
	// 列表投影新鲜度
	{
		if envx.Int64Plain(os.Getenv("LIST_PROJECTION_ENABLED"), 1) == 1 {
			var targets int64
			if err := s.pool.QueryRow(ctx,
				`SELECT count(*) FROM emby_libraries
				 WHERE is_enabled IS TRUE AND COALESCE(is_virtual,false) IS FALSE`).Scan(&targets); err != nil {
				s.log.Warn("health projection targets read failed", "error", err)
			}
			if targets > 0 {
				var rows int64
				var newest *time.Time
				if err := s.pool.QueryRow(ctx,
					`SELECT count(*), max(computed_at) FROM emby_library_list_projection
					 WHERE library_id IN (
						SELECT id FROM emby_libraries
						WHERE is_enabled IS TRUE AND COALESCE(is_virtual,false) IS FALSE)`).Scan(&rows, &newest); err != nil {
					s.log.Warn("health projection rows read failed", "error", err)
				}
				maxStale := envx.Int64Plain(os.Getenv("LIST_PROJECTION_MAX_STALE_SEC"), 900)
				if newest == nil {
					bump("warn")
				} else if time.Since(*newest).Seconds() > float64(maxStale) {
					bump("warn")
				}
			}
		}
	}
	return level, backlog, true
}

// enrichRecentDoneIndexDDL 是 enrichRecentDone 的部分索引：
// 2026-12-31 生产量测，该查询（health 聚合每轮必跑、adminpanel
// 健康子集同口径）原先沿 idx_item_enrich_counts 扫全部 35.8 万
// 'done' 行再逐行过滤 last_scraped_at（66,755 buffer、208–251ms，
// pg_stat_statements 累计 41,158 次均值 226.8ms），是 health 刷新
// 0.5–1.7 秒里最大的一段。谓词与查询 WHERE 逐字一致，索引只带
// last_scraped_at 一列，近窗口计数走 Index Only 范围扫（窗口内
// 行数个位数）。存档见 deploy/migrations/
// 20261231_item_enrich_recent_done_index.sql，两处须同步。
const enrichRecentDoneIndexDDL = `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_item_enrich_recent_done
  ON emby_items (last_scraped_at)
  WHERE enrich_status = 'done' AND deleted_at IS NULL AND merged_into_id IS NULL`

// ensureEnrichRecentDoneIndex 幂等建近窗口完成计数部分索引
// （biz 启动 deferred DDL，失败只记日志不挡启动，与
// ensureEnrichCountsIndex 同口径）。
func (s *Server) ensureEnrichRecentDoneIndex(ctx context.Context) error {
	_, err := dbx.EnsureIndex(ctx, s.pool, "idx_item_enrich_recent_done", enrichRecentDoneIndexDDL)
	return err
}

// enrichRecentDone 对齐 _enrich_recent_completed（现算口径）。
func (s *Server) enrichRecentDone(ctx context.Context, minutes int) int64 {
	var n int64
	cut := nowNaive().Add(-time.Duration(minutes) * time.Minute)
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_items
		 WHERE enrich_status='done' AND last_scraped_at >= $1
		 AND deleted_at IS NULL AND merged_into_id IS NULL`, cut).Scan(&n); err != nil {
		s.log.Warn("enrich recent done count read failed", "error", err)
	}
	return n
}

// enrichSnapshotProgress 对齐 _enrich_snapshot_progress。
func enrichSnapshotProgress(snap *PyObj, windowMin int) string {
	var tp *PyObj
	if v, ok := snap.Vals["throughput"].(*PyObj); ok {
		tp = v
	}
	if tp != nil && pyFloatOf(tp.Vals["done_per_min"]) > 0 {
		return "progressing"
	}
	if tp == nil {
		return "unknown"
	}
	last, _ := tp.Vals["last_done_at"].(string)
	if last == "" {
		return "unknown"
	}
	t, err := time.Parse("2006-01-02T15:04:05.999999", last)
	if err != nil {
		t, err = time.Parse("2006-01-02T15:04:05", last)
		if err != nil {
			return "unknown"
		}
	}
	if time.Since(t) <= time.Duration(windowMin)*time.Minute {
		return "progressing"
	}
	return "stalled"
}

var _ = math.RoundToEven
