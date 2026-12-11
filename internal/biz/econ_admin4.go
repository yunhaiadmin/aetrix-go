package biz

// S6 管理端统计/观测读面：额度驾驶舱（quota_dashboard）、系统概览
// （admin.py /stats/overview）、播放统计（/stats/playback）、SA 状态
// （/gdrive/sa-status）。逐条对齐 cedar-ref 对应 Python 实现。

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/clockutil"
)

// ==================== 额度驾驶舱 ====================

// collectSAJSONFiles 对齐 drive_changes._collect_json_files：
// base 与 base/sa 两目录的 *.json，realpath 去重后排序。
func collectSAJSONFiles(bases []string) []string {
	seen := map[string]bool{}
	uniq := []string{}
	for _, base := range bases {
		for _, d := range []string{base, filepath.Join(base, "sa")} {
			entries, err := os.ReadDir(d)
			if err != nil {
				continue
			}
			names := []string{}
			for _, e := range entries {
				names = append(names, e.Name())
			}
			sort.Strings(names)
			for _, fn := range names {
				if !strings.HasSuffix(fn, ".json") {
					continue
				}
				p := filepath.Join(d, fn)
				fi, err := os.Stat(p)
				if err != nil || fi.IsDir() {
					continue
				}
				rp, err := filepath.EvalSymlinks(p)
				if err != nil {
					rp = p
				}
				if seen[rp] {
					continue
				}
				seen[rp] = true
				uniq = append(uniq, p)
			}
		}
	}
	sort.Strings(uniq)
	return uniq
}

// saFilesFromRcloneConf 对齐 drive_changes._sa_files_from_rclone_conf：
// 解析 rclone.conf，取 type=drive remote 的 service_account_file。
func saFilesFromRcloneConf() []string {
	conf := os.Getenv("RCLONE_CONFIG")
	if conf == "" {
		conf = os.Getenv("MOUNT_RCLONE_CONF")
	}
	if conf == "" {
		conf = "/config/rclone/rclone.conf"
	}
	data, err := os.ReadFile(conf)
	if err != nil {
		return nil
	}
	files := []string{}
	sectionType := ""
	var saFile string
	flush := func() {
		if sectionType == "drive" && saFile != "" {
			if _, err := os.Stat(saFile); err == nil {
				files = append(files, saFile)
			}
		}
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			flush()
			sectionType = ""
			saFile = ""
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			switch strings.TrimSpace(k) {
			case "type":
				sectionType = strings.TrimSpace(v)
			case "service_account_file":
				saFile = strings.TrimSpace(v)
			}
		}
	}
	flush()
	return files
}

// discoverSAFiles 对齐 drive_changes._discover_sa_files 兜底链。
func discoverSAFiles() []string {
	saDir := os.Getenv("RCLONE_SA_DIR")
	if saDir == "" {
		saDir = "/sa-accounts"
	}
	if files := collectSAJSONFiles([]string{saDir}); len(files) > 0 {
		return files
	}
	if files := saFilesFromRcloneConf(); len(files) > 0 {
		return files
	}
	return collectSAJSONFiles([]string{"/opt/rclone-sa"})
}

// hAdminQuotaDashboard GET /api/admin/quota-dashboard
func (s *Server) hAdminQuotaDashboard(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	gate := strings.ToLower(strings.TrimSpace(os.Getenv("QUOTA_DASHBOARD_ENABLED")))
	if gate != "1" && gate != "true" && gate != "yes" && gate != "on" {
		writeDetail(w, http.StatusNotFound, "额度驾驶舱未启用")
		return
	}
	ctx := r.Context()
	// SA 池。
	saPool := newPyObj()
	saPool.Set("count", int64(len(discoverSAFiles())))
	saPool.Set("status", "ok")
	saPool.Set("note", "仅 SA 数量；逐 SA 剩余配额无不耗配额的查询口，本单不报")
	// 用户盘：只列 active drive 绑定，逐行走 about 探针
	// （DV-80 已补，见 econ_quota_probe.go：进程内缓存＋单行
	// 失败降级 unknown，不拖垮整口）。
	diskRows, err := s.pool.Query(ctx,
		`SELECT id, user_id, account_label FROM user_storage_bindings
		 WHERE provider = 'drive' AND status = 'active'
		 ORDER BY id ASC LIMIT 51`)
	if err != nil {
		writeInternalError(w, "admin_quota_dashboard_query_user_storage_bindings_failed")
		return
	}
	defer diskRows.Close()
	diskItems := []any{}
	nDisks := 0
	for diskRows.Next() {
		var id, uid int64
		var label *string
		if err := diskRows.Scan(&id, &uid, &label); err != nil {
			writeInternalError(w, "admin_quota_dashboard_scan_user_storage_bindings_failed")
			return
		}
		nDisks++
		if nDisks > 50 {
			continue
		}
		diskItems = append(diskItems, s.quotaDiskRow(ctx, id, uid, label))
	}
	if err := diskRows.Err(); err != nil {
		writeInternalError(w, "admin_quota_dashboard_rows_err_user_storage_bindings_failed")
		return
	}
	userDisks := newPyObj()
	userDisks.Set("items", diskItems)
	userDisks.Set("status", "ok")
	userDisks.Set("truncated", nDisks > 50)
	// 转存队列。
	counts := map[string]int64{"pending": 0, "running": 0, "done": 0, "failed": 0}
	qrows, err := s.pool.Query(ctx,
		`SELECT status, error_kind, count(*) FROM emby_transfer_jobs
		 GROUP BY status, error_kind`)
	if err != nil {
		writeInternalError(w, "admin_quota_dashboard_count_emby_transfer_jobs_failed")
		return
	}
	defer qrows.Close()
	for qrows.Next() {
		var st string
		var kind *string
		var n int64
		if err := qrows.Scan(&st, &kind, &n); err != nil {
			writeInternalError(w, "admin_quota_dashboard_scan_job_status_counts_failed")
			return
		}
		k := ""
		if kind != nil {
			k = *kind
		}
		if st == "failed" && k == "ops_cancelled" {
			continue
		}
		if _, ok := counts[st]; ok {
			counts[st] += n
		}
	}
	if err := qrows.Err(); err != nil {
		writeInternalError(w, "admin_quota_dashboard_rows_err_job_status_counts_failed")
		return
	}
	frows, err := s.pool.Query(ctx,
		`SELECT id, item_id, trigger, error_kind, error_detail
		 FROM emby_transfer_jobs
		 WHERE status = 'failed'
		   AND (error_kind IS NULL OR error_kind != 'ops_cancelled')
		 ORDER BY id DESC LIMIT 5`)
	if err != nil {
		writeInternalError(w, "admin_quota_dashboard_query_emby_transfer_jobs_failed")
		return
	}
	defer frows.Close()
	recentFailed := []any{}
	for frows.Next() {
		var id int64
		var itemID *int64
		var trigger, kind, detail *string
		if err := frows.Scan(&id, &itemID, &trigger, &kind, &detail); err != nil {
			writeInternalError(w, "admin_quota_dashboard_scan_recent_failed_jobs_failed")
			return
		}
		d := ""
		if detail != nil {
			d = *detail
		}
		if r := []rune(d); len(r) > 200 {
			d = string(r[:200])
		}
		o := newPyObj()
		o.Set("job_id", id)
		o.Set("item_id", intPtrOrNil(itemID))
		o.Set("trigger", strPtrOrNil(trigger))
		o.Set("error_kind", strPtrOrNil(kind))
		o.Set("error_detail", d)
		recentFailed = append(recentFailed, o)
	}
	if err := frows.Err(); err != nil {
		writeInternalError(w, "admin_quota_dashboard_rows_err_recent_failed_jobs_failed")
		return
	}
	countsObj := newPyObj()
	countsObj.Set("pending", counts["pending"])
	countsObj.Set("running", counts["running"])
	countsObj.Set("done", counts["done"])
	countsObj.Set("failed", counts["failed"])
	transferQueue := newPyObj()
	transferQueue.Set("counts", countsObj)
	transferQueue.Set("status", "ok")
	transferQueue.Set("recent_failed", recentFailed)
	out := newPyObj()
	out.Set("sa_pool", saPool)
	out.Set("user_disks", userDisks)
	out.Set("transfer_queue", transferQueue)
	writeJSON(w, http.StatusOK, out)
}

// ==================== 系统概览 ====================

// hAdminStatsOverview GET /api/admin/stats/overview
func (s *Server) hAdminStatsOverview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	var totalUsers, activeUsers, openTickets, pendingReq int64
	var totalItems, activeSessions, todayNew int64
	dayStart := clockutil.TodayStartUTCNaive()
	queries := []struct {
		sql  string
		args []any
		dst  *int64
	}{
		{`SELECT count(*) FROM web_users`, nil, &totalUsers},
		{`SELECT count(*) FROM web_users WHERE is_active = true`, nil, &activeUsers},
		{`SELECT count(*) FROM tickets WHERE status = 'open'`, nil, &openTickets},
		{`SELECT count(*) FROM movie_requests WHERE status = 'pending'`, nil, &pendingReq},
		{`SELECT count(*) FROM emby_items
		  WHERE deleted_at IS NULL AND merged_into_id IS NULL`, nil, &totalItems},
		{`SELECT count(*) FROM emby_playback_sessions WHERE ended_at IS NULL`, nil, &activeSessions},
		{`SELECT count(*) FROM emby_items
		  WHERE date_added >= $1 AND date_added < $2
		    AND deleted_at IS NULL AND merged_into_id IS NULL`,
			[]any{dayStart, dayStart.AddDate(0, 0, 1)}, &todayNew},
	}
	for _, q := range queries {
		if err := s.pool.QueryRow(ctx, q.sql, q.args...).Scan(q.dst); err != nil {
			writeInternalError(w, "admin_stats_overview_counts_query_failed")
			return
		}
	}
	users := newPyObj()
	users.Set("total", totalUsers)
	users.Set("active", activeUsers)
	tickets := newPyObj()
	tickets.Set("open", openTickets)
	seeks := newPyObj()
	seeks.Set("pending", pendingReq)
	emby := newPyObj()
	emby.Set("total_items", totalItems)
	emby.Set("active_sessions", activeSessions)
	emby.Set("today_new_items", todayNew)
	out := newPyObj()
	out.Set("users", users)
	out.Set("tickets", tickets)
	out.Set("media_seeks", seeks)
	out.Set("emby", emby)
	writeJSON(w, http.StatusOK, out)
}

// ==================== 播放统计 ====================

// hAdminStatsPlayback GET /api/admin/stats/playback
func (s *Server) hAdminStatsPlayback(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	dayStart := clockutil.TodayStartUTCNaive()
	weekStart := dayStart.AddDate(0, 0, -6)
	var todayPlays, todayUsers int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*), count(DISTINCT user_id) FROM emby_playback_sessions
		 WHERE start_time >= $1`, dayStart).Scan(&todayPlays, &todayUsers); err != nil {
		writeInternalError(w, "admin_stats_playback_count_emby_playback_sessions_failed")
		return
	}
	// 用户排行（按用户名分组，同名同组）。
	urows, err := s.pool.Query(ctx,
		`SELECT u.username, count(s.id) FROM web_users u
		 JOIN emby_playback_sessions s ON s.user_id = u.id
		 WHERE s.start_time >= $1
		 GROUP BY u.username ORDER BY count(s.id) DESC LIMIT 10`, weekStart)
	if err != nil {
		writeInternalError(w, "admin_stats_playback_query_user_ranking_failed")
		return
	}
	defer urows.Close()
	userRanking := []any{}
	for urows.Next() {
		var name string
		var plays int64
		if err := urows.Scan(&name, &plays); err != nil {
			writeInternalError(w, "admin_stats_playback_scan_user_ranking_failed")
			return
		}
		o := newPyObj()
		o.Set("username", name)
		o.Set("plays", plays)
		userRanking = append(userRanking, o)
	}
	if err := urows.Err(); err != nil {
		writeInternalError(w, "admin_stats_playback_rows_err_user_ranking_failed")
		return
	}
	// 条目排行（按条目 id 分组，显式排除软删）。
	irows, err := s.pool.Query(ctx,
		`SELECT i.id, i.name, i.item_type, i.series_id, count(s.id)
		 FROM emby_items i
		 JOIN emby_playback_sessions s ON s.item_id = i.id
		 WHERE s.start_time >= $1 AND i.deleted_at IS NULL
		 GROUP BY i.id, i.name, i.item_type, i.series_id
		 ORDER BY count(s.id) DESC LIMIT 10`, weekStart)
	if err != nil {
		writeInternalError(w, "admin_stats_playback_query_item_ranking_failed")
		return
	}
	defer irows.Close()
	type itemRank struct {
		id       int64
		name     *string
		typ      *string
		seriesID *int64
		plays    int64
	}
	ranks := []itemRank{}
	seriesIDs := map[int64]bool{}
	for irows.Next() {
		var ir itemRank
		if err := irows.Scan(&ir.id, &ir.name, &ir.typ, &ir.seriesID,
			&ir.plays); err != nil {
			writeInternalError(w, "admin_stats_playback_scan_item_ranking_failed")
			return
		}
		ranks = append(ranks, ir)
		if ir.typ != nil && *ir.typ == "episode" && ir.seriesID != nil {
			seriesIDs[*ir.seriesID] = true
		}
	}
	if err := irows.Err(); err != nil {
		writeInternalError(w, "admin_stats_playback_rows_err_item_ranking_failed")
		return
	}
	seriesNames := s.itemNames(ctx, seriesIDs)
	itemRanking := []any{}
	for _, ir := range ranks {
		o := newPyObj()
		o.Set("name", strPtrOrNil(ir.name))
		o.Set("type", strPtrOrNil(ir.typ))
		o.Set("plays", ir.plays)
		sn := ""
		if ir.typ != nil && *ir.typ == "episode" && ir.seriesID != nil {
			sn = seriesNames[*ir.seriesID]
		}
		o.Set("series_name", sn)
		itemRanking = append(itemRanking, o)
	}
	// 正在看。
	nrows, err := s.pool.Query(ctx,
		`SELECT id, user_id, item_id, client_name, device_name, is_paused,
		        position_ticks, start_time
		 FROM emby_playback_sessions WHERE ended_at IS NULL
		 ORDER BY last_update_at DESC, id DESC LIMIT 10`)
	if err != nil {
		writeInternalError(w, "admin_stats_playback_query_now_playing_failed")
		return
	}
	defer nrows.Close()
	type npRow struct {
		id, userID, itemID int64
		client, device     *string
		paused             *bool
		posTicks           *int64
		startTime          *time.Time
	}
	nps := []npRow{}
	npUserIDs := map[int64]bool{}
	npItemIDs := map[int64]bool{}
	for nrows.Next() {
		var nr npRow
		var uid, iid *int64
		if err := nrows.Scan(&nr.id, &uid, &iid, &nr.client, &nr.device,
			&nr.paused, &nr.posTicks, &nr.startTime); err != nil {
			writeInternalError(w, "admin_stats_playback_scan_now_playing_failed")
			return
		}
		if uid != nil {
			nr.userID = *uid
			npUserIDs[*uid] = true
		}
		if iid != nil {
			nr.itemID = *iid
			npItemIDs[*iid] = true
		}
		nps = append(nps, nr)
	}
	if err := nrows.Err(); err != nil {
		writeInternalError(w, "admin_stats_playback_rows_err_now_playing_failed")
		return
	}
	npNames := s.usernameMap(ctx, npUserIDs)
	type npItem struct {
		name     *string
		typ      *string
		seriesID *int64
		durTicks *int64
	}
	npItems := map[int64]npItem{}
	if len(npItemIDs) > 0 {
		ids := make([]int64, 0, len(npItemIDs))
		for id := range npItemIDs {
			ids = append(ids, id)
		}
		prows, err := s.pool.Query(ctx,
			`SELECT id, name, item_type, series_id, duration_ticks
			 FROM emby_items WHERE id = ANY($1)`, ids)
		if err != nil {
			writeInternalError(w, "admin_stats_playback_query_now_playing_items_failed")
			return
		}
		defer prows.Close()
		for prows.Next() {
			var id int64
			var it npItem
			if err := prows.Scan(&id, &it.name, &it.typ, &it.seriesID,
				&it.durTicks); err != nil {
				writeInternalError(w, "admin_stats_playback_scan_now_playing_items_failed")
				return
			}
			npItems[id] = it
		}
		if err := prows.Err(); err != nil {
			writeInternalError(w, "admin_stats_playback_rows_err_now_playing_items_failed")
			return
		}
	}
	npSeriesIDs := map[int64]bool{}
	for _, it := range npItems {
		if it.typ != nil && *it.typ == "episode" && it.seriesID != nil {
			npSeriesIDs[*it.seriesID] = true
		}
	}
	npSeriesNames := s.itemNames(ctx, npSeriesIDs)
	nowPlaying := []any{}
	for _, nr := range nps {
		it, hasItem := npItems[nr.itemID]
		o := newPyObj()
		o.Set("username", npNames[nr.userID])
		name := ""
		if hasItem && it.name != nil {
			name = *it.name
		}
		o.Set("name", name)
		sn := ""
		if hasItem && it.typ != nil && *it.typ == "episode" && it.seriesID != nil {
			sn = npSeriesNames[*it.seriesID]
		}
		o.Set("series_name", sn)
		o.Set("client_name", strPtrOrEmpty(nr.client))
		o.Set("device_name", strPtrOrEmpty(nr.device))
		paused := false
		if nr.paused != nil {
			paused = *nr.paused
		}
		o.Set("is_paused", paused)
		var pos int64
		if nr.posTicks != nil {
			pos = *nr.posTicks
		}
		o.Set("position_ticks", pos)
		var dur int64
		if hasItem && it.durTicks != nil {
			dur = *it.durTicks
		}
		o.Set("duration_ticks", dur)
		st := ""
		if nr.startTime != nil {
			st = pyISO(*nr.startTime)
		}
		o.Set("start_time", st)
		nowPlaying = append(nowPlaying, o)
	}
	today := newPyObj()
	today.Set("plays", todayPlays)
	today.Set("users", todayUsers)
	out := newPyObj()
	out.Set("today", today)
	out.Set("user_ranking", userRanking)
	out.Set("item_ranking", itemRanking)
	out.Set("now_playing", nowPlaying)
	writeJSON(w, http.StatusOK, out)
}

// itemNames 批量取条目名（缺失不入表）。
func (s *Server) itemNames(ctx context.Context, ids map[int64]bool) map[int64]string {
	out := map[int64]string{}
	if len(ids) == 0 {
		return out
	}
	list := make([]int64, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, name FROM emby_items WHERE id = ANY($1)`, list)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name *string
		if err := rows.Scan(&id, &name); err == nil && name != nil {
			out[id] = *name
		}
	}
	return out
}

func strPtrOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ==================== SA 状态 ====================

// checkDiskPressure 对齐 playback_tune.check_disk_pressure("/")。
func checkDiskPressure() *PyObj {
	o := newPyObj()
	o.Set("ok", true)
	o.Set("free_gb", 0.0)
	o.Set("total_gb", 0.0)
	o.Set("use_pct", 0.0)
	o.Set("warning", nil)
	var stat syscall.Statfs_t
	if err := syscall.Statfs("/", &stat); err != nil {
		o.Set("warning", "磁盘检测失败："+err.Error())
		return o
	}
	total := float64(stat.Blocks) * float64(stat.Bsize)
	used := float64(stat.Blocks-stat.Bfree) * float64(stat.Bsize)
	free := float64(stat.Bavail) * float64(stat.Bsize)
	// shutil.disk_usage 的 free 是 Bfree 口径。
	free = float64(stat.Bfree) * float64(stat.Bsize)
	const gb = 1024.0 * 1024 * 1024
	totalGB := total / gb
	freeGB := free / gb
	o.Set("total_gb", pyRoundN(totalGB, 1))
	o.Set("free_gb", pyRoundN(freeGB, 1))
	usePct := 0.0
	if total > 0 {
		usePct = used / total * 100
	}
	o.Set("use_pct", pyRoundN(usePct, 1))
	if freeGB < 10.0 {
		o.Set("ok", false)
		o.Set("warning", "磁盘压力高：/ 仅剩 "+
			strconv.FormatFloat(freeGB, 'f', 1, 64)+
			"GB（阈值 10GB），rclone 会按 --vfs-cache-min-free-space 自动清理缓存；"+
			"如持续告警请调小 --vfs-cache-max-size 或扩容磁盘")
	}
	return o
}

// hAdminSAStatus GET /api/admin/gdrive/sa-status
func (s *Server) hAdminSAStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	saDir := os.Getenv("RCLONE_SA_DIR")
	if saDir == "" {
		saDir = "/sa-accounts"
	}
	saFiles := []string{}
	if entries, err := os.ReadDir(saDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				saFiles = append(saFiles, e.Name())
			}
		}
		sort.Strings(saFiles)
	}
	var currentSA any
	rotationIndex := int64(0)
	saStateOK := true
	statePath := filepath.Join(saDir, ".sa_rotation.json")
	if data, err := os.ReadFile(statePath); err == nil {
		var state struct {
			Index *int64 `json:"index"`
		}
		if jerr := json.Unmarshal(data, &state); jerr != nil {
			saStateOK = false
		} else {
			if state.Index != nil {
				rotationIndex = *state.Index
			}
			if len(saFiles) > 0 {
				idx := rotationIndex % int64(len(saFiles))
				if idx < 0 {
					idx += int64(len(saFiles))
				}
				currentSA = saFiles[idx]
			}
		}
	} else if !os.IsNotExist(err) {
		saStateOK = false
	}
	// rclone 缓存目录大小（递归）。
	cacheDir := "/var/cache/rclone-mp"
	var cacheSize int64
	cacheStatOK := true
	if _, err := os.Stat(cacheDir); err == nil {
		err = filepath.Walk(cacheDir, func(_ string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				cacheSize += info.Size()
			}
			return nil
		})
		if err != nil {
			cacheStatOK = false
		}
	}
	human := "0"
	if cacheSize != 0 {
		human = strconv.FormatFloat(float64(cacheSize)/math.Pow(1024, 3), 'f', 1, 64) + " GB"
	}
	files := []any{}
	for i, f := range saFiles {
		if i >= 20 {
			break
		}
		files = append(files, f)
	}
	out := newPyObj()
	out.Set("sa_count", int64(len(saFiles)))
	out.Set("sa_files", files)
	out.Set("sa_truncated", len(saFiles) > 20)
	out.Set("current_sa", currentSA)
	out.Set("rotation_index", rotationIndex)
	out.Set("sa_state_ok", saStateOK)
	out.Set("disk", checkDiskPressure())
	out.Set("cache_size_bytes", cacheSize)
	out.Set("cache_size_human", human)
	out.Set("cache_stat_ok", cacheStatOK)
	writeJSON(w, http.StatusOK, out)
}
