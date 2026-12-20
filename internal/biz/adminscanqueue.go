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

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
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
	return envx.Int64(os.Getenv("EMBY_SCAN_MAX_PARALLEL"), 2, 1, 8)
}

func scanHistorySize() int64 {
	return envx.Int64(os.Getenv("EMBY_SCAN_QUEUE_HISTORY"), 12, 0, 50)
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
			WithKV("library_id", libID).
			WithKV("trigger", trigger).
			WithKV("state", "queued").
			WithKV("position", int64(idx+1)).
			WithKV("via", "redis"))
	}
	return waiting, true
}

// dbTaskBase 对齐 _db_task_base。
func dbTaskBase(libID int64, name string) *PyObj {
	return newPyObj().
		WithKV("library_id", libID).
		WithKV("name", name).
		WithKV("trigger", "").
		WithKV("state", "running").
		WithKV("mount_ids", []any{}).
		WithKV("local_sources", int64(0)).
		WithKV("requested_at", "").
		WithKV("started_at", nil).
		WithKV("finished_at", nil).
		WithKV("queued_ms", int64(0)).
		WithKV("duration_ms", nil).
		WithKV("waiting_for", []any{}).
		WithKV("result", nil).
		WithKV("error", nil).
		WithKV("request_count", int64(1)).
		WithKV("remote_lists", int64(0)).
		WithKV("remote_reused", int64(0)).
		WithKV("progress", nil).
		WithKV("via", "db")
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
		data.WithKV("state", "running")
		data.WithKV("requested_at", anyStrOrEmpty(startedIso))
		data.WithKV("started_at", startedIso)
		data.WithKV("duration_ms", durationMs)
		if stored != nil {
			if v, has := stored.Get("remote_lists"); has {
				data.WithKV("remote_lists", pyIntOf(v))
			}
			if v, has := stored.Get("remote_reused"); has {
				data.WithKV("remote_reused", pyIntOf(v))
			}
			data.WithKV("progress", stored)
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
		data.WithKV("state", state)
		data.WithKV("result", status)
		data.WithKV("error", strOrNil(lib.ScanError))
		data.WithKV("requested_at", anyStrOrEmpty(isoSeconds(lib.LastScanAt)))
		data.WithKV("finished_at", isoSeconds(lib.LastScanAt))
		data.WithKV("duration_ms", durationMs)
		data.WithKV("added", statInt("added"))
		data.WithKV("updated", statInt("updated"))
		data.WithKV("removed", statInt("removed"))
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
			obj.WithKV("name", name)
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
			out.WithKV(strconv.FormatInt(id, 10), name+"（"+label+"）")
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
		WithKV("enabled", scanQueueEnabled()).
		WithKV("max_parallel", scanMaxParallel()).
		WithKV("mount_serial", scanMountSerial()).
		WithKV("running", running).
		WithKV("waiting", waiting).
		WithKV("history", history).
		WithKV("mount_owners", newPyObj()).
		WithKV("remote", newPyObj().
			WithKV("lists", int64(0)).
			WithKV("reused", int64(0)).
			WithKV("inflight", int64(0)).
			WithKV("peak_inflight", int64(0)).
			WithKV("last_at", nil)).
		WithKV("view", view)
	// mount_names：mount_owners 为空集 → 恒空（waiting 无 waiting_for）。
	out.WithKV("mount_names", s.mountNames(ctx, map[int64]bool{}))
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
		WithKV("success", true).
		WithKV("library_id", libID))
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
			WithKV("library_id", libID).
			WithKV("name", name).
			WithKV("state", "running").
			WithKV("source", "other").
			WithKV("message", "正在由归属节点扫描（进度只在执行那台机器上）").
			WithKV("progress", decodeProgressObj(scanProgress)))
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
	// library_id 用 PyNum 输出 JSON 整数（scanqueue worker 按 int64 解析）。
	payload := newPyObj().
		WithKV("library_id", PyNum{Raw: itoa64(libID)}).
		WithKV("trigger", trigger).
		WithKV("force_full", false).
		WithKV("enqueued_at", pyNumOfFloat(float64(time.Now().UnixNano())/1e9))
	if scrapePolicy != "" {
		payload.WithKV("scrape_policy", scrapePolicy)
	}
	raw := dumpPyJSON(payload)
	if _, err := rc.do("RPUSH", scanQueueKey, raw); err != nil {
		// 入队失败时清掉刚打的 dedup 标记，避免该库被锁 1 小时。
		_, _ = rc.do("SREM", scanDedupKey, itoa64(libID))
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
		WithKV("success", true).
		WithKV("started", true).
		WithKV("library_id", libID).
		WithKV("policy", policy).
		WithKV("message", "已触发重新刮削（"+policy+"），后台运行中"))
}
