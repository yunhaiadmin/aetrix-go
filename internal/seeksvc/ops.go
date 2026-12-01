package seeksvc

// emby_server/server_ops.py + scan_queue.py 的可见面移植：运维
// 快照（库/流水/队列/管线/转交/注记）与一键扫描计划。队列执行
// 本体不在 biz 进程：桥接角色（AETRIX_ROLE 非空且非 worker）经
// Redis 推队列（与 Python 同键同载荷），否则进程内记录型队列
// 只对齐响应契约（见 localqueue.go 的差异说明）。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// libraryRow 是 emby_libraries 的行面（ops/scan 共用）。
type libraryRow struct {
	ID            int64
	Name          string
	IsEnabled     bool
	IsVirtual     bool
	Kind          string
	Platform      string
	ItemCount     int64
	Paths         string
	MountIDs      string
	LastScanAt    *time.Time
	ScanStatus    string
	ScanError     *string
	ScanStats     *string
	ScanProgress  *string
	ScanStartedAt *time.Time
	NodeID        *int64
	RealmID       *int64
}

const libraryCols = `id, name, is_enabled, is_virtual, kind, platform,
	item_count, paths, mount_ids, last_scan_at, scan_status, scan_error,
	scan_stats, scan_progress, scan_started_at, node_id, realm_id`

func scanLibrary(row interface{ Scan(dest ...any) error }) (*libraryRow, error) {
	l := &libraryRow{}
	var name, kind, platform, paths, mountIDs, scanStatus *string
	var enabled, virtual *bool
	var itemCount *int64
	err := row.Scan(&l.ID, &name, &enabled, &virtual, &kind, &platform,
		&itemCount, &paths, &mountIDs, &l.LastScanAt, &scanStatus,
		&l.ScanError, &l.ScanStats, &l.ScanProgress, &l.ScanStartedAt,
		&l.NodeID, &l.RealmID)
	if err != nil {
		return nil, err
	}
	l.Name = strOr(name, "")
	l.Kind = strOr(kind, "")
	l.Platform = strOr(platform, "")
	l.Paths = strOr(paths, "")
	l.MountIDs = strOr(mountIDs, "")
	l.ScanStatus = strOr(scanStatus, "")
	l.IsEnabled = enabled != nil && *enabled
	l.IsVirtual = virtual != nil && *virtual
	if itemCount != nil {
		l.ItemCount = *itemCount
	}
	return l, nil
}

// parseIDList 对齐 mounts.parse_id_list。
func parseIDList(raw string) []int64 {
	var out []int64
	seen := map[int64]bool{}
	for _, part := range strings.Split(strings.ReplaceAll(raw, "，", ","), ",") {
		part = strings.TrimSpace(part)
		if !isASCIIDigits(part) {
			continue
		}
		v, err := strconv.ParseInt(part, 10, 64)
		if err != nil || v <= 0 || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func (l *libraryRow) mountIDs() []int64 { return parseIDList(l.MountIDs) }

func (l *libraryRow) pathCount() int {
	n := 0
	for _, p := range strings.Split(l.Paths, ",") {
		if p != "" {
			n++
		}
	}
	return n
}

// decodeScanStats 对齐 server_ops.decode_scan_stats。
func decodeScanStats(raw *string) map[string]any {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return map[string]any{}
	}
	var v any
	dec := json.NewDecoder(strings.NewReader(*raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return map[string]any{}
	}
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// scanMetrics 对齐 server_ops._scan_metrics（键序固定）。
func scanMetrics(stats map[string]any) *Obj {
	o := NewObj()
	for _, k := range []string{"added", "updated", "removed", "probed", "scraped", "repaired", "unchanged", "resurrected"} {
		n, _ := intOf(stats[k])
		o.Set(k, n)
	}
	o.Set("removal_skipped", pyTruthy(stats["removal_skipped"]))
	failedRoots := []any{}
	if fr, ok := stats["failed_roots"].([]any); ok {
		failedRoots = fr
	}
	o.Set("failed_roots", failedRoots)
	o.Set("targeted_scan", pyTruthy(stats["targeted_scan"]))
	o.Set("walk_deferred", pyTruthy(stats["walk_deferred"]))
	o.Set("removal_guard", strOf(stats["removal_guard"]))
	sources := []any{}
	if ss, ok := stats["sources"].([]any); ok {
		for _, one := range ss {
			if _, isMap := one.(map[string]any); isMap {
				sources = append(sources, one)
			}
		}
	}
	o.Set("sources", sources)
	return o
}

// scanResultPayload 对齐 server_ops.scan_result_payload。
func scanResultPayload(lib *libraryRow) any {
	if lib.ScanStatus == "" && lib.LastScanAt == nil {
		return nil
	}
	stats := decodeScanStats(lib.ScanStats)
	status := lib.ScanStatus
	if status == "" {
		status = "success"
	}
	o := NewObj().
		Set("status", status).
		Set("finished_at", pyISO(lib.LastScanAt)).
		Set("duration_ms", stats["duration_ms"])
	metrics := scanMetrics(stats)
	for _, k := range metrics.Keys {
		v, _ := metrics.Get(k)
		o.Set(k, v)
	}
	var errVal any
	if lib.ScanError != nil {
		errVal = *lib.ScanError
	}
	o.Set("error", errVal)
	return o
}

// decodeProgress 对齐 scan_queue._decode_progress。
func decodeProgress(raw *string) any {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil
	}
	var v any
	dec := json.NewDecoder(strings.NewReader(*raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil
	}
	if _, ok := v.(map[string]any); ok {
		return v
	}
	return nil
}

// livePayload 对齐 server_ops 的 live_payload（进程内任务面）。
func (s *Service) livePayload(lib *libraryRow) any {
	running, _ := s.localQueue.snapshotParts()
	for _, t := range running {
		if t.LibraryID == lib.ID {
			return t.asDict(false)
		}
	}
	if lib.ScanStatus == "running" {
		o := NewObj().
			Set("library_id", lib.ID).
			Set("name", lib.Name).
			Set("state", "running").
			Set("source", "other").
			Set("message", "正在由归属节点扫描（进度只在执行那台机器上）").
			Set("progress", decodeProgress(lib.ScanProgress))
		return o
	}
	return nil
}

// libraryPayload 对齐 server_ops._library_payload。
func (s *Service) libraryPayload(lib *libraryRow) *Obj {
	live := s.livePayload(lib)
	state := "idle"
	if live != nil {
		if lo, ok := live.(*Obj); ok {
			if v, has := lo.Get("state"); has {
				state = strOf(v)
			}
		}
	}
	return NewObj().
		Set("id", lib.ID).
		Set("name", lib.Name).
		Set("enabled", lib.IsEnabled).
		Set("virtual", lib.IsVirtual).
		Set("platform", lib.Platform).
		Set("item_count", lib.ItemCount).
		Set("paths", int64(lib.pathCount())).
		Set("mount_ids", int64ListAny(lib.mountIDs())).
		Set("last_scan_at", pyISO(lib.LastScanAt)).
		Set("last_scan", scanResultPayload(lib)).
		Set("live", live).
		Set("state", state)
}

// scopeLibraries 对齐 server_ops.scope_libraries。
func (s *Service) scopeLibraries(ctx context.Context, q Querier, server *ServerRow, includeUnassigned bool) (targets, unassigned []*libraryRow, err error) {
	sql := `SELECT ` + libraryCols + ` FROM emby_libraries`
	args := []any{}
	if server.RealmID != nil {
		sql += ` WHERE (realm_id IS NULL OR realm_id = $1)`
		args = append(args, *server.RealmID)
	}
	sql += ` ORDER BY id`
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var all []*libraryRow
	for rows.Next() {
		l, err := scanLibrary(rows)
		if err != nil {
			return nil, nil, err
		}
		all = append(all, l)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	var assigned []*libraryRow
	for _, l := range all {
		if l.NodeID == nil {
			unassigned = append(unassigned, l)
		} else if server.ID != 0 && *l.NodeID == server.ID {
			assigned = append(assigned, l)
		}
	}
	if includeUnassigned {
		targets = append(assigned, unassigned...)
	} else {
		targets = assigned
	}
	return targets, unassigned, nil
}

// recentScanRuns 对齐 server_ops.recent_scan_runs。
func (s *Service) recentScanRuns(ctx context.Context, q Querier, libraryIDs []int64, limit int64) ([]*Obj, error) {
	out := []*Obj{}
	if len(libraryIDs) == 0 {
		return out, nil
	}
	hits := limit
	if hits < 0 {
		hits = 0
	}
	if hits > 200 {
		hits = 200
	}
	if hits == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx,
		`SELECT id, library_id, status, trigger, started_at, finished_at,
		 duration_ms, stats, error
		 FROM emby_scan_runs WHERE library_id = ANY($1)
		 ORDER BY id DESC LIMIT $2`, libraryIDs, hits)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, libID int64
		var status, trigger, statsRaw, errRaw *string
		var started, finished *time.Time
		var duration *int64
		if err := rows.Scan(&id, &libID, &status, &trigger, &started, &finished, &duration, &statsRaw, &errRaw); err != nil {
			return nil, err
		}
		stats := decodeScanStats(statsRaw)
		dur := any(nil)
		if duration != nil {
			dur = *duration
		} else if stats["duration_ms"] != nil {
			dur = stats["duration_ms"]
		}
		o := NewObj().
			Set("id", id).
			Set("status", strOr(status, "")).
			Set("trigger", strOr(trigger, "")).
			Set("started_at", pyISO(started)).
			Set("finished_at", pyISO(finished)).
			Set("duration_ms", dur)
		metrics := scanMetrics(stats)
		for _, k := range metrics.Keys {
			v, _ := metrics.Get(k)
			o.Set(k, v)
		}
		var errVal any
		if errRaw != nil {
			errVal = *errRaw
		}
		o.Set("error", errVal)
		o.Set("library_id", libID)
		out = append(out, o)
	}
	return out, rows.Err()
}

// ---------------- 队列快照 ----------------

func (s *Service) scanQueueEnabled() bool {
	raw := strings.ToLower(strings.TrimSpace(s.envGet("EMBY_SCAN_QUEUE", "1")))
	return raw != "0" && raw != "false" && raw != "no"
}

func (s *Service) scanMaxParallel() int {
	raw := strings.TrimSpace(s.envGet("EMBY_SCAN_MAX_PARALLEL", ""))
	n, err := strconv.Atoi(raw)
	if err != nil {
		n = 2
	}
	if n < 1 {
		n = 1
	}
	if n > 8 {
		n = 8
	}
	return n
}

func (s *Service) scanMountSerial() bool {
	raw := strings.ToLower(strings.TrimSpace(s.envGet("EMBY_SCAN_MOUNT_SERIAL", "1")))
	return raw != "0" && raw != "false" && raw != "no"
}

func (s *Service) scanHistoryLimit() int {
	raw := strings.TrimSpace(s.envGet("EMBY_SCAN_QUEUE_HISTORY", ""))
	n, err := strconv.Atoi(raw)
	if err != nil {
		n = 12
	}
	if n < 0 {
		n = 0
	}
	if n > 50 {
		n = 50
	}
	return n
}

// isBridgeRole 对齐 scan_queue._is_bridge_role。
func (s *Service) isBridgeRole() bool {
	role := s.envGet("AETRIX_ROLE", "")
	return role != "" && role != "worker"
}

// queueSnapshot 对齐 scan_queue.snapshot 的可见面（executor_view
// 分支与进程内分支）。
func (s *Service) queueSnapshot(ctx context.Context, q Querier) (*Obj, error) {
	var redisWaiting []any
	bridge := s.isBridgeRole()
	if bridge {
		if client := s.respClient(); client != nil {
			if items, err := client.LRange(ctx, "aetrix:scan:queue", 0, -1); err == nil {
				redisWaiting = []any{}
				for i, raw := range items {
					var payload map[string]any
					dec := json.NewDecoder(strings.NewReader(raw))
					dec.UseNumber()
					if err := dec.Decode(&payload); err != nil || payload == nil {
						continue
					}
					libID, _ := intOf(payload["library_id"])
					trigger := strOf(payload["trigger"])
					if trigger == "" {
						trigger = "manual"
					}
					redisWaiting = append(redisWaiting, NewObj().
						Set("library_id", libID).
						Set("trigger", trigger).
						Set("state", "queued").
						Set("position", int64(i+1)).
						Set("via", "redis"))
				}
			}
		}
	}
	view := "panel"
	var running, waiting, history []any
	running = []any{}
	waiting = []any{}
	history = []any{}
	if redisWaiting != nil {
		view = "db"
		waiting = redisWaiting
		// executor_view：running/history 从库内行组装
		r, h, err := s.executorQueueParts(ctx, q)
		if err != nil {
			// Python 读库异常 → {running: [], history: [], waiting: 原样}
			return NewObj().
				Set("view", view).
				Set("enabled", s.scanQueueEnabled()).
				Set("max_parallel", int64(s.scanMaxParallel())).
				Set("mount_serial", s.scanMountSerial()).
				Set("running", []any{}).
				Set("waiting", waiting).
				Set("history", []any{}).
				Set("mount_names", NewObj()).
				Set("remote", remoteStatsObj()), nil
		}
		running, history = r, h
		// waiting 补 name
		names := map[int64]string{}
		for _, grp := range [][]any{running, history} {
			for _, item := range grp {
				if o, ok := item.(*Obj); ok {
					if idv, has := o.Get("library_id"); has {
						if nm, has2 := o.Get("name"); has2 {
							if id, ok3 := intOf(idv); ok3 {
								names[id] = strOf(nm)
							}
						}
					}
				}
			}
		}
		missing := []int64{}
		for _, item := range waiting {
			if o, ok := item.(*Obj); ok {
				if idv, has := o.Get("library_id"); has {
					if id, ok3 := intOf(idv); ok3 {
						if _, known := names[id]; !known {
							missing = append(missing, id)
						}
					}
				}
			}
		}
		if len(missing) > 0 {
			nrows, err := q.Query(ctx,
				`SELECT id, name FROM emby_libraries WHERE id = ANY($1)`, missing)
			if err == nil {
				defer nrows.Close()
				for nrows.Next() {
					var id int64
					var nm *string
					if err := nrows.Scan(&id, &nm); err == nil {
						names[id] = strOr(nm, "")
					}
				}
			}
		}
		for _, item := range waiting {
			if o, ok := item.(*Obj); ok {
				if idv, has := o.Get("library_id"); has {
					if id, ok3 := intOf(idv); ok3 {
						o.Set("name", names[id])
					}
				}
			}
		}
	} else {
		// 进程内分支
		runTasks, waitTasks := s.localQueue.snapshotParts()
		for _, t := range runTasks {
			running = append(running, t.asDict(false))
		}
		for _, t := range waitTasks {
			waiting = append(waiting, t.asDict(true))
		}
		// history：Go biz 进程无已完成任务记录（任务不执行），恒空。
	}
	return NewObj().
		Set("view", view).
		Set("enabled", s.scanQueueEnabled()).
		Set("max_parallel", int64(s.scanMaxParallel())).
		Set("mount_serial", s.scanMountSerial()).
		Set("running", running).
		Set("waiting", waiting).
		Set("history", history).
		Set("mount_names", NewObj()).
		Set("remote", remoteStatsObj()), nil
}

func remoteStatsObj() *Obj {
	return NewObj().
		Set("lists", int64(0)).
		Set("reused", int64(0)).
		Set("inflight", int64(0)).
		Set("peak_inflight", int64(0)).
		Set("last_at", nil)
}

// executorQueueParts 对齐 snapshot 的 executor_view 组装（running
// 按 scan_started_at asc、history 按 last_scan_at desc 限量）。
func (s *Service) executorQueueParts(ctx context.Context, q Querier) (running, history []any, err error) {
	running = []any{}
	history = []any{}
	rrows, err := q.Query(ctx,
		`SELECT `+libraryCols+` FROM emby_libraries
		 WHERE scan_status = 'running'
		 ORDER BY scan_started_at ASC NULLS LAST, id ASC`)
	if err != nil {
		return nil, nil, err
	}
	defer rrows.Close()
	var runLibs []*libraryRow
	for rrows.Next() {
		l, err := scanLibrary(rrows)
		if err != nil {
			return nil, nil, err
		}
		runLibs = append(runLibs, l)
	}
	if err := rrows.Err(); err != nil {
		return nil, nil, err
	}
	now := wallNow()
	for _, lib := range runLibs {
		base := dbTaskBase(lib)
		base.Set("state", "running")
		startedISO := ""
		var startedPtr *time.Time
		if lib.ScanStartedAt != nil {
			startedISO = lib.ScanStartedAt.Format("2006-01-02T15:04:05")
			startedPtr = lib.ScanStartedAt
		}
		base.Set("requested_at", startedISO)
		base.Set("started_at", pyISOSeconds(startedPtr))
		if lib.ScanStartedAt != nil {
			base.Set("duration_ms", int64(now.Sub(*lib.ScanStartedAt)/time.Millisecond))
		}
		progress := decodeProgress(lib.ScanProgress)
		if progress != nil {
			if pm, ok := progress.(map[string]any); ok {
				if n, ok2 := intOf(pm["remote_lists"]); ok2 {
					base.Set("remote_lists", n)
				}
				if n, ok2 := intOf(pm["remote_reused"]); ok2 {
					base.Set("remote_reused", n)
				}
			}
		}
		base.Set("progress", progress)
		running = append(running, base)
	}
	limit := s.scanHistoryLimit()
	if limit > 0 {
		hrows, err := q.Query(ctx,
			`SELECT `+libraryCols+` FROM emby_libraries
			 WHERE last_scan_at IS NOT NULL
			 ORDER BY last_scan_at DESC LIMIT $1`, limit)
		if err != nil {
			return nil, nil, err
		}
		defer hrows.Close()
		for hrows.Next() {
			lib, err := scanLibrary(hrows)
			if err != nil {
				return nil, nil, err
			}
			base := dbTaskBase(lib)
			state := "done"
			if lib.ScanStatus == "failed" {
				state = "failed"
			}
			base.Set("state", state)
			status := lib.ScanStatus
			if status == "" {
				status = "success"
			}
			base.Set("result", status)
			var errVal any
			if lib.ScanError != nil {
				errVal = *lib.ScanError
			}
			base.Set("error", errVal)
			finishedISO := ""
			if lib.LastScanAt != nil {
				finishedISO = lib.LastScanAt.Format("2006-01-02T15:04:05")
			}
			base.Set("requested_at", finishedISO)
			base.Set("finished_at", pyISOSeconds(lib.LastScanAt))
			stats := decodeScanStats(lib.ScanStats)
			base.Set("duration_ms", stats["duration_ms"])
			for _, k := range []string{"added", "updated", "removed"} {
				n, _ := intOf(stats[k])
				base.Set(k, n)
			}
			history = append(history, base)
		}
		if err := hrows.Err(); err != nil {
			return nil, nil, err
		}
	}
	return running, history, nil
}

// dbTaskBase 对齐 snapshot 的 _db_task_base。
func dbTaskBase(lib *libraryRow) *Obj {
	return NewObj().
		Set("library_id", lib.ID).
		Set("name", lib.Name).
		Set("trigger", "").
		Set("state", "running").
		Set("mount_ids", []any{}).
		Set("local_sources", int64(0)).
		Set("requested_at", "").
		Set("started_at", nil).
		Set("finished_at", nil).
		Set("queued_ms", int64(0)).
		Set("duration_ms", nil).
		Set("waiting_for", []any{}).
		Set("result", nil).
		Set("error", nil).
		Set("request_count", int64(1)).
		Set("remote_lists", int64(0)).
		Set("remote_reused", int64(0)).
		Set("progress", nil).
		Set("via", "db")
}

// queuePayload 对齐 server_ops._queue_payload（按库范围过滤；
// mount_names 恒 {} —— Python 现行行为逐字复刻，见 summary 注记）。
func (s *Service) queuePayload(ctx context.Context, q Querier, scopeIDs map[int64]bool) (*Obj, error) {
	snap, err := s.queueSnapshot(ctx, q)
	if err != nil {
		return nil, err
	}
	filter := func(key string) []any {
		v, _ := snap.Get(key)
		list, _ := v.([]any)
		out := []any{}
		for _, item := range list {
			if o, ok := item.(*Obj); ok {
				if idv, has := o.Get("library_id"); has {
					if id, ok3 := intOf(idv); ok3 && scopeIDs[id] {
						out = append(out, o)
					}
				}
			}
		}
		return out
	}
	enabled, _ := snap.Get("enabled")
	maxPar, _ := snap.Get("max_parallel")
	mountSerial, _ := snap.Get("mount_serial")
	view, _ := snap.Get("view")
	remote, _ := snap.Get("remote")
	return NewObj().
		Set("view", view).
		Set("enabled", pyTruthy(enabled)).
		Set("max_parallel", maxPar).
		Set("mount_serial", pyTruthy(mountSerial)).
		Set("running", filter("running")).
		Set("waiting", filter("waiting")).
		Set("history", filter("history")).
		Set("mount_names", NewObj()).
		Set("remote", remote), nil
}

// pipelinePayload 对齐 server_ops._pipeline_payload。
func (s *Service) pipelinePayload(ctx context.Context, q Querier, libraryIDs []int64) (*Obj, error) {
	if len(libraryIDs) == 0 {
		return NewObj().
			Set("items", int64(0)).
			Set("enrich", NewObj()).
			Set("probe", NewObj()).
			Set("repair", NewObj().Set("total", int64(0)).Set("items", []any{})).
			Set("note", "这个范围里还没有媒体库"), nil
	}
	countByStatus := func(column string) (*Obj, error) {
		rows, err := q.Query(ctx,
			`SELECT COALESCE(`+column+`, ''), count(*) FROM emby_items
			 WHERE library_id = ANY($1) GROUP BY `+column, libraryIDs)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := NewObj()
		for rows.Next() {
			var status string
			var cnt int64
			if err := rows.Scan(&status, &cnt); err != nil {
				return nil, err
			}
			if status == "" {
				status = "unknown"
			}
			out.Set(status, cnt)
		}
		return out, rows.Err()
	}
	enrich, err := countByStatus("enrich_status")
	if err != nil {
		return nil, err
	}
	probe, err := countByStatus("probe_status")
	if err != nil {
		return nil, err
	}
	var itemsTotal int64
	if err := q.QueryRow(ctx,
		`SELECT count(*) FROM emby_items WHERE library_id = ANY($1)`, libraryIDs).Scan(&itemsTotal); err != nil {
		return nil, err
	}
	var repairTotal int64
	if err := q.QueryRow(ctx,
		`SELECT count(*) FROM emby_items
		 WHERE library_id = ANY($1) AND repair_requested_at IS NOT NULL`, libraryIDs).Scan(&repairTotal); err != nil {
		return nil, err
	}
	rrows, err := q.Query(ctx,
		`SELECT id, guid, name, item_type, library_id, repair_requested_at, file_path
		 FROM emby_items
		 WHERE library_id = ANY($1) AND repair_requested_at IS NOT NULL
		 ORDER BY repair_requested_at DESC LIMIT 20`, libraryIDs)
	if err != nil {
		return nil, err
	}
	defer rrows.Close()
	repairItems := []any{}
	for rrows.Next() {
		var id, libID int64
		var guid, name, itemType, filePath *string
		var requested *time.Time
		if err := rrows.Scan(&id, &guid, &name, &itemType, &libID, &requested, &filePath); err != nil {
			return nil, err
		}
		exists := false
		if filePath != nil && *filePath != "" {
			if isFile, serr := osStatFile(*filePath); serr == nil && isFile {
				exists = true
			}
		}
		repairItems = append(repairItems, NewObj().
			Set("id", strOr(guid, "")).
			Set("name", strOr(name, "")).
			Set("type", strOr(itemType, "")).
			Set("library_id", libID).
			Set("requested_at", pyISO(requested)).
			Set("file_exists", exists))
	}
	if err := rrows.Err(); err != nil {
		return nil, err
	}
	return NewObj().
		Set("items", itemsTotal).
		Set("enrich", enrich).
		Set("probe", probe).
		Set("repair", NewObj().Set("total", repairTotal).Set("items", repairItems)), nil
}

// handoffPayload 对齐 server_ops._handoff_payload。
func (s *Service) handoffPayload(ctx context.Context, q Querier, realmID *int64, limit int64) (*Obj, error) {
	if realmID == nil {
		return NewObj().
			Set("scope", "none").
			Set("total", int64(0)).
			Set("items", []any{}).
			Set("note", "这台服务器没有归属服，无法按服看内容转交"), nil
	}
	if limit <= 0 {
		limit = 1
	}
	var total int64
	if err := q.QueryRow(ctx,
		`SELECT count(*) FROM movie_requests
		 WHERE realm_id = $1 AND push_target IS NOT NULL AND push_target <> ''`,
		*realmID).Scan(&total); err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx,
		`SELECT id, movie_name, type, season, status, push_target, push_status,
		 push_message, pushed_at
		 FROM movie_requests
		 WHERE realm_id = $1 AND push_target IS NOT NULL AND push_target <> ''
		 ORDER BY id DESC LIMIT $2`, *realmID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var id int64
		var name, typ, season, status, target, pstatus, pmsg *string
		var pushed *time.Time
		if err := rows.Scan(&id, &name, &typ, &season, &status, &target, &pstatus, &pmsg, &pushed); err != nil {
			return nil, err
		}
		items = append(items, NewObj().
			Set("id", id).
			Set("movie_name", strOr(name, "")).
			Set("type", strOrNil(typ)).
			Set("season", strOrNil(season)).
			Set("status", strOr(status, "")).
			Set("push_target", strOrNil(target)).
			Set("push_status", strOrNil(pstatus)).
			Set("push_message", strOrNil(pmsg)).
			Set("pushed_at", pyISO(pushed)))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return NewObj().
		Set("scope", "realm").
		Set("realm_id", *realmID).
		Set("total", total).
		Set("items", items).
		Set("note", "内容转交是服级的：MoviePilot / qBittorrent 自己找片、下载与整理入库，EA 只在扫描时入库"), nil
}

// OpsSnapshot 对齐 server_ops.ops_snapshot。
func (s *Service) OpsSnapshot(ctx context.Context, server *ServerRow, includeUnassigned bool, runsLimit int64) (*Obj, error) {
	q := s.deps.Pool
	targets, unassigned, err := s.scopeLibraries(ctx, q, server, includeUnassigned)
	if err != nil {
		return nil, err
	}
	limit := runsLimit
	if limit == 0 {
		limit = 40
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 200 {
		limit = 200
	}
	ids := make([]int64, len(targets))
	names := map[int64]string{}
	for i, l := range targets {
		ids[i] = l.ID
		names[l.ID] = l.Name
	}
	runs, err := s.recentScanRuns(ctx, q, ids, limit)
	if err != nil {
		return nil, err
	}
	for _, run := range runs {
		libIDv, _ := run.Get("library_id")
		libID, _ := intOf(libIDv)
		run.Set("library_name", names[libID])
	}
	var enabledLibs []*libraryRow
	for _, l := range targets {
		if l.IsEnabled && !l.IsVirtual && l.Kind != "dynamic" {
			enabledLibs = append(enabledLibs, l)
		}
	}
	libObjs := make([]any, len(targets))
	for i, l := range targets {
		libObjs[i] = s.libraryPayload(l)
	}
	scopeIDs := map[int64]bool{}
	for _, id := range ids {
		scopeIDs[id] = true
	}
	queue, err := s.queuePayload(ctx, q, scopeIDs)
	if err != nil {
		return nil, err
	}
	pipeline, err := s.pipelinePayload(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	handoff, err := s.handoffPayload(ctx, q, server.RealmID, 10)
	if err != nil {
		return nil, err
	}
	notes := opsNotes(targets, unassigned, enabledLibs, len(runs), server)
	var realmVal any
	if server.RealmID != nil {
		realmVal = *server.RealmID
	}
	return NewObj().
		Set("server_id", server.ID).
		Set("realm_id", realmVal).
		Set("scope", NewObj().
			Set("include_unassigned", includeUnassigned).
			Set("libraries", int64(len(targets))).
			Set("enabled", int64(len(enabledLibs))).
			Set("unassigned", int64(len(unassigned))).
			Set("runs_limit", limit).
			Set("scan_cap", int64(200))).
		Set("libraries", libObjs).
		Set("runs", objsToAny(runs)).
		Set("queue", queue).
		Set("pipeline", pipeline).
		Set("handoff", handoff).
		Set("notes", notes), nil
}

func objsToAny(objs []*Obj) []any {
	out := make([]any, len(objs))
	for i, o := range objs {
		out[i] = o
	}
	return out
}

// opsNotes 对齐 server_ops._notes（顺序固定）。
func opsNotes(targets, unassigned, enabled []*libraryRow, runsCount int, server *ServerRow) []any {
	notes := []any{}
	if len(targets) == 0 {
		notes = append(notes, "这个范围里还没有媒体库：去「媒体库」页把库分配给这台节点（或设为未分配、由面板扫描）")
	}
	if len(unassigned) > 0 {
		notes = append(notes, fmt.Sprintf("同服还有 %d 个库没分配给任何节点：由面板扫描，不算在这台节点名下", len(unassigned)))
	}
	virtuals := 0
	for _, l := range targets {
		if l.IsVirtual {
			virtuals++
		}
	}
	if virtuals > 0 {
		notes = append(notes, fmt.Sprintf("其中 %d 个是虚拟库：没有自己的目录，不参与扫描", virtuals))
	}
	if len(enabled) > 0 {
		text := fmt.Sprintf("一键扫描会把这 %d 个启用库推入扫描队列", len(enabled))
		if len(enabled) > 200 {
			text += "（上限 200 个）"
		}
		notes = append(notes, text)
	} else {
		notes = append(notes, "没有可扫的启用库：先在「媒体库」页启用至少一个库")
	}
	if runsCount == 0 {
		notes = append(notes, "还没有扫描流水：这些库从没被扫过，或流水已被回收")
	}
	if server.NodeKey == "" {
		notes = append(notes, "这台还没有登记 NODE_KEY：面板无法把媒体库分配给它（单台 EA 不影响，扫描仍由面板代跑）")
	}
	return notes
}

// ---------------- 扫描计划 ----------------

// selfNodeID 对齐 nodes.self_node_id（env NODE_KEY/EMBY_NODE_KEY →
// remote_servers 行 id）。
func (s *Service) selfNodeID(ctx context.Context, q Querier) *int64 {
	key := strings.TrimSpace(s.envGet("NODE_KEY", ""))
	if key == "" {
		key = strings.TrimSpace(s.envGet("EMBY_NODE_KEY", ""))
	}
	if key == "" {
		return nil
	}
	var id *int64
	err := q.QueryRow(ctx,
		`SELECT id FROM remote_servers WHERE node_key = $1`, key).Scan(&id)
	if err != nil {
		return nil
	}
	return id
}

// libraryOwner 对齐 server_ops 的库归属节点查询（nodes.library_owner）。
func (s *Service) libraryOwner(ctx context.Context, q Querier, lib *libraryRow) (*ServerRow, error) {
	if lib.NodeID == nil {
		return nil, nil
	}
	return s.getServer(ctx, q, *lib.NodeID)
}

// scanPlanEntry 是 scan_plan 的一条结果。
type scanPlanEntry struct {
	Kind string // queued / already / forwarded / failed / skipped
	Obj  *Obj
}

// ScanPlan 对齐 server_ops.scan_plan（返回五组）。
func (s *Service) ScanPlan(ctx context.Context, server *ServerRow, includeUnassigned bool) (queued, already, forwarded, failed, skipped []*Obj, err error) {
	q := s.deps.Pool
	targets, _, err := s.scopeLibraries(ctx, q, server, includeUnassigned)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	selfID := s.selfNodeID(ctx, q)
	admitted := 0
	mountOwner := map[int64]int64{}
	for _, lib := range targets {
		if lib.IsVirtual {
			skipped = append(skipped, NewObj().Set("id", lib.ID).Set("name", lib.Name).Set("reason", "虚拟库没有自己的目录"))
			continue
		}
		if lib.Kind == "dynamic" {
			skipped = append(skipped, NewObj().Set("id", lib.ID).Set("name", lib.Name).Set("reason", "动态库没有自己的目录"))
			continue
		}
		if !lib.IsEnabled {
			skipped = append(skipped, NewObj().Set("id", lib.ID).Set("name", lib.Name).Set("reason", "已停用"))
			continue
		}
		if admitted >= 200 {
			skipped = append(skipped, NewObj().Set("id", lib.ID).Set("name", lib.Name).Set("reason", "超过单次上限 200 个，本次未推"))
			continue
		}
		admitted++
		owner, err := s.libraryOwner(ctx, q, lib)
		if err != nil {
			return nil, nil, nil, nil, nil, err
		}
		if owner != nil && (selfID == nil || owner.ID != *selfID) {
			forwarded = append(forwarded, NewObj().
				Set("id", lib.ID).Set("name", lib.Name).
				Set("node_id", owner.ID).Set("node_name", owner.Name).
				Set("url", owner.URL))
			continue
		}
		created, task := s.enqueueScan(ctx, lib)
		_ = task
		if created {
			queued = append(queued, NewObj().Set("id", lib.ID).Set("name", lib.Name).Set("message", ""))
		} else {
			state := ""
			if task != nil {
				if v, has := task.Get("state"); has {
					state = strOf(v)
				}
			}
			already = append(already, NewObj().Set("id", lib.ID).Set("name", lib.Name).Set("message", "").Set("state", state))
		}
	}
	_ = mountOwner
	if queued == nil {
		queued = []*Obj{}
	}
	if already == nil {
		already = []*Obj{}
	}
	if forwarded == nil {
		forwarded = []*Obj{}
	}
	if failed == nil {
		failed = []*Obj{}
	}
	if skipped == nil {
		skipped = []*Obj{}
	}
	return queued, already, forwarded, failed, skipped, nil
}

// enqueueScan 对齐 scan_queue.enqueue 的分发：桥接 + Redis 可用 →
// Redis 推队列；否则进程内记录型队列。返回 (created, task 字典)。
func (s *Service) enqueueScan(ctx context.Context, lib *libraryRow) (bool, *Obj) {
	if s.isBridgeRole() {
		if client := s.respClient(); client != nil {
			if created, task, err := client.PushScanRequest(ctx, lib.ID, "manual", false); err == nil {
				return created, task
			} else {
				s.deps.Log.Warn("Redis 入队失败，回退进程内队列", "error", err)
			}
		}
	}
	mountOwner := map[int64]int64{}
	running, _ := s.localQueue.snapshotParts()
	for _, t := range running {
		for _, m := range t.MountIDs {
			mountOwner[m] = t.LibraryID
		}
	}
	created, task := s.localQueue.enqueue(lib, "manual", s.scanMaxParallel(), mountOwner)
	return created, task.asDict(true)
}

// OpsScanMessage 对齐 api/servers.py 的 _ops_scan_message。
func OpsScanMessage(queued, already, forwarded, failed, skipped []*Obj) string {
	var parts []string
	if len(queued) > 0 {
		text := fmt.Sprintf("已推入扫描队列 %d 个库", len(queued))
		started := 0
		for _, item := range queued {
			if v, has := item.Get("message"); has && strOf(v) != "" {
				started++
			}
		}
		if started > 0 {
			text += fmt.Sprintf("（其中 %d 个已开始）", started)
		}
		parts = append(parts, text)
	}
	if len(already) > 0 {
		parts = append(parts, fmt.Sprintf("%d 个已在队列或正在扫", len(already)))
	}
	if len(forwarded) > 0 {
		parts = append(parts, fmt.Sprintf("%d 个已转发给归属节点", len(forwarded)))
	}
	if len(failed) > 0 {
		parts = append(parts, fmt.Sprintf("%d 个转发失败", len(failed)))
	}
	if len(skipped) > 0 {
		parts = append(parts, fmt.Sprintf("%d 个被跳过（停用 / 虚拟库 / 超出单次上限）", len(skipped)))
	}
	if len(parts) == 0 {
		return "没有可扫的启用库"
	}
	return strings.Join(parts, "；")
}

var _ = pgx.ErrNoRows

// osStatFile 是 os.Stat 的薄封装（pipeline 的 file_exists 判定）。
func osStatFile(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	return !info.IsDir(), nil
}
