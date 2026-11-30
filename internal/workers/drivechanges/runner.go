package drivechanges

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/driveauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// Runner 是 drive_changes 工人。
type Runner struct {
	cfg      Config
	store    Store
	drive    DriveClient
	enq      Enqueuer
	log      *slog.Logger
	counters *workers.Counters

	discoverFn func(confPath string) ([]driveauth.DriveRemote, error)

	deadMu sync.Mutex
	dead   map[string]time.Time

	// running 是守护循环存活标记（第 4 步 S3-A5 的 _drive_changes_
	// active 同进程口径：change_watcher 据此跳过远程快照列举）。
	running atomic.Bool
}

// New 建工人。enq 可为 nil（Redis 未配）：入队恒失败 → 按「入队失败
// 不推进 page token」口径逐轮报错重试，不静默丢变化。
func New(cfg Config, store Store, drive DriveClient, enq Enqueuer, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	if cfg.RandFloat == nil {
		cfg.RandFloat = rand.Float64
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Runner{
		cfg:        cfg,
		store:      store,
		drive:      drive,
		enq:        enq,
		log:        log.With("runner", "drive_changes"),
		counters:   workers.NewCounters(),
		discoverFn: driveauth.DiscoverDrives,
		dead:       map[string]time.Time{},
	}
}

func (r *Runner) Name() string                { return "drive_changes" }

// Running 报告守护循环是否在跑（change_watcher 的
// _drive_changes_active 同进程等价）。
func (r *Runner) Running() bool { return r.running.Load() }
func (r *Runner) Counters() *workers.Counters { return r.counters }

func (r *Runner) now() time.Time { return r.cfg.Now() }

// RunOnce 跑一轮（框架 Oncer）。poll_once 的错误都计入统计不外抛，
// 这里恒回 nil（轮次异常由 Supervisor 的重启兜底覆盖进程级故障）。
func (r *Runner) RunOnce(ctx context.Context) error {
	r.PollOnce(ctx)
	return nil
}

// Run 是守护循环（对应 _watcher_loop + start 的启动门）：
// 无 SA 文件 / 无 Drive remote 时不启动轮询（进程驻留等停机，与
// Python start() 返回 False 后线程不存在同口径）；启动先等 60 秒；
// 每轮后按 ±抖动间隔等待。
func (r *Runner) Run(ctx context.Context) error {
	if r.drive.SACount() == 0 {
		r.log.Info("Drive Changes: 没有 SA 文件，不启动")
		<-ctx.Done()
		return nil
	}
	if drives, _ := r.discoverFn(r.cfg.RcloneConf); len(drives) == 0 {
		r.log.Info("Drive Changes: 没有 Drive remote，不启动")
		<-ctx.Done()
		return nil
	}
	r.running.Store(true)
	defer r.running.Store(false)
	r.log.Info("Drive Changes: 增量发现守护线程启动",
		"interval_sec", r.cfg.IntervalSec, "jitter_ratio", r.cfg.JitterRatio)
	select {
	case <-ctx.Done():
		return nil
	case <-time.After(StartupDelaySec * time.Second):
	}
	for {
		func() {
			defer func() {
				if rec := recover(); rec != nil {
					r.log.Warn("Drive Changes: 轮询异常", "panic", rec)
				}
			}()
			r.PollOnce(ctx)
		}()
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(r.jitteredInterval()):
		}
	}
}

// jitteredInterval 复刻 _jittered_interval：基础间隔 ×
// uniform(1-ratio, 1+ratio)；ratio<=0 回精确间隔。
func (r *Runner) jitteredInterval() time.Duration {
	if r.cfg.JitterRatio <= 0 {
		return time.Duration(r.cfg.IntervalSec) * time.Second
	}
	factor := 1 - r.cfg.JitterRatio + 2*r.cfg.JitterRatio*r.cfg.RandFloat()
	return time.Duration(float64(r.cfg.IntervalSec) * factor * float64(time.Second))
}

// isDeadDrive / markDeadDrive 复刻 _is_dead_drive / _mark_dead_drive
// （进程内标记 + DEAD_DRIVE_RETRY_SEC 退避，过期自动放行一次）。
func (r *Runner) isDeadDrive(driveID string) bool {
	r.deadMu.Lock()
	defer r.deadMu.Unlock()
	ts, ok := r.dead[driveID]
	if !ok {
		return false
	}
	if r.now().Sub(ts) >= time.Duration(r.cfg.DeadRetrySec)*time.Second {
		delete(r.dead, driveID)
		return false
	}
	return true
}

func (r *Runner) markDeadDrive(driveID string) {
	r.deadMu.Lock()
	defer r.deadMu.Unlock()
	r.dead[driveID] = r.now()
}

// PollOnce 跑一轮增量发现（对应 poll_once）。返回统计；内部失败都
// 计入统计并落 chase_run/心跳，不外抛。
func (r *Runner) PollOnce(ctx context.Context) Stats {
	var stats Stats
	r.counters.Inc("rounds")
	t0 := time.Now()
	started := r.now().UTC()
	drives, err := r.discoverFn(r.cfg.RcloneConf)
	if err != nil {
		r.log.Warn("Drive Changes: 解析 rclone.conf 失败", "error", err)
		drives = nil
	}
	if len(drives) == 0 {
		r.log.Info("Drive Changes: 没有发现 Drive remote，跳过")
		return stats
	}
	fatalError := ""
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				stats.Errors++
				fatalError = truncate500(fmt.Sprint(rec))
				r.log.Warn("Drive Changes: 本轮异常", "panic", rec)
			}
		}()
		for _, d := range drives {
			r.pollDrive(ctx, drives, d.DriveID, &stats, &fatalError)
		}
	}()
	runStatus := "ok"
	if stats.Errors != 0 {
		if stats.Changes > 0 {
			runStatus = "partial"
		} else {
			runStatus = "fail"
		}
	}
	// record_chase_run 原样存 fatal_error（无错时是空串不是 NULL）。
	errText := &fatalError
	if err := r.store.InsertChaseRun(ctx, ChaseRunRow{
		StartedAt: started, FinishedAt: r.now().UTC(), Source: "drive-changes",
		LibsChecked: stats.Drives, FilesListed: stats.Changes,
		NewFound: stats.Changes, ScansTriggered: stats.Libraries,
		Status: runStatus, Error: errText,
	}); err != nil {
		r.log.Warn("Drive Changes: 写运行历史失败", "error", err)
	}
	if payload, merr := r.heartbeatPayload(stats, runStatus); merr == nil {
		if err := r.store.WriteHeartbeat(ctx, payload); err != nil {
			r.log.Warn("Drive Changes: 写心跳失败", "error", err)
		}
	}
	r.counters.Add("changes", int64(stats.Changes))
	r.counters.Add("libraries", int64(stats.Libraries))
	r.counters.Add("errors", int64(stats.Errors))
	r.counters.Add("removed_marked", int64(stats.RemovedMarked))
	r.log.Info("[drive-changes] round done",
		"drives", stats.Drives, "changes", stats.Changes,
		"libs", stats.Libraries, "dur_s", int(time.Since(t0).Seconds()),
		"errors", stats.Errors, "removed", stats.RemovedMarked)
	return stats
}

// heartbeatPayload 组心跳 JSON（键序同 Python dict 插入序；
// last_poll_at 用 RFC3339Nano，管理端按 ISO 解析，格式差异仅外观）。
func (r *Runner) heartbeatPayload(stats Stats, runStatus string) (string, error) {
	payload := struct {
		LastPollAt string `json:"last_poll_at"`
		Changes    int    `json:"changes"`
		Libraries  int    `json:"libraries"`
		Errors     int    `json:"errors"`
		RunStatus  string `json:"run_status"`
	}{
		LastPollAt: r.now().UTC().Format(time.RFC3339Nano),
		Changes:    stats.Changes,
		Libraries:  stats.Libraries,
		Errors:     stats.Errors,
		RunStatus:  runStatus,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// pollDrive 处理单个盘（对应 poll_once 的 per-drive 段）：初始化 /
// 列表 / 404 标 dead / 410 恢复 / 映射入队 / 软删 / 推进 token 的
// 分支与计数口径逐项同 Python。
func (r *Runner) pollDrive(ctx context.Context, drives []driveauth.DriveRemote, driveID string, stats *Stats, fatalError *string) {
	stats.Drives++
	if r.isDeadDrive(driveID) {
		r.log.Debug("Drive Changes: drive 在 404 退避期内，跳过", "drive", driveID)
		return
	}
	pageToken, err := r.store.GetPageToken(ctx, driveID)
	if err != nil {
		stats.Errors++
		r.log.Warn("Drive Changes: drive 轮询失败", "drive", driveID, "error", err)
		return
	}
	if pageToken == "" {
		// 首次：只存 token，不触发扫描（下轮从这里开始算增量）。
		tok, err := r.getStartPageToken(ctx, driveID)
		if err != nil {
			if isNotFound(err) {
				r.deadDrive(stats, driveID, err)
				return
			}
			stats.Errors++
			r.log.Error("Drive Changes: drive 初始化 page token 获取失败，下轮重试；本轮其余盘继续",
				"drive", driveID, "error", err)
			return
		}
		if tok != "" {
			if err := r.store.SavePageToken(ctx, driveID, tok); err != nil {
				stats.Errors++
				r.log.Error("Drive Changes: drive 初始化 page token 保存失败，下轮重试；本轮其余盘继续",
					"drive", driveID, "error", err)
				return
			}
			r.log.Info("Drive Changes: drive 初始化 page token", "drive", driveID)
		}
		return
	}
	changes, newStart, err := r.listChanges(ctx, pageToken, driveID)
	if err != nil {
		var ptErr *driveauth.PageTokenExpiredError
		switch {
		case isNotFound(err):
			r.deadDrive(stats, driveID, err)
		case errors.As(err, &ptErr):
			r.recoverExpired(ctx, driveID, stats)
		default:
			stats.Errors++
			r.log.Warn("Drive Changes: drive 轮询失败，下轮重试；本轮其余盘继续",
				"drive", driveID, "error", err)
		}
		return
	}
	stats.Changes += len(changes)
	// page token 只在这批 changes 已经映射并入队之后才推进。
	ok := true
	if len(changes) > 0 {
		affected, err := r.mapChanges(ctx, drives, driveID, changes)
		if err != nil {
			stats.Errors++
			*fatalError = truncate500(err.Error())
			r.log.Warn("Drive Changes: drive 映射/入队失败，page token 不推进，下轮重放",
				"drive", driveID, "error", err)
			return
		}
		for libID, prefixes := range affected {
			stats.Libraries++
			triggered, err := r.triggerScan(ctx, libID, prefixes)
			if err != nil {
				stats.Errors++
				*fatalError = truncate500(err.Error())
				r.log.Warn("Drive Changes: drive 映射/入队失败，page token 不推进，下轮重放",
					"drive", driveID, "error", err)
				return
			}
			if !triggered {
				ok = false
			}
		}
		// 删除事件的清理不能只靠定向扫描（定向恒跳清理）：直接软删
		// 标记；失败则不推进 page token，下轮重放（标记天然幂等）。
		marked, err := r.softDeleteRemovedItems(ctx, drives, driveID, changes)
		if err != nil {
			ok = false
			r.log.Warn("Drive Changes: drive 删除事件软删标记失败，page token 不推进，下轮重放",
				"drive", driveID, "error", err)
		} else {
			stats.RemovedMarked = marked
		}
	}
	if ok && newStart != "" {
		if err := r.store.SavePageToken(ctx, driveID, newStart); err != nil {
			stats.Errors++
			*fatalError = truncate500(err.Error())
			r.log.Warn("Drive Changes: drive 映射/入队失败，page token 不推进，下轮重放",
				"drive", driveID, "error", err)
			return
		}
	} else if !ok {
		stats.Errors++
		r.log.Warn("Drive Changes: drive 有库入队失败，page token 不推进，下轮重放", "drive", driveID)
	}
}

// deadDrive 是 404 的统一收口（errors+1 + 标 dead + error 日志），
// 对应 poll_once 的 except DriveNotFoundError 分支。
func (r *Runner) deadDrive(stats *Stats, driveID string, err error) {
	stats.Errors++
	r.markDeadDrive(driveID)
	r.log.Error("Drive Changes: 共享盘 ID 无效（Drive API 返回 404），已暂停增量发现，退避期后自动再试",
		"drive", driveID, "retry_hours", r.cfg.DeadRetrySec/3600, "error", err)
}

// recoverExpired 是 410 的恢复分支（对应 except PageTokenExpiredError
// 处理器）：重取 start token 存好只记 error 日志、不计 errors
// （C-P3-1）；恢复途中 404 同样标 dead。
func (r *Runner) recoverExpired(ctx context.Context, driveID string, stats *Stats) {
	newTok, err := r.getStartPageToken(ctx, driveID)
	if err != nil {
		if isNotFound(err) {
			r.deadDrive(stats, driveID, err)
			return
		}
		stats.Errors++
		r.log.Error("Drive Changes: drive 的 page token 已过期（410），重新获取失败，下轮重试；本轮其余盘继续",
			"drive", driveID, "error", err)
		return
	}
	if newTok == "" {
		stats.Errors++
		r.log.Error("Drive Changes: drive 的 page token 已过期（410），重新获取失败，下轮重试",
			"drive", driveID)
		return
	}
	if err := r.store.SavePageToken(ctx, driveID, newTok); err != nil {
		stats.Errors++
		r.log.Error("Drive Changes: drive 的 page token 重新获取成功但保存失败，下轮重试；本轮其余盘继续",
			"drive", driveID, "error", err)
		return
	}
	r.log.Error("Drive Changes: drive 的 page token 已过期（410），已重新初始化；过期期间的变化可能遗漏，等全量扫描兜底",
		"drive", driveID)
}

func isNotFound(err error) bool {
	var nf *driveauth.NotFoundError
	return errors.As(err, &nf)
}

// getStartPageToken 复刻 get_start_page_token：凭据走 TokenForDrive；
// 拿不到凭据回 ""（不报错）；API 404 透传 NotFoundError，其余 API
// 异常记 error 回 ""。
func (r *Runner) getStartPageToken(ctx context.Context, driveID string) (string, error) {
	token, err := r.drive.TokenForDrive(ctx, driveID, false)
	if err != nil {
		return "", err
	}
	if token == "" {
		r.log.Error("Drive Changes: 拿不到 Drive 凭据")
		return "", nil
	}
	params := map[string]string{"supportsAllDrives": "true"}
	if driveauth.IsPersonalDriveKey(driveID) {
		params["spaces"] = "drive"
	} else {
		params["driveId"] = driveID
	}
	body, _, err := r.drive.APIGet(ctx, token, r.cfg.changesTokenURL(), params)
	if err != nil {
		if isNotFound(err) {
			return "", err
		}
		r.log.Error("Drive Changes: getStartPageToken 失败", "drive", driveID, "error", err)
		return "", nil
	}
	s, _ := body["startPageToken"].(string)
	return s, nil
}

// listChanges 复刻 list_changes：分页拉全，护栏停表抛 pageGuardError；
// 拿不到凭据回 (nil, "", nil)（与 Python 回 ([], None) 同口径，不计
// errors）。个人盘不传 driveId/includeItemsFromAllDrives，改传
// spaces=drive。
func (r *Runner) listChanges(ctx context.Context, pageToken, driveID string) ([]change, string, error) {
	token, err := r.drive.TokenForDrive(ctx, driveID, false)
	if err != nil {
		return nil, "", err
	}
	if token == "" {
		return nil, "", nil
	}
	personal := driveauth.IsPersonalDriveKey(driveID)
	var all []change
	newStart := ""
	next := pageToken
	pages := 0
	for {
		requestToken := next
		params := map[string]string{
			"pageToken":         requestToken,
			"supportsAllDrives": "true",
			"includeRemoved":    "true",
			"pageSize":          "1000",
			"fields":            changesFields,
		}
		if personal {
			params["spaces"] = "drive"
		} else {
			params["driveId"] = driveID
			params["includeItemsFromAllDrives"] = "true"
		}
		body, _, err := r.drive.APIGet(ctx, token, r.cfg.changesListURL(), params)
		if err != nil {
			return nil, "", err
		}
		if rawChanges, ok := body["changes"].([]any); ok {
			for _, raw := range rawChanges {
				if m, ok := raw.(map[string]any); ok {
					all = append(all, parseChange(m))
				}
			}
		}
		if s, ok := body["newStartPageToken"].(string); ok && s != "" {
			newStart = s
		}
		pages++
		rawNext, hasNext := body["nextPageToken"]
		var nextPtr *string
		if hasNext && rawNext != nil {
			if s, ok := rawNext.(string); ok {
				nextPtr = &s
			}
		}
		if nextPtr != nil {
			if reason := pageGuardReason(pages, len(all), requestToken, *nextPtr); reason != "" {
				r.log.Error("Drive Changes: list_changes 分页护栏停表（page token 不推进，下轮重放）",
					"drive", driveID, "reason", reason, "pages", pages, "total", len(all))
				return nil, "", &pageGuardError{msg: fmt.Sprintf(
					"list_changes 分页护栏停表 drive=%s: %s", driveID, reason)}
			}
		}
		if nextPtr == nil || *nextPtr == "" {
			return all, newStart, nil
		}
		next = *nextPtr
	}
}
