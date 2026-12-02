package biz

// 扫描队列 API 读面 + 取消（D-S4-10）与库级重刮（rescrape）。
// biz 恒为桥接/面板角色（不执行扫描）：桥接形态（AETRIX_ROLE 已设
// 且非 worker）下 waiting 从 Redis 队列读、running/history 从库里
// 合成（_executor_view 口径）；单体形态下三列为空、view="panel"。
// rescrape 经共享队列入队（trigger=rescrape + scrape_policy 载荷
// 扩展，worker 侧 scanqueue 已支持）——与 Python 在 API 进程内起
// 线程的拓扑差异登记 §17。

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	scanQueueKey      = "aetrix:scan:queue"
	scanDedupKey      = "aetrix:scan:dedup"
	scanProcessingKey = "aetrix:scan:processing"
)

// bridgeRole 对齐 scan_queue._is_bridge_role。
func bridgeRole() bool {
	role := os.Getenv("AETRIX_ROLE")
	return role != "" && role != "worker"
}

func scanQueueEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("EMBY_SCAN_QUEUE")))
	if v == "" {
		v = "1"
	}
	return v != "0" && v != "false" && v != "no" && v != "off"
}

func scanMountSerial() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("EMBY_SCAN_MOUNT_SERIAL")))
	if v == "" {
		v = "1"
	}
	return v != "0" && v != "false" && v != "no" && v != "off"
}

func scanMaxParallel() int64 {
	return envIntRange("EMBY_SCAN_MAX_PARALLEL", 2, 1, 8)
}

func scanHistorySize() int64 {
	return envIntRange("EMBY_SCAN_QUEUE_HISTORY", 12, 0, 50)
}

// envIntRange 对齐 env_int(name, def, min, max)。
func envIntRange(name string, def, min, max int64) int64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func redisStrList(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func redisInt(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case string:
		n, _ := strconv.ParseInt(t, 10, 64)
		return n
	}
	return 0
}

// scanWaitingRedis 读 Redis 排队列表（桥接形态）；redis 不可用返回
// (nil, false) 表示回退面板形态。
func scanWaitingRedis() ([]any, bool) {
	rc := svcRedis()
	if rc == nil {
		return nil, false
	}
	v, err := rc.do("LRANGE", scanQueueKey, "0", "-1")
	if err != nil {
		return nil, false
	}
	raws := redisStrList(v)
	waiting := []any{}
	for idx, raw := range raws {
		parsed, perr := ParsePyJSON([]byte(raw))
		if perr != nil {
			continue
		}
		obj, isObj := parsed.(*PyObj)
		if !isObj || obj == nil {
			continue
		}
		libID := int64(0)
		if lv, has := obj.Get("library_id"); has {
			libID = pyIntOf(lv)
		}
		trigger := "manual"
		if tv, has := obj.Get("trigger"); has {
			if ts, isStr := tv.(string); isStr && ts != "" {
				trigger = ts
			}
		}
		waiting = append(waiting, newPyObj().
			withKV("library_id", libID).
			withKV("trigger", trigger).
			withKV("state", "queued").
			withKV("position", int64(idx+1)).
			withKV("via", "redis"))
	}
	return waiting, true
}

// dbTaskBase 对齐 _db_task_base。
func dbTaskBase(libID int64, name string) *PyObj {
	return newPyObj().
		withKV("library_id", libID).
		withKV("name", name).
		withKV("trigger", "").
		withKV("state", "running").
		withKV("mount_ids", []any{}).
		withKV("local_sources", int64(0)).
		withKV("requested_at", "").
		withKV("started_at", nil).
		withKV("finished_at", nil).
		withKV("queued_ms", int64(0)).
		withKV("duration_ms", nil).
		withKV("waiting_for", []any{}).
		withKV("result", nil).
		withKV("error", nil).
		withKV("request_count", int64(1)).
		withKV("remote_lists", int64(0)).
		withKV("remote_reused", int64(0)).
		withKV("progress", nil).
		withKV("via", "db")
}

type scanLibRow struct {
	ID            int64
	Name          string
	ScanStatus    *string
	ScanStartedAt *time.Time
	LastScanAt    *time.Time
	ScanProgress  *string
	ScanStats     *string
	ScanError     *string
}

func decodeProgressObj(raw *string) *PyObj {
	if raw == nil || *raw == "" {
		return nil
	}
	v, err := ParsePyJSON([]byte(*raw))
	if err != nil {
		return nil
	}
	obj, isObj := v.(*PyObj)
	if !isObj {
		return nil
	}
	return obj
}

func decodeStatsObj(raw *string) *PyObj {
	return decodeProgressObj(raw)
}

func isoSeconds(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Format("2006-01-02T15:04:05")
}

// executorView 对齐 _executor_view（读库失败三列退化）。
func (s *Server) executorView(ctx context.Context, waiting []any) (running, history, waitingOut []any) {
	waitingOut = waiting
	rows, err := s.pool.Query(ctx, `
		SELECT id, COALESCE(name, ''), scan_status, scan_started_at,
		       last_scan_at, scan_progress, scan_stats, scan_error
		FROM emby_libraries
		WHERE scan_status = 'running'
		ORDER BY scan_started_at ASC, id ASC`)
	if err != nil {
		return []any{}, []any{}, waitingOut
	}
	var runningLibs []scanLibRow
	names := map[int64]string{}
	for rows.Next() {
		var lib scanLibRow
		if rows.Scan(&lib.ID, &lib.Name, &lib.ScanStatus, &lib.ScanStartedAt,
			&lib.LastScanAt, &lib.ScanProgress, &lib.ScanStats, &lib.ScanError) == nil {
			runningLibs = append(runningLibs, lib)
			names[lib.ID] = lib.Name
		}
	}
	rows.Close()
	hrows, err := s.pool.Query(ctx, `
		SELECT id, COALESCE(name, ''), scan_status, scan_started_at,
		       last_scan_at, scan_progress, scan_stats, scan_error
		FROM emby_libraries
		WHERE last_scan_at IS NOT NULL
		ORDER BY last_scan_at DESC LIMIT $1`, scanHistorySize())
	if err != nil {
		return []any{}, []any{}, waitingOut
	}
	var historyLibs []scanLibRow
	for hrows.Next() {
		var lib scanLibRow
		if hrows.Scan(&lib.ID, &lib.Name, &lib.ScanStatus, &lib.ScanStartedAt,
			&lib.LastScanAt, &lib.ScanProgress, &lib.ScanStats, &lib.ScanError) == nil {
			historyLibs = append(historyLibs, lib)
			names[lib.ID] = lib.Name
		}
	}
	hrows.Close()
	running = []any{}
	now := nowNaive()
	for _, lib := range runningLibs {
		data := dbTaskBase(lib.ID, lib.Name)
		stored := decodeProgressObj(lib.ScanProgress)
		var startedIso any
		var durationMs any
		if lib.ScanStartedAt != nil {
			startedIso = isoSeconds(lib.ScanStartedAt)
			durationMs = int64(now.Sub(*lib.ScanStartedAt).Milliseconds())
		}
		data.withKV("state", "running")
		data.withKV("requested_at", anyStrOrEmpty(startedIso))
		data.withKV("started_at", startedIso)
		data.withKV("duration_ms", durationMs)
		if stored != nil {
			if v, has := stored.Get("remote_lists"); has {
				data.withKV("remote_lists", pyIntOf(v))
			}
			if v, has := stored.Get("remote_reused"); has {
				data.withKV("remote_reused", pyIntOf(v))
			}
			data.withKV("progress", stored)
		}
		running = append(running, data)
	}
	history = []any{}
	for _, lib := range historyLibs {
		status := "success"
		if lib.ScanStatus != nil && *lib.ScanStatus != "" {
			status = *lib.ScanStatus
		}
		stats := decodeStatsObj(lib.ScanStats)
		statInt := func(key string) int64 {
			if stats == nil {
				return 0
			}
			if v, has := stats.Get(key); has {
				return pyIntOf(v)
			}
			return 0
		}
		var durationMs any
		if stats != nil {
			if v, has := stats.Get("duration_ms"); has && v != nil {
				durationMs = pyIntOf(v)
			}
		}
		state := "done"
		if status == "failed" {
			state = "failed"
		}
		data := dbTaskBase(lib.ID, lib.Name)
		data.withKV("state", state)
		data.withKV("result", status)
		data.withKV("error", strOrNil(lib.ScanError))
		data.withKV("requested_at", anyStrOrEmpty(isoSeconds(lib.LastScanAt)))
		data.withKV("finished_at", isoSeconds(lib.LastScanAt))
		data.withKV("duration_ms", durationMs)
		data.withKV("added", statInt("added"))
		data.withKV("updated", statInt("updated"))
		data.withKV("removed", statInt("removed"))
		history = append(history, data)
	}
	// waiting 补库名
	for _, item := range waitingOut {
		obj, isObj := item.(*PyObj)
		if !isObj {
			continue
		}
		libID := int64(0)
		if v, has := obj.Get("library_id"); has {
			libID = pyIntOf(v)
		}
		if name, ok := names[libID]; ok {
			obj.withKV("name", name)
		}
	}
	return running, history, waitingOut
}

func anyStrOrEmpty(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// mountLabel 对齐 mounts.mount_label：{name}（{类型中文}）。

func (s *Server) mountNames(ctx context.Context, ids map[int64]bool) *PyObj {
	out := newPyObj()
	if len(ids) == 0 {
		return out
	}
	list := make([]int64, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, COALESCE(name, '挂载'), COALESCE(mount_type, '')
		FROM storage_mounts WHERE id = ANY($1)`, list)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name, mtype string
		if rows.Scan(&id, &name, &mtype) == nil {
			label := mountTypeLabels[mtype]
			if label == "" {
				label = mtype
			}
			out.withKV(strconv.FormatInt(id, 10), name+"（"+label+"）")
		}
	}
	return out
}

func (s *Server) hScanQueueGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	running := []any{}
	waiting := []any{}
	history := []any{}
	view := "panel"
	if bridgeRole() {
		if w2, ok := scanWaitingRedis(); ok {
			running, history, waiting = s.executorView(ctx, w2)
			view = "db"
		}
	}
	out := newPyObj().
		withKV("enabled", scanQueueEnabled()).
		withKV("max_parallel", scanMaxParallel()).
		withKV("mount_serial", scanMountSerial()).
		withKV("running", running).
		withKV("waiting", waiting).
		withKV("history", history).
		withKV("mount_owners", newPyObj()).
		withKV("remote", newPyObj().
			withKV("lists", int64(0)).
			withKV("reused", int64(0)).
			withKV("inflight", int64(0)).
			withKV("peak_inflight", int64(0)).
			withKV("last_at", nil)).
		withKV("view", view)
	// mount_names：mount_owners 为空集 → 恒空（waiting 无 waiting_for）。
	out.withKV("mount_names", s.mountNames(ctx, map[int64]bool{}))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) hScanQueueCancel(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["lib_id"], []any{"path", "lib_id"})
	if !ok {
		return
	}
	outcome := "missing"
	if bridgeRole() {
		outcome = scanCancelRedis(libID)
	}
	switch outcome {
	case "running":
		writeDetail(w, http.StatusConflict, "该媒体库正在扫描中，无法取消（请等它跑完）")
		return
	case "missing":
		writeDetail(w, http.StatusNotFound, "该媒体库不在扫描队列里")
		return
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("library_id", libID))
}

// scanCancelRedis 对齐 scan_queue_redis.cancel_scan_request。
func scanCancelRedis(libID int64) string {
	rc := svcRedis()
	if rc == nil {
		return "missing"
	}
	member, err := rc.do("SISMEMBER", scanDedupKey, strconv.FormatInt(libID, 10))
	if err != nil || redisInt(member) == 0 {
		return "missing"
	}
	v, err := rc.do("LRANGE", scanQueueKey, "0", "-1")
	if err != nil {
		return "missing"
	}
	removed := 0
	for _, raw := range redisStrList(v) {
		parsed, perr := ParsePyJSON([]byte(raw))
		if perr != nil {
			continue
		}
		obj, isObj := parsed.(*PyObj)
		if !isObj || obj == nil {
			continue
		}
		if lv, has := obj.Get("library_id"); has && pyIntOf(lv) == libID {
			if _, err := rc.do("LREM", scanQueueKey, "1", raw); err == nil {
				removed++
			}
		}
	}
	_, _ = rc.do("SREM", scanDedupKey, strconv.FormatInt(libID, 10))
	if removed > 0 {
		return "canceled"
	}
	return "running"
}

func (s *Server) hLibraryScanLive(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["lib_id"], []any{"path", "lib_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	var name string
	var scanStatus, scanProgress *string
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(name, ''), scan_status, scan_progress
		FROM emby_libraries WHERE id = $1`, libID).Scan(&name, &scanStatus, &scanProgress)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "媒体库不存在")
		return
	}
	if scanStatus != nil && *scanStatus == "running" {
		writeJSON(w, http.StatusOK, newPyObj().
			withKV("library_id", libID).
			withKV("name", name).
			withKV("state", "running").
			withKV("source", "other").
			withKV("message", "正在由归属节点扫描（进度只在执行那台机器上）").
			withKV("progress", decodeProgressObj(scanProgress)))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- rescrape ----

func (s *Server) selfNodeID(ctx context.Context) *int64 {
	key := strings.TrimSpace(os.Getenv("NODE_KEY"))
	if key == "" {
		key = strings.TrimSpace(os.Getenv("EMBY_NODE_KEY"))
	}
	if key == "" {
		return nil
	}
	var id int64
	err := s.pool.QueryRow(ctx, `
		SELECT id FROM remote_servers WHERE node_key = $1`, key).Scan(&id)
	if err != nil {
		return nil
	}
	return &id
}

func scanIsBusy(libID int64) bool {
	if !bridgeRole() {
		return false
	}
	rc := svcRedis()
	if rc == nil {
		return false
	}
	member, err := rc.do("SISMEMBER", scanDedupKey, strconv.FormatInt(libID, 10))
	return err == nil && redisInt(member) == 1
}

// pushScanRequest 对齐 scan_queue_redis.push_scan_request（带
// scrape_policy 扩展字段）；返回 created。
func pushScanRequest(libID int64, trigger, scrapePolicy string) (bool, error) {
	rc := svcRedis()
	if rc == nil {
		return false, errors.New("redis unavailable")
	}
	added, err := rc.do("SADD", scanDedupKey, strconv.FormatInt(libID, 10))
	if err != nil {
		return false, err
	}
	if redisInt(added) == 0 {
		return false, nil
	}
	payload := newPyObj().
		withKV("library_id", libID).
		withKV("trigger", trigger).
		withKV("force_full", false).
		withKV("enqueued_at", pyNumOfFloat(float64(time.Now().UnixNano())/1e9))
	if scrapePolicy != "" {
		payload.withKV("scrape_policy", scrapePolicy)
	}
	raw := dumpPyJSON(payload)
	if _, err := rc.do("RPUSH", scanQueueKey, raw); err != nil {
		return false, err
	}
	_, _ = rc.do("EXPIRE", scanDedupKey, "3600")
	return true, nil
}

func (s *Server) hRescrape(w http.ResponseWriter, r *http.Request, params map[string]string) {
	if _, ok := s.staffGuard(w, r); !ok {
		return
	}
	libID, ok := parseIntParam(w, params["library_id"], []any{"path", "library_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		defStrField("policy", "missing_only", 0, -1),
	})
	if !ok {
		return
	}
	policy := fields["policy"].(string)
	if policy != "missing_only" && policy != "all" {
		policy = "missing_only"
	}
	ctx := r.Context()
	var nodeID *int64
	err := s.pool.QueryRow(ctx, `
		SELECT node_id FROM emby_libraries WHERE id = $1`, libID).Scan(&nodeID)
	if err != nil {
		writeDetail(w, http.StatusNotFound, "媒体库不存在")
		return
	}
	if nodeID != nil {
		var ownerName string
		oerr := s.pool.QueryRow(ctx, `
			SELECT COALESCE(name, '') FROM remote_servers WHERE id = $1`,
			*nodeID).Scan(&ownerName)
		if oerr == nil {
			selfID := s.selfNodeID(ctx)
			if selfID == nil || *selfID != *nodeID {
				writeDetail(w, http.StatusConflict,
					"该库归节点「"+ownerName+"」扫描，请在该节点面板操作")
				return
			}
		}
	}
	// busy 口径对齐 Python rescrape_library：只看本进程队列
	// （scan_queue.is_busy）；Go biz 无进程内扫描队列（任务在
	// worker 进程），恒不 busy；跨进程去重靠 push 的 SADD
	// created 标记，Python 端点同样不据此改响应（§17 拓扑注）。
	if bridgeRole() {
		if _, err := pushScanRequest(libID, "rescrape", policy); err != nil {
			s.acctSecDetail(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, newPyObj().
		withKV("success", true).
		withKV("started", true).
		withKV("library_id", libID).
		withKV("policy", policy).
		withKV("message", "已触发重新刮削（"+policy+"），后台运行中"))
}
