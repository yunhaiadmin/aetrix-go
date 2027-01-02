package biz

// S5a：任务总览的转存队列面（api/admin_tasks.py 后半）：
// transfer-jobs 列表/取消、transfer-decision-rounds、
// drive-error-summary。overview 聚合卡在 admintaskoverview.go。

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
)

// ---- transfer-jobs 列表（list_transfer_jobs） ----

func (s *Server) hTasksTransferJobs(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	limit, ok := optQueryInt(w, r, "limit")
	if !ok {
		return
	}
	lim := int64(30)
	if limit != nil && *limit != 0 {
		lim = *limit
	}
	if lim < 1 {
		lim = 1
	}
	if lim > 100 {
		lim = 100
	}
	ctx := r.Context()
	type jobRow struct {
		id             int64
		itemID         int64
		trigger        string
		provider       string
		ownerScope     string
		ownerRef       string
		status         string
		attempts       int64
		errorKind      string
		errorDetail    string
		claimedBy      string
		leaseExpiresAt *time.Time
		nextRetryAt    *time.Time
		createdAt      *time.Time
		updatedAt      *time.Time
	}
	const jobCols = `id, item_id, coalesce(trigger, ''), coalesce(provider, ''),
		coalesce(owner_scope, ''), coalesce(owner_ref, ''), coalesce(status, ''),
		coalesce(attempts, 0), coalesce(error_kind, ''), coalesce(error_detail, ''),
		coalesce(claimed_by, ''), lease_expires_at, next_retry_at,
		created_at, updated_at`
	scanJob := func(rows interface{ Scan(...any) error }) (*jobRow, error) {
		var j jobRow
		err := rows.Scan(&j.id, &j.itemID, &j.trigger, &j.provider,
			&j.ownerScope, &j.ownerRef, &j.status, &j.attempts,
			&j.errorKind, &j.errorDetail, &j.claimedBy, &j.leaseExpiresAt,
			&j.nextRetryAt, &j.createdAt, &j.updatedAt)
		return &j, err
	}
	var jobs []*jobRow
	arows, err := s.pool.Query(ctx,
		`SELECT `+jobCols+` FROM emby_transfer_jobs
		 WHERE status IN ('pending', 'running') ORDER BY id ASC`)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	for arows.Next() {
		j, err := scanJob(arows)
		if err != nil {
			arows.Close()
			s.acctSecDetail(w, err)
			return
		}
		jobs = append(jobs, j)
	}
	arows.Close()
	restLimit := lim - int64(len(jobs))
	if restLimit < 0 {
		restLimit = 0
	}
	rrows, err := s.pool.Query(ctx,
		`SELECT `+jobCols+` FROM emby_transfer_jobs
		 WHERE status NOT IN ('pending', 'running')
		 ORDER BY id DESC LIMIT $1`, restLimit)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	for rrows.Next() {
		j, err := scanJob(rrows)
		if err != nil {
			rrows.Close()
			s.acctSecDetail(w, err)
			return
		}
		jobs = append(jobs, j)
	}
	rrows.Close()
	counts := newPyObj()
	crows, err := s.pool.Query(ctx,
		`SELECT status, count(id) FROM emby_transfer_jobs GROUP BY status`)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	for crows.Next() {
		var st string
		var n int64
		if err := crows.Scan(&st, &n); err == nil {
			counts.Set(st, PyNum{Raw: itoa64(n)})
		}
	}
	crows.Close()
	itemNames := map[int64]string{}
	if len(jobs) > 0 {
		ids := []int64{}
		seen := map[int64]bool{}
		for _, j := range jobs {
			if !seen[j.itemID] {
				seen[j.itemID] = true
				ids = append(ids, j.itemID)
			}
		}
		nrows, err := s.pool.Query(ctx,
			`SELECT id, name FROM emby_items WHERE id = ANY($1)`, ids)
		if err == nil {
			for nrows.Next() {
				var id int64
				var name *string
				if err := nrows.Scan(&id, &name); err == nil && name != nil {
					itemNames[id] = *name
				}
			}
			nrows.Close()
		}
	}
	jobObjs := []any{}
	for _, j := range jobs {
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(j.id)})
		o.Set("item_id", PyNum{Raw: itoa64(j.itemID)})
		name := itemNames[j.itemID]
		if name == "" {
			name = fmt.Sprintf("条目 %d", j.itemID)
		}
		o.Set("item_name", name)
		o.Set("trigger", j.trigger)
		o.Set("provider", j.provider)
		o.Set("owner_scope", j.ownerScope)
		o.Set("owner_ref", j.ownerRef)
		o.Set("status", j.status)
		o.Set("attempts", PyNum{Raw: itoa64(j.attempts)})
		o.Set("error_kind", j.errorKind)
		detail := []rune(j.errorDetail)
		if len(detail) > 200 {
			detail = detail[:200]
		}
		o.Set("error_detail", string(detail))
		o.Set("claimed_by", j.claimedBy)
		o.Set("lease_expires_at", isoOrNil(j.leaseExpiresAt))
		o.Set("next_retry_at", isoOrNil(j.nextRetryAt))
		o.Set("created_at", isoOrNil(j.createdAt))
		o.Set("updated_at", isoOrNil(j.updatedAt))
		o.Set("cancellable", j.status == "pending")
		jobObjs = append(jobObjs, o)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("counts", counts)
	out.Set("jobs", jobObjs)
	writeJSON(w, 200, out)
}

// ---- transfer-jobs 取消 ----

func (s *Server) hTasksTransferJobCancel(w http.ResponseWriter, r *http.Request, params map[string]string) {
	admin, ok := s.adminGuard(w, r)
	if !ok {
		return
	}
	jobID, ok := parseIntParam(w, params["job_id"], []any{"path", "job_id"})
	if !ok {
		return
	}
	ctx := r.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx,
		`UPDATE emby_transfer_jobs
		 SET status = 'cancelled', error_kind = 'ops_cancelled',
		     error_detail = '管理员在任务总览手动取消',
		     next_retry_at = NULL, lease_expires_at = NULL,
		     claimed_by = NULL, updated_at = $2
		 WHERE id = $1 AND status = 'pending'`, jobID, nowNaive())
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if tag.RowsAffected() == 1 {
		details := newPyObj()
		details.Set("job_id", PyNum{Raw: itoa64(jobID)})
		if err := s.core.Audit.Write(ctx, tx, &admin.ID, "transfer_job.cancel",
			ptrStr("transfer_job"), &jobID, details, nil); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		out := newPyObj()
		out.Set("success", true)
		out.Set("cancelled", true)
		out.Set("job_id", PyNum{Raw: itoa64(jobID)})
		out.Set("message", "已取消，这条转存不会再被工人执行")
		writeJSON(w, 200, out)
		return
	}
	var status string
	err = s.pool.QueryRow(ctx,
		`SELECT status FROM emby_transfer_jobs WHERE id = $1`, jobID).Scan(&status)
	if err != nil {
		writeDetail(w, 404, "转存任务不存在")
		return
	}
	writeDetail(w, 409, fmt.Sprintf("任务当前状态是 %s，只有排队中（pending）的任务可以取消", status))
}

// ---- transfer-decision-rounds ----

func (s *Server) hTasksDecisionRounds(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	limit, ok := optQueryInt(w, r, "limit")
	if !ok {
		return
	}
	lim := int64(50)
	if limit != nil && *limit != 0 {
		lim = *limit
	}
	if lim < 1 {
		lim = 1
	}
	if lim > 200 {
		lim = 200
	}
	scope := ""
	if v := optQueryStr(r, "scope"); v != nil {
		scope = *v
	}
	ctx := r.Context()
	q := `SELECT id, scope, resource_key, policy_hash, candidates_json,
		decision, reason, execution_ref, created_at
		FROM transfer_decision_rounds`
	var args []any
	if scope != "" {
		q += ` WHERE scope = $1`
		args = append(args, scope)
	}
	args = append(args, lim)
	q += fmt.Sprintf(` ORDER BY id DESC LIMIT $%d`, len(args))
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	rounds := []any{}
	for rows.Next() {
		var id int64
		var sc, rk, ph, dec, reason, execRef *string
		var candidatesJSON *string
		var created *time.Time
		if err := rows.Scan(&id, &sc, &rk, &ph, &candidatesJSON, &dec,
			&reason, &execRef, &created); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		var candidates any
		if candidatesJSON != nil && *candidatesJSON != "" {
			if parsed, perr := ParsePyJSON([]byte(*candidatesJSON)); perr == nil {
				candidates = parsed
			}
		}
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(id)})
		o.Set("scope", strOrNil(sc))
		o.Set("resource_key", strOrNil(rk))
		o.Set("policy_hash", strOrNil(ph))
		o.Set("candidates", candidates)
		o.Set("decision", strOrNil(dec))
		o.Set("reason", strOrNil(reason))
		o.Set("execution_ref", strOrNil(execRef))
		o.Set("created_at", isoOrNil(created))
		rounds = append(rounds, o)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("rounds", rounds)
	writeJSON(w, 200, out)
}

// ---- drive-error-summary ----

func (s *Server) hTasksDriveErrorSummary(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	daysVal, ok := optQueryInt(w, r, "days")
	if !ok {
		return
	}
	days := int64(7)
	if daysVal != nil && *daysVal != 0 {
		days = *daysVal
	}
	if days < 1 {
		days = 1
	}
	if days > 90 {
		days = 90
	}
	ctx := r.Context()
	since := nowNaive().Add(-time.Duration(days) * 24 * time.Hour)
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM drive_api_error_events WHERE created_at >= $1`,
		since).Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	byReason := []any{}
	rrows, err := s.pool.Query(ctx,
		`SELECT reason, count(id) FROM drive_api_error_events
		 WHERE created_at >= $1 GROUP BY reason ORDER BY count(id) DESC`, since)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	for rrows.Next() {
		var reason *string
		var n int64
		if err := rrows.Scan(&reason, &n); err != nil {
			rrows.Close()
			s.acctSecDetail(w, err)
			return
		}
		o := newPyObj()
		if reason == nil {
			o.Set("reason", "")
		} else {
			o.Set("reason", *reason)
		}
		o.Set("count", PyNum{Raw: itoa64(n)})
		byReason = append(byReason, o)
	}
	rrows.Close()
	byDayReason := []any{}
	drows, err := s.pool.Query(ctx,
		`SELECT date(created_at), reason, count(id) FROM drive_api_error_events
		 WHERE created_at >= $1
		 GROUP BY date(created_at), reason
		 ORDER BY date(created_at), reason`, since)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer drows.Close()
	for drows.Next() {
		var day time.Time
		var reason *string
		var n int64
		if err := drows.Scan(&day, &reason, &n); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		o := newPyObj()
		o.Set("day", day.Format("2006-01-02"))
		if reason == nil {
			o.Set("reason", "")
		} else {
			o.Set("reason", *reason)
		}
		o.Set("count", PyNum{Raw: itoa64(n)})
		byDayReason = append(byDayReason, o)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("days", PyNum{Raw: itoa64(days)})
	out.Set("total", PyNum{Raw: itoa64(total)})
	out.Set("by_reason", byReason)
	out.Set("by_day_reason", byDayReason)
	writeJSON(w, 200, out)
}

var _ = strings.TrimSpace

// ---------- 任务总览 overview（admin_tasks.tasks_overview） ----------
//
// 六卡逐卡独立降级（失败卡形态对齐 _failed_card）。进程内状态在 biz
// 的口径：调度器熔断恒关、进程内扫描队列恒空（Redis 队列长度照读）、
// 缩略图/缺集的工人运行时走共享缓存键回退（同 Python API 进程口径）。

func taskCard(key, title, status, statusText, summary string, metrics []any,
	lastRun any, lastRunLabel string, switchObj, link any) *PyObj {
	o := newPyObj()
	o.Set("key", key)
	o.Set("title", title)
	o.Set("status", status)
	o.Set("status_text", statusText)
	o.Set("summary", summary)
	if metrics == nil {
		metrics = []any{}
	}
	o.Set("metrics", metrics)
	o.Set("last_run", lastRun)
	o.Set("last_run_label", lastRunLabel)
	o.Set("switch", switchObj)
	o.Set("link", link)
	return o
}

func failedTaskCard(key, title, reason string) *PyObj {
	return taskCard(key, title, "error", "异常",
		"读不到这个任务的状态："+truncateRunesBiz(reason, 80),
		nil, nil, "上次运行", nil, nil)
}

func metric(label, value string) *PyObj {
	o := newPyObj()
	o.Set("label", label)
	o.Set("value", value)
	return o
}

func switchObj(label string, enabled bool, keep *PyObj) *PyObj {
	o := newPyObj()
	o.Set("label", label)
	o.Set("enabled", enabled)
	if keep != nil {
		o.Set("keep", keep)
	}
	return o
}

func (s *Server) hTasksOverview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if _, ok := s.adminGuard(w, r); !ok {
		return
	}
	ctx := r.Context()
	builders := []struct {
		key, title string
		fn         func(context.Context) (*PyObj, error)
	}{
		{"scan", "媒体库扫描", s.taskCardScan},
		{"probe", "媒体探测", s.taskCardProbe},
		{"enrich", "元数据刮削", s.taskCardEnrich},
		{"thumbnail", "缩略图补生成", s.taskCardThumbnail},
		{"chase_new", "追新（新资源监听）", s.taskCardChase},
		{"missing_episodes", "缺集核算", s.taskCardMissing},
	}
	tasks := make([]any, len(builders))
	var wg sync.WaitGroup
	for i, b := range builders {
		wg.Add(1)
		go func(i int, key, title string, fn func(context.Context) (*PyObj, error)) {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					tasks[i] = failedTaskCard(key, title, fmt.Sprint(rec))
				}
			}()
			card, err := fn(ctx)
			if err != nil {
				tasks[i] = failedTaskCard(key, title, err.Error())
				return
			}
			tasks[i] = card
		}(i, b.key, b.title, b.fn)
	}
	wg.Wait()
	out := newPyObj()
	out.Set("success", true)
	out.Set("fetched_at", time.Now().Format("2006-01-02T15:04:05"))
	out.Set("tasks", tasks)
	writeJSON(w, http.StatusOK, out)
}

// unifiedStatusLight 对齐 task_scheduler.get_unified_status(light=True)
// 的 scan/preempt/circuit/scheduler_enabled 字段（进程内队列恒空，
// Redis 队列长度计入 waiting 与 dispatchable）。
func (s *Server) unifiedStatusLight(ctx context.Context) (waiting, running int64, circuitOpen, preempt, schedEnabled bool) {
	schedEnabled = envx.FlagDefaultStr(os.Getenv("TASK_SCHEDULER_ENABLED"), "1")
	preemptEnabled := envx.FlagDefaultStr(os.Getenv("SCAN_PREEMPT_ENRICH"), "1")
	var redisLen int64
	if rc := svcRedis(); rc != nil {
		if v, err := rc.do("LLEN", scanQueueKey); err == nil {
			redisLen = redisInt(v)
		}
	}
	waiting = redisLen
	running = 0
	circuitOpen = false
	preempt = schedEnabled && preemptEnabled && redisLen > 0 && !circuitOpen
	return
}

func (s *Server) taskCardScan(ctx context.Context) (*PyObj, error) {
	waiting, running, circuitOpen, preempt, schedEnabled := s.unifiedStatusLight(ctx)
	// 各库 + 最近 300 条流水取每库最新一轮。
	libs := []struct {
		id         int64
		name       string
		scanStatus *string
	}{}
	rows, err := s.pool.Query(ctx,
		`SELECT id, name, scan_status FROM emby_libraries ORDER BY id`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var l struct {
			id         int64
			name       string
			scanStatus *string
		}
		if err := rows.Scan(&l.id, &l.name, &l.scanStatus); err != nil {
			rows.Close()
			return nil, err
		}
		libs = append(libs, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	type runRow struct {
		status   string
		started  *time.Time
		finished *time.Time
		errText  *string
	}
	latest := map[int64]*runRow{}
	runs, err := s.pool.Query(ctx,
		`SELECT library_id, status, started_at, finished_at, error
		 FROM emby_scan_runs ORDER BY id DESC LIMIT 300`)
	if err != nil {
		return nil, err
	}
	for runs.Next() {
		var libID int64
		var rr runRow
		if err := runs.Scan(&libID, &rr.status, &rr.started, &rr.finished, &rr.errText); err != nil {
			runs.Close()
			return nil, err
		}
		if _, ok := latest[libID]; !ok {
			cp := rr
			latest[libID] = &cp
		}
	}
	runs.Close()
	if err := runs.Err(); err != nil {
		return nil, err
	}
	libRows := []any{}
	var lastRun any
	lastRunStr := ""
	runningLibs := 0
	for _, l := range libs {
		o := newPyObj()
		o.Set("id", PyNum{Raw: itoa64(l.id)})
		name := l.name
		if name == "" {
			name = "库 " + itoa64(l.id)
		}
		o.Set("name", name)
		r := latest[l.id]
		var scanStatus any
		if l.scanStatus != nil {
			scanStatus = *l.scanStatus
		} else if r != nil {
			scanStatus = r.status
		}
		o.Set("scan_status", scanStatus)
		var lastStatus, started, finished any
		errText := ""
		if r != nil {
			lastStatus = r.status
			started = isoFullOrNil(r.started)
			finished = isoFullOrNil(r.finished)
			if r.errText != nil {
				errText = truncateRunesBiz(*r.errText, 120)
			}
			if fs, ok := finished.(string); ok && fs != "" {
				if lastRunStr == "" || fs > lastRunStr {
					lastRunStr = fs
					lastRun = fs
				}
			}
			if r.status == "running" && r.finished == nil {
				runningLibs++
			}
		}
		o.Set("last_status", lastStatus)
		o.Set("last_started_at", started)
		o.Set("last_finished_at", finished)
		o.Set("last_error", errText)
		libRows = append(libRows, o)
	}
	busy := int64(runningLibs)
	if running > busy {
		busy = running
	}
	auto := s.autoScanConfig(ctx)
	autoEnabled, _ := auto.Vals["enabled"].(bool)
	autoTime, _ := auto.Vals["time"].(string)
	circuitText := "关"
	if circuitOpen {
		circuitText = "开（暂停派发）"
	}
	preemptText := "没让路"
	if preempt {
		preemptText = "让路中（刮削降速）"
	}
	metrics := []any{
		metric("正在扫", fmt.Sprintf("%d 个库", busy)),
		metric("排队", fmt.Sprintf("%d 个", waiting)),
		metric("熔断器", circuitText),
		metric("刮削让路", preemptText),
	}
	var status, statusText, summary string
	switch {
	case busy > 0:
		status, statusText = "running", "运行中"
		summary = fmt.Sprintf("%d 个库正在扫描", busy)
		if waiting > 0 {
			summary += fmt.Sprintf("，%d 个在排队", waiting)
		}
	case circuitOpen:
		status, statusText = "warning", "留意"
		summary = "熔断器开着，扫描暂停派发，等熔断恢复会自动继续"
	case waiting > 0:
		status, statusText = "warning", "排队中"
		summary = fmt.Sprintf("%d 个扫描在排队等执行", waiting)
	case !schedEnabled:
		status, statusText = "disabled", "已关闭"
		summary = "统一调度器关了，扫描不会自动派发"
	default:
		status, statusText = "ok", "空闲"
		summary = "没有在扫的库，队列也是空的"
	}
	keep := newPyObj()
	keep.Set("time", autoTime)
	card := taskCard("scan", "媒体库扫描", status, statusText, summary, metrics,
		lastRun, "最近一轮跑完",
		switchObj("定时扫描", autoEnabled, keep), "/emby")
	card.Set("libraries", libRows)
	return card, nil
}

func (s *Server) taskCardProbe(ctx context.Context) (*PyObj, error) {
	snap := s.probeStatusSnapshot(ctx, true)
	counts, _ := snap.Vals["counts"].(*PyObj)
	get := func(k string) int64 {
		if counts == nil {
			return 0
		}
		return pyIntOf(counts.Vals[k])
	}
	pending := get("pending")
	failed := get("failed")
	done := get("done")
	var total int64
	if counts != nil {
		for _, k := range counts.Keys {
			total += pyIntOf(counts.Vals[k])
		}
	}
	failRate := 0.0
	if total > 0 {
		failRate = float64(failed) / float64(total) * 100
	}
	var rt *PyObj
	if v, ok := snap.Vals["runtime"].(*PyObj); ok {
		rt = v
	}
	openBreakers := 0
	if rt != nil {
		if br, ok := rt.Vals["breakers"].(*PyObj); ok && br != nil {
			for _, k := range br.Keys {
				if bo, ok2 := br.Vals[k].(*PyObj); ok2 && bo != nil {
					if pyIntOf(bo.Vals["open_for_sec"]) > 0 {
						openBreakers++
					}
				}
			}
		}
	}
	var rate any
	if rt != nil {
		rate = rt.Vals["rate_per_min"]
	}
	rateNum := pyFloatOf(rate)
	eta := snap.Vals["eta_hours"]
	etaTruthy := eta != nil && pyFloatOf(eta) != 0 // Python `if eta:` 真值口径
	breakerText := "都没开"
	if openBreakers > 0 {
		breakerText = fmt.Sprintf("%d 个开着", openBreakers)
	}
	rateText := "没在跑"
	if rateNum != 0 {
		rateText = pyRawText(rate) + " 条/分"
	}
	metrics := []any{
		metric("待探测", fmt.Sprintf("%d 条", pending)),
		metric("已失败", fmt.Sprintf("%d 条（%.1f%%）", failed, failRate)),
		metric("探测速度", rateText),
		metric("熔断", breakerText),
	}
	if etaTruthy {
		metrics = append(metrics, metric("预计清空", "约 "+pyRawText(eta)+" 小时"))
	}
	paused, _ := snap.Vals["paused"].(bool)
	enabled, _ := snap.Vals["enabled"].(bool)
	var status, statusText, summary string
	switch {
	case !enabled:
		status, statusText = "disabled", "已关闭"
		summary = "探测功能关了（环境变量），不会自动探测新条目"
	case paused:
		status, statusText = "disabled", "已暂停"
		summary = "探测被手动暂停了，恢复后会接着做"
	case openBreakers > 0:
		status, statusText = "warning", "留意"
		summary = fmt.Sprintf("%d 个挂载的熔断器开着，相关探测暂停重试", openBreakers)
	case failed > 0 && failRate >= 20 && total >= 20:
		status, statusText = "warning", "留意"
		summary = fmt.Sprintf("失败率 %.1f%%（%d/%d），点「元数据来源」看具体报错",
			failRate, failed, total)
	case pending > 0:
		status, statusText = "running", "运行中"
		summary = fmt.Sprintf("还有 %d 条排队", pending)
		if etaTruthy {
			summary += "，约 " + pyRawText(eta) + " 小时清完"
		}
	default:
		status, statusText = "ok", "正常"
		summary = fmt.Sprintf("队列清空，共探测完 %d 条", done)
	}
	return taskCard("probe", "媒体探测", status, statusText, summary, metrics,
		nil, "上次运行", switchObj("探测开关", !paused, nil), "/metadata-sources"), nil
}

func (s *Server) taskCardEnrich(ctx context.Context) (*PyObj, error) {
	counts, err := s.enrichStatusCounts(ctx)
	if err != nil {
		return nil, err
	}
	pending := counts["pending"]
	enriching := counts["enriching"]
	done := counts["done"]
	failed := counts["failed"]
	backlog := pending + enriching
	night := s.episodeNightConfig(ctx)
	nightText := "没开"
	if night.Enabled {
		w := night.Start + "–" + night.End
		if night.InWindow {
			nightText = w + "（窗口内）"
		} else {
			nightText = w + "（窗口外）"
		}
	}
	metrics := []any{
		metric("待刮削", fmt.Sprintf("%d 条", pending)),
		metric("刮削中", fmt.Sprintf("%d 条", enriching)),
		metric("已完成", fmt.Sprintf("%d 条", done)),
		metric("失败", fmt.Sprintf("%d 条", failed)),
		metric("单集夜间刮削", nightText),
	}
	if night.FromEnv {
		metrics = append(metrics, metric("提醒", "夜间配置被环境变量接管，后台改了不生效"))
	}
	var status, statusText, summary string
	switch {
	case !enrichEnabledEnv():
		status, statusText = "disabled", "已关闭"
		summary = "刮削 worker 关了（环境变量），新条目不会自动补海报简介"
	case backlog > 0:
		status, statusText = "running", "运行中"
		summary = fmt.Sprintf("还有 %d 条没刮完（待 %d / 进行中 %d）", backlog, pending, enriching)
	case failed > 0:
		status, statusText = "warning", "留意"
		summary = fmt.Sprintf("队列清空了，但有 %d 条刮失败，点「元数据来源」看原因", failed)
	default:
		status, statusText = "ok", "正常"
		summary = fmt.Sprintf("全部刮完，共 %d 条", done)
	}
	keep := newPyObj()
	keep.Set("night_start", night.Start)
	keep.Set("night_end", night.End)
	keep.Set("night_tz", night.TZ)
	return taskCard("enrich", "元数据刮削", status, statusText, summary, metrics,
		nil, "上次运行", switchObj("单集夜间刮削", night.Enabled, keep),
		"/metadata-sources"), nil
}

func (s *Server) taskCardThumbnail(ctx context.Context) (*PyObj, error) {
	lastID := int64(0)
	if v, err := strconv.ParseInt(strings.TrimSpace(
		s.cfgFresh(ctx, "thumb_backfill_last_id", "0")), 10, 64); err == nil {
		lastID = v
	}
	var maxID int64
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(max(id),0) FROM emby_items`).Scan(&maxID); err != nil {
		s.log.Warn("thumbnail max id read failed", "error", err)
	}
	pct := 100.0
	if maxID > 0 {
		pct = float64(lastID) / float64(maxID) * 100
	}
	enabled := false
	{
		v := strings.ToLower(strings.TrimSpace(os.Getenv("EMBY_LOCALIZE_IMAGES")))
		enabled = v == "1" || v == "true" || v == "yes" || v == "on"
	}
	widths := thumbWidths()
	widthStrs := make([]string, len(widths))
	for i, wd := range widths {
		widthStrs[i] = itoa(wd)
	}
	widthText := "—"
	if len(widthStrs) > 0 {
		widthText = strings.Join(widthStrs, "、")
	}
	metrics := []any{
		metric("补到", fmt.Sprintf("id %d / %d（约 %.0f%%）", lastID, maxID, pct)),
		metric("尺寸档", widthText),
	}
	var status, statusText, summary string
	switch {
	case !enabled:
		status, statusText = "disabled", "已关闭"
		summary = "图片本地化关了（环境变量），缩略图不会补"
	case pct >= 99.9:
		status, statusText = "ok", "补完了"
		summary = "历史缩略图已经补完，新条目进来会自动带上"
	default:
		status, statusText = "running", "补生成中"
		summary = fmt.Sprintf("正在按 id 顺序补，约 %.0f%%，由定时维护推进", pct)
	}
	return taskCard("thumbnail", "缩略图补生成", status, statusText, summary,
		metrics, nil, "上次运行", nil, nil), nil
}

// thumbWidths 对齐 image_store.thumb_widths。
func thumbWidths() []int {
	raw := os.Getenv("EMBY_THUMB_WIDTHS")
	if raw == "" {
		raw = "160,240,320,400,600,640,1280"
	}
	out := []int{}
	seen := map[int]bool{}
	for _, part := range strings.Split(strings.TrimSpace(raw), ",") {
		w, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		if w >= 1 && w <= 4096 && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	if len(out) == 0 {
		return []int{320}
	}
	return out
}

func (s *Server) taskCardChase(ctx context.Context) (*PyObj, error) {
	cfg, err := s.chaseGetConfig(ctx)
	if err != nil {
		return nil, err
	}
	enabled, _ := cfg.Vals["enabled"].(bool)
	interval := pyIntOf(cfg.Vals["interval"])
	lastCheck, _ := cfg.Vals["last_check"].(string)
	lastFound := pyIntOf(cfg.Vals["last_found"])
	dc := s.driveChangesStatus(ctx)
	dcRunning, _ := dc.Vals["running"].(bool)
	dcLastPoll := dc.Vals["last_poll"]
	var latestStarted *time.Time
	if err := s.pool.QueryRow(ctx,
		`SELECT started_at FROM chase_run ORDER BY id DESC LIMIT 1`).Scan(&latestStarted); err != nil {
		s.log.Warn("chase latest run read failed", "error", err)
	}
	var alertSources int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM chase_source_state WHERE consec_failures >= 3`).Scan(&alertSources); err != nil {
		s.log.Warn("chase alert sources count read failed", "error", err)
	}
	intervalText := "—"
	if interval != 0 {
		intervalText = fmt.Sprintf("每 %d 分钟", interval)
	}
	alertText := "没有"
	if alertSources > 0 {
		alertText = fmt.Sprintf("%d 个", alertSources)
	}
	dcText := "没在跑"
	if dcRunning {
		dcText = "跑着"
	}
	metrics := []any{
		metric("检查间隔", intervalText),
		metric("上次发现", fmt.Sprintf("%d 个新文件", lastFound)),
		metric("Drive 轮询", dcText),
		metric("连续失败的数据源", alertText),
	}
	var status, statusText, summary string
	switch {
	case !enabled:
		status, statusText = "disabled", "已关闭"
		summary = "追新关了，新资源不会自动发现，要手动扫"
	case alertSources > 0:
		status, statusText = "warning", "留意"
		summary = fmt.Sprintf("%d 个数据源连续失败 ≥3 次，点「媒体库」看追新配置", alertSources)
	case dcRunning:
		status, statusText = "running", "监听中"
		summary = "Drive 变更轮询跑着"
		if dcLastPoll != nil {
			summary += "，上次 " + pyRawText(dcLastPoll)
		}
	case lastCheck != "":
		status, statusText = "ok", "正常"
		summary = fmt.Sprintf("上次检查 %s，发现 %d 个新文件", lastCheck, lastFound)
	default:
		status, statusText = "idle", "没跑过"
		summary = "开关开着但还没跑过一次检查"
	}
	keep := newPyObj()
	keep.Set("interval", PyNum{Raw: itoa64(interval)})
	excluded, _ := cfg.Vals["excluded"].(string)
	keep.Set("excluded", excluded)
	return taskCard("chase_new", "追新（新资源监听）", status, statusText, summary,
		metrics, isoFullOrNil(latestStarted), "最近一次检查",
		switchObj("追新开关", enabled, keep), "/emby"), nil
}

func (s *Server) taskCardMissing(ctx context.Context) (*PyObj, error) {
	// status_snapshot：本地线程（biz 无）→ 缓存键 → runtime 空状态。
	var last *PyObj
	enabled := true
	{
		v := strings.ToLower(strings.TrimSpace(os.Getenv("MISSING_EPISODES_ENABLED")))
		if v == "0" || v == "false" || v == "no" || v == "off" {
			enabled = false
		}
	}
	if rc := svcRedis(); rc != nil {
		if raw, err := rc.do("GET", "rb:aetrix:missing_episodes:status"); err == nil {
			if str, ok := raw.(string); ok && str != "" {
				if v, jerr := ParsePyJSON([]byte(str)); jerr == nil {
					if obj, ok2 := v.(*PyObj); ok2 {
						if lv, ok3 := obj.Vals["last_round"].(*PyObj); ok3 {
							last = lv
						}
						if ev, ok4 := obj.Vals["enabled"].(bool); ok4 {
							enabled = ev
						}
					}
				}
			}
		}
	}
	var openSeries int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM emby_missing_episode_records WHERE status='open'`).Scan(&openSeries); err != nil {
		s.log.Warn("missing episodes open count read failed", "error", err)
	}
	getI := func(k string) int64 {
		if last == nil {
			return 0
		}
		return pyIntOf(last.Vals[k])
	}
	metrics := []any{
		metric("当前缺集剧数", fmt.Sprintf("%d 部", openSeries)),
		metric("上轮核算", fmt.Sprintf("%d 部", getI("checked"))),
		metric("上轮新发现/仍缺", fmt.Sprintf("%d / %d 部", getI("opened"), getI("kept_open"))),
		metric("上轮补齐", fmt.Sprintf("%d 部", getI("resolved"))),
		metric("无 TMDB 号跳过", fmt.Sprintf("%d 部", getI("skipped_no_tmdb"))),
		metric("上轮 TMDB 调用", fmt.Sprintf("%d 次", getI("tmdb_calls"))),
	}
	var status, statusText, summary string
	var lastRun any
	reason := ""
	if last != nil {
		reason, _ = last.Vals["reason"].(string)
		lastRun = last.Vals["finished_at"]
	}
	switch {
	case !enabled:
		status, statusText = "disabled", "已关闭"
		summary = "缺集核算关了（环境变量），清单停在上次核算的结果上"
	case last == nil:
		status, statusText = "idle", "没跑过"
		summary = "缺集核算工人还没跑过第一轮"
	case reason == "busy" || reason == "load":
		status, statusText = "ok", "让路中"
		summary = "上一轮检测到起播繁忙或系统负载高，主动跳过让路"
	case getI("checked") == 0 && getI("tmdb_skipped") > 0:
		status, statusText = "warning", "留意"
		summary = "上一轮核算的剧全被 TMDB 侧跳过了，多半是 TMDB 暂时不可用"
	default:
		status, statusText = "ok", "正常"
		summary = fmt.Sprintf("当前 %d 部剧缺集，清单在「媒体 → 缺集清单」里，补齐会自动完成对应的求补", openSeries)
	}
	return taskCard("missing_episodes", "缺集核算", status, statusText, summary,
		metrics, lastRun, "最近一轮核算", nil, nil), nil
}
