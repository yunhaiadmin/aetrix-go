// Package prefetch 是信号预存工人（预见层第三层）：按三档信号预测
// 即将播放的条目，在系统闲时经 proto 内部口（POST /internal/
// prefetch）把头部段（追剧/热门）或续播窗（继续观看）提前取进
// relay 热缓存的 prefetch 类，让首次点开就走本地命中。
//
// 本工人只算候选与记账，绝不自己取流：源解析与取流只有 proto/
// relay 一套（resolvePlayTarget + 挂载腿），worker 直写缓存目录
// 会与 relay 进程内的类别记账/写队列不一致，故一律走内部口。
//
// 纪律（定版形态）：
//   - 只吃闲置产能：近 5 分钟真实起播数或 1 分钟负载比超阈值整轮
//     跳过；候选顺序处理（并发 1 ≤ 上限 2）。
//   - 每日预存字节上限（system_configs 热读）：达上限当天停，跨日
//     按 Asia/Shanghai 日期自动清零（台账键存「日期|已用字节」）。
//   - 防稳态空转：同一条目预热/确认已缓存后进入冷却窗口
//     （PREFETCH_ITEM_COOLDOWN_SEC，默认 6h）不再重复送 proto；继续观看
//     只收 24h 内真播过的（PREFETCH_RESUME_ACTIVE_HOURS）；热门档只在
//     近 6h 有真实起播时预热且每轮最多 3 条（PREFETCH_HOT_ACTIVE_HOURS
//     / PREFETCH_HOT_BATCH）。
//   - 单条失败只记账不重试，下一轮再说；整轮结构化日志汇总
//     候选数/冷却跳过数/实存数/字节/跳过原因分布。
package prefetch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/relay"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// system_configs 键（relay_hot_cache_* 家族，与 relay/proto 同源）。
const (
	KeyFollowEnabled = "relay_hot_cache_prefetch_follow_enabled"
	KeyResumeEnabled = "relay_hot_cache_prefetch_resume_enabled"
	KeyHotEnabled    = "relay_hot_cache_prefetch_hot_enabled"
	KeyResumeWindow  = "relay_hot_cache_prefetch_resume_window_segments"
	KeyDailyBytes    = "relay_hot_cache_prefetch_daily_bytes"
	KeyDailyState    = "relay_hot_cache_prefetch_daily_state"

	defaultResumeWindowSegs = 8
	defaultDailyBytes       = 20 << 30 // 20GiB/日（保守默认，与子额度同量级）
	dailyBytesCeil          = 1000000000000000

	// 稳态止血（2026-12-30，step178 实测 10h：67 个条目各预热 ~40
	// 次、真实拉取 664 MiB、prefetch 命中 0）：
	//   - 同一条目冷却窗口内只送一次 proto，避免每轮 15 分钟反复
	//     解析/拉取（热缓存满时预存段会被真播段挤掉、下轮又重拉）；
	//   - 继续观看只收近期真播过的条目（线上 294 条续播里 24h 内仅
	//     10 条，按 last_played_at 排序选的前 37 条里有 8 天前的僵尸）；
	//   - 热门新片只在近几小时有真实起播时才预热（无人看时纯空转）。
	defaultItemCooldownSec    = 21600.0 // 6h
	itemCooldownSecMin        = 0.0
	itemCooldownSecMax        = 7 * 86400.0
	defaultResumeActiveHours  = 24.0
	defaultHotActiveHours     = 6.0
	activityWindowHoursMax    = 24.0 * 30
	defaultHotBatch           = 3
	hotBatchMax               = 50
	cooldownMapSoftCap        = 4096
	cooldownMapSweepThreshold = 8192
)

// Config 是本工人的全部旋钮（env）。
type Config struct {
	ProtoURL      string  // PREFETCH_PROTO_URL，默认 http://aetrix-go-proto:18083
	Token         string  // PROTO_PREFETCH_TOKEN（与 proto 侧同值）
	IntervalSec   float64 // PREFETCH_INTERVAL_SEC，默认 900，钳 60-86400
	Batch         int     // PREFETCH_BATCH，默认 40，钳 1-500
	BusyPlays5Min int     // PREFETCH_BUSY_PLAYS_5MIN，默认 5，钳 0-100000（0=关此闸）
	LoadRatio     float64 // PREFETCH_LOAD_RATIO，默认 0.7，钳 0.05-10

	ItemCooldown time.Duration // PREFETCH_ITEM_COOLDOWN_SEC，默认 6h，钳 0-7d（0=关冷却）
	ResumeActive time.Duration // PREFETCH_RESUME_ACTIVE_HOURS，默认 24h，钳 0-720h（0=不限）
	HotActive    time.Duration // PREFETCH_HOT_ACTIVE_HOURS，默认 6h，钳 0-720h（0=不限）
	HotBatch     int           // PREFETCH_HOT_BATCH，默认 3，钳 0-50（0=关热门档）
}

// ConfigFromEnv 从进程配置读旋钮。
func ConfigFromEnv(cfg *config.Config) Config {
	c := Config{
		ProtoURL: strings.TrimRight(strings.TrimSpace(cfg.Get("PREFETCH_PROTO_URL", "")), "/"),
		Token:    strings.TrimSpace(cfg.Get("PROTO_PREFETCH_TOKEN", "")),
	}
	if c.ProtoURL == "" {
		c.ProtoURL = "http://aetrix-go-proto:18083"
	}
	c.IntervalSec = envx.FloatRange(cfg.Get("PREFETCH_INTERVAL_SEC", ""), 900, 60, 86400)
	c.Batch = int(envx.FloatRange(cfg.Get("PREFETCH_BATCH", ""), 40, 1, 500))
	c.BusyPlays5Min = int(envx.FloatRange(cfg.Get("PREFETCH_BUSY_PLAYS_5MIN", ""), 5, 0, 100000))
	c.LoadRatio = envx.FloatRange(cfg.Get("PREFETCH_LOAD_RATIO", ""), 0.7, 0.05, 10)
	c.ItemCooldown = time.Duration(envx.FloatRange(cfg.Get("PREFETCH_ITEM_COOLDOWN_SEC", ""),
		defaultItemCooldownSec, itemCooldownSecMin, itemCooldownSecMax) * float64(time.Second))
	c.ResumeActive = time.Duration(envx.FloatRange(cfg.Get("PREFETCH_RESUME_ACTIVE_HOURS", ""),
		defaultResumeActiveHours, 0, activityWindowHoursMax) * float64(time.Hour))
	c.HotActive = time.Duration(envx.FloatRange(cfg.Get("PREFETCH_HOT_ACTIVE_HOURS", ""),
		defaultHotActiveHours, 0, activityWindowHoursMax) * float64(time.Hour))
	c.HotBatch = int(envx.FloatRange(cfg.Get("PREFETCH_HOT_BATCH", ""),
		defaultHotBatch, 0, hotBatchMax))
	return c
}

// Candidate 是一条待预取候选（段号口径与 relay.SegmentSize 同义）。
type Candidate struct {
	ItemID   int64
	Kind     string // head | window
	FirstSeg int64
	LastSeg  int64
	Tier     int // 1 追剧 / 2 继续观看 / 3 热门新片
}

// resumeRow 是继续观看候选的原始行。
type resumeRow struct {
	ItemID           int64
	PositionTicks    int64
	DurationTicks    int64
	MaxPositionTicks int64
	SizeBytes        int64
}

// Store 是本工人的数据口（PG 实现见 pgstore.go）。
type Store interface {
	RecentPlayStarts(ctx context.Context, minutes int) (int, error)
	FollowNext(ctx context.Context, limit int) ([]int64, error)
	// ResumeRows 取未看完的继续观看行；since 非零时只收 last_played_at
	// 不早于 since 的近期活跃条目（零值=不限）。
	ResumeRows(ctx context.Context, limit int, since time.Time) ([]resumeRow, error)
	HotItems(ctx context.Context, limit int) ([]int64, error)
	SysGet(ctx context.Context, key, def string) string
	SysSet(ctx context.Context, key, value, description string) error
}

// protoResult 是内部口的回执。
type protoResult struct {
	FetchedSegs  int64  `json:"fetched_segs"`
	FetchedBytes int64  `json:"fetched_bytes"`
	Reason       string `json:"reason"`
}

// Runner 是信号预存工人。
type Runner struct {
	cfg      Config
	store    Store
	client   *http.Client
	log      *slog.Logger
	counters *workers.Counters

	cooldownMu sync.Mutex
	cooldown   map[int64]time.Time // item_id → 上次送 proto 成功/确认已缓存的时刻
	nowFn      func() time.Time    // 测试注入时钟；nil = time.Now
}

// New 建工人。
func New(cfg Config, store Store, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{
		cfg:      cfg,
		store:    store,
		client:   &http.Client{Timeout: 150 * time.Second},
		log:      log.With("runner", "prefetch"),
		counters: workers.NewCounters(),
		cooldown: map[int64]time.Time{},
	}
}

func (r *Runner) Name() string                { return "prefetch" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// Run 是守护循环：每 IntervalSec 一轮。
func (r *Runner) Run(ctx context.Context) error {
	for {
		r.RunOnce(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(r.cfg.IntervalSec * float64(time.Second))):
		}
	}
}

// RunOnce 跑一轮（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	stats := r.round(ctx)
	if stats.skipped != "" {
		r.log.Info("prefetch round skipped", "reason", stats.skipped)
		return nil
	}
	r.log.Info("prefetch round",
		"candidates", stats.candidates,
		"tier1", stats.perTier[1], "tier2", stats.perTier[2], "tier3", stats.perTier[3],
		"cooldown_skipped", stats.cooldownSkipped,
		"stored", stats.stored, "fetched_bytes", stats.fetchedBytes,
		"daily_used_bytes", stats.dailyUsed, "daily_cap_bytes", stats.dailyCap,
		"reasons", stats.reasons)
	return nil
}

type roundStats struct {
	skipped         string
	candidates      int
	cooldownSkipped int
	perTier         map[int]int
	stored          int
	fetchedBytes    int64
	dailyUsed       int64
	dailyCap        int64
	reasons         map[string]int
}

// round 是一轮的完整流程：闲置闸 → 档位开关/日额度 → 候选 →
// 顺序调内部口 → 台账落盘。错误一律吞进统计（工人不因单轮失败退出）。
func (r *Runner) round(ctx context.Context) roundStats {
	st := roundStats{perTier: map[int]int{}, reasons: map[string]int{}}
	// 闲置闸一：近 5 分钟真实起播。
	if r.cfg.BusyPlays5Min > 0 {
		if n, err := r.store.RecentPlayStarts(ctx, 5); err == nil && n >= r.cfg.BusyPlays5Min {
			st.skipped = "busy_plays"
			return st
		}
	}
	// 闲置闸二：1 分钟负载 / CPU 数。
	if lr := loadRatio(); lr >= r.cfg.LoadRatio {
		st.skipped = "busy_load"
		return st
	}
	// 日额度台账。
	today := shanghaiToday()
	dailyCap := sysInt(r.store.SysGet(ctx, KeyDailyBytes, ""), defaultDailyBytes, 0, dailyBytesCeil)
	st.dailyCap = dailyCap
	dailyUsed := parseDailyState(r.store.SysGet(ctx, KeyDailyState, ""), today)
	st.dailyUsed = dailyUsed
	if dailyCap <= 0 || dailyUsed >= dailyCap {
		st.skipped = "daily_cap"
		return st
	}
	// 候选（三档优先级，跨档按条目去重；冷却窗口内的条目不再送 proto）。
	cands, cooled := r.collect(ctx)
	st.candidates = len(cands)
	st.cooldownSkipped = cooled
	for _, c := range cands {
		st.perTier[c.Tier]++
	}
	// 顺序执行（并发 1）：单条失败记账继续；日额度按实际回执累加，
	// 达上限即停（单窗最多超额一个窗口的量，子额度在 relay 侧兜底）。
	for _, c := range cands {
		if dailyUsed >= dailyCap {
			st.reasons["daily_cap"]++
			break
		}
		res := r.callProto(ctx, c)
		reason := res.Reason
		if reason == "" {
			reason = "no_reason"
		}
		st.reasons[reason]++
		if res.FetchedSegs > 0 {
			st.stored++
			st.fetchedBytes += res.FetchedBytes
			dailyUsed += res.FetchedBytes
		}
		// 预取落盘或已确认在盘：进入冷却窗口，窗口内不再重复预热；
		// 失败（fetch_failed / proto_error 等）不进冷却、下轮可重试。
		if res.FetchedSegs > 0 || reason == "already_cached" {
			r.notePrefetched(c.ItemID)
		}
	}
	st.dailyUsed = dailyUsed
	if st.fetchedBytes > 0 {
		if err := r.store.SysSet(ctx, KeyDailyState,
			formatDailyState(today, dailyUsed),
			"信号预存每日已用字节台账（worker 维护）"); err != nil {
			r.log.Warn("prefetch daily state persist failed", "error", err)
		}
	}
	r.counters.Inc("rounds")
	return st
}

// collect 按档位开关、近期活跃门控、冷却窗口与剩余批量收候选；
// 返回值第二项是被冷却窗口挡下的候选数（观测用）。
func (r *Runner) collect(ctx context.Context) ([]Candidate, int) {
	remaining := r.cfg.Batch
	seen := map[int64]bool{}
	coolSkipped := 0
	var out []Candidate
	add := func(cands []Candidate) {
		for _, c := range cands {
			if remaining <= 0 {
				return
			}
			if seen[c.ItemID] {
				continue
			}
			if r.inCooldown(c.ItemID) {
				coolSkipped++
				continue
			}
			seen[c.ItemID] = true
			out = append(out, c)
			remaining--
		}
	}
	if sysOn(r.store.SysGet(ctx, KeyFollowEnabled, "")) && remaining > 0 {
		if ids, err := r.store.FollowNext(ctx, remaining); err == nil {
			add(planHeads(ids, 1, remaining))
		} else {
			r.log.Warn("prefetch follow query failed", "error", err)
		}
	}
	if sysOn(r.store.SysGet(ctx, KeyResumeEnabled, "")) && remaining > 0 {
		windowSegs := sysInt(r.store.SysGet(ctx, KeyResumeWindow, ""),
			defaultResumeWindowSegs, 1, 256)
		var since time.Time
		if r.cfg.ResumeActive > 0 {
			// last_played_at 是 naive UTC（与写入方 now() 一致），截止时刻也取 UTC。
			since = r.now().UTC().Add(-r.cfg.ResumeActive)
		}
		if rows, err := r.store.ResumeRows(ctx, remaining, since); err == nil {
			add(planResumes(rows, windowSegs, remaining))
		} else {
			r.log.Warn("prefetch resume query failed", "error", err)
		}
	}
	// 热门新片档最投机：还需「近 HotActive 小时内有真实起播」
	// （无人观看的时段整档跳过），且每轮最多 HotBatch 条。
	if sysOn(r.store.SysGet(ctx, KeyHotEnabled, "")) && remaining > 0 && r.cfg.HotBatch > 0 {
		if r.hotWindowActive(ctx) {
			lim := remaining
			if r.cfg.HotBatch < lim {
				lim = r.cfg.HotBatch
			}
			if ids, err := r.store.HotItems(ctx, lim); err == nil {
				add(planHeads(ids, 3, lim))
			} else {
				r.log.Warn("prefetch hot query failed", "error", err)
			}
		}
	}
	return out, coolSkipped
}

func (r *Runner) now() time.Time {
	if r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

// hotWindowActive 判断热门档门控：HotActive<=0 时不设限；否则要求近
// HotActive 小时内有真实起播（读失败按无活跃、整档跳过——预存是闲时
// 投机活，宁可不干也不空转）。
func (r *Runner) hotWindowActive(ctx context.Context) bool {
	if r.cfg.HotActive <= 0 {
		return true
	}
	minutes := int(r.cfg.HotActive / time.Minute)
	if minutes < 1 {
		minutes = 1
	}
	n, err := r.store.RecentPlayStarts(ctx, minutes)
	return err == nil && n > 0
}

// inCooldown 判断条目是否仍在冷却窗口内。
func (r *Runner) inCooldown(itemID int64) bool {
	if r.cfg.ItemCooldown <= 0 {
		return false
	}
	r.cooldownMu.Lock()
	defer r.cooldownMu.Unlock()
	at, ok := r.cooldown[itemID]
	return ok && r.now().Sub(at) < r.cfg.ItemCooldown
}

// notePrefetched 记一条候选已预热（或已确认在缓存），进入冷却窗口。
// 表按上限剪枝，防长期运行无限增长。
func (r *Runner) notePrefetched(itemID int64) {
	if r.cfg.ItemCooldown <= 0 {
		return
	}
	r.cooldownMu.Lock()
	defer r.cooldownMu.Unlock()
	if r.cooldown == nil {
		r.cooldown = map[int64]time.Time{}
	}
	now := r.now()
	if len(r.cooldown) >= cooldownMapSweepThreshold {
		for id, at := range r.cooldown {
			if now.Sub(at) >= r.cfg.ItemCooldown {
				delete(r.cooldown, id)
			}
		}
		if len(r.cooldown) > cooldownMapSoftCap {
			r.cooldown = map[int64]time.Time{}
		}
	}
	r.cooldown[itemID] = now
}

// callProto 调 proto 内部口预取一条候选；任何传输/协议失败回
// reason=proto_error（只记账，不重试）。
func (r *Runner) callProto(ctx context.Context, c Candidate) protoResult {
	body, err := json.Marshal(map[string]any{
		"item_id": c.ItemID, "kind": c.Kind,
		"first_seg": c.FirstSeg, "last_seg": c.LastSeg,
	})
	if err != nil {
		return protoResult{Reason: "proto_error"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		r.cfg.ProtoURL+"/internal/prefetch", bytes.NewReader(body))
	if err != nil {
		return protoResult{Reason: "proto_error"}
	}
	req.Header.Set("Content-Type", "application/json")
	if r.cfg.Token != "" {
		req.Header.Set("X-Prefetch-Token", r.cfg.Token)
	}
	// request_id 透传（批 1 观测先行）：worker 是后台任务、无入站
	// 请求可沿用，SetRequestIDHeader 生成新 id 发给 proto；两边
	// 的日志凭此 id 关联（失败日志里记下该值）。
	httpx.SetRequestIDHeader(req)
	rid := req.Header.Get(httpx.RequestIDHeader)
	resp, err := r.client.Do(req)
	if err != nil {
		r.log.Warn("prefetch proto call failed", "item_id", c.ItemID, "error", err, "request_id", rid)
		return protoResult{Reason: "proto_error"}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		r.log.Warn("prefetch proto non-200",
			"item_id", c.ItemID, "status", resp.StatusCode, "body", string(raw), "request_id", rid)
		return protoResult{Reason: fmt.Sprintf("proto_http_%d", resp.StatusCode)}
	}
	var res protoResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return protoResult{Reason: "proto_error"}
	}
	return res
}

// ---- 纯逻辑（单测口） -------------------------------------------------

// planHeads 把条目 id 列表规划成头部预取候选（去重、限量）。
func planHeads(ids []int64, tier int, limit int) []Candidate {
	if limit <= 0 {
		return nil
	}
	seen := map[int64]bool{}
	var out []Candidate
	for _, id := range ids {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		// LastSeg 对 head 无意义（proto 按配置的头部段数定窗），给 0。
		out = append(out, Candidate{ItemID: id, Kind: "head", Tier: tier})
		if len(out) >= limit {
			break
		}
	}
	return out
}

// planResumes 把继续观看行规划成续播窗候选：窗算不出的行跳过。
func planResumes(rows []resumeRow, windowSegs int64, limit int) []Candidate {
	if limit <= 0 {
		return nil
	}
	seen := map[int64]bool{}
	var out []Candidate
	for _, row := range rows {
		if row.ItemID <= 0 || seen[row.ItemID] {
			continue
		}
		dur := row.DurationTicks
		if dur <= 0 {
			dur = row.MaxPositionTicks
		}
		first, last, ok := resumeWindow(row.PositionTicks, dur, row.SizeBytes, windowSegs)
		if !ok {
			continue
		}
		seen[row.ItemID] = true
		out = append(out, Candidate{
			ItemID: row.ItemID, Kind: "window",
			FirstSeg: first, LastSeg: last, Tier: 2,
		})
		if len(out) >= limit {
			break
		}
	}
	return out
}

// resumeWindow 计算续播窗 [first, last]（段号）：中心段是续播字节
// 偏移所在段，窗含中心段前 2 段（回摆重叠）起共 windowSegs 段，
// 按文件总段数钳尾。位置/时长/大小任一缺失或已看完回 ok=false。
// 偏移用浮点算比例再落字节，避免 ticks×size 溢出 int64。
func resumeWindow(positionTicks, durationTicks, sizeBytes, windowSegs int64) (int64, int64, bool) {
	if positionTicks <= 0 || durationTicks <= 0 || sizeBytes <= 0 || windowSegs <= 0 {
		return 0, 0, false
	}
	if positionTicks >= durationTicks {
		return 0, 0, false
	}
	off := int64(float64(positionTicks) / float64(durationTicks) * float64(sizeBytes))
	center := off / relay.SegmentSize
	first := center - 2
	if first < 0 {
		first = 0
	}
	last := first + windowSegs - 1
	maxSeg := (sizeBytes+relay.SegmentSize-1)/relay.SegmentSize - 1
	if last > maxSeg {
		last = maxSeg
	}
	if first > last {
		return 0, 0, false
	}
	return first, last, true
}

// sysOn 读开关型 system_configs 值：空=默认开；
// 0/false/no/off 关，其余开。
func sysOn(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// sysInt 读整数型 system_configs 值：非法/空回默认，钳 [min, max]。
func sysInt(raw string, def, min, max int64) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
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

// parseDailyState 解析日台账「YYYY-MM-DD|bytes」：日期不是今天、
// 格式坏、字节非法一律按 0（新的一天从零记）。
func parseDailyState(raw, today string) int64 {
	parts := strings.Split(strings.TrimSpace(raw), "|")
	if len(parts) != 2 || parts[0] != today {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func formatDailyState(today string, used int64) string {
	return today + "|" + strconv.FormatInt(used, 10)
}

// shanghaiToday 是 Asia/Shanghai 的当天日期（台账跨日口径）。
func shanghaiToday() string {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	return time.Now().In(loc).Format("2006-01-02")
}

// loadRatio 是 1 分钟负载 / CPU 数（读不到按 0，不拦活）。
func loadRatio() float64 {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || runtime.NumCPU() <= 0 {
		return 0
	}
	return v / float64(runtime.NumCPU())
}
