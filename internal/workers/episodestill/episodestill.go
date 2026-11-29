// Package episodestill 是第 3 步第三个工人：截图补剧照。
//
// 逐项对齐 Python backend/emby_server/episode_still_worker.py 的语义
// （规格 docs/go-migration/workers-spec.md §11 对齐表）：只补完全无图
// 的单集（四图字段全空），从视频约 1/3 处截一帧（近黑换 1/2 处再截
// 一次），落本地图床并回写 poster_path＋primary_image_source
// ＝"screenshot"，落图时算 poster_blur_hash；尝试台账落
// emby_episode_still_attempts（每条 ≤2 次、重试隔日、每晚默认
// 100 条上限）。
//
// 输入解析复用 probe 的 Resolver（与探测同一条读路，本机文件查存在、
// 挂载与 .strm 同口径）；截帧调 ffmpeg 子进程（与 Python 同参同序）；blurhash 按 blurhash_util.py 的口径
// 在本包内纯 Go 实现（4×3 分量、32×32 LANCZOS 缩略、DCT＋base83）。
package episodestill

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/probe"
)

// 配置键名（system_configs 家族 episode_still，与 Python
// CONFIG_DEFAULTS 逐字一致；热读、代码默认兜底）。
const (
	keyEnabled      = "episode_still_enabled"
	keyNightlyLimit = "episode_still_nightly_limit"
	keyTimeoutSec   = "episode_still_timeout_sec"
	keyProbeMB      = "episode_still_probe_mb"
	keyConcurrency  = "episode_still_concurrency"
)

// 写死值（Python 模块级常量）。
const (
	maxAttempts    = 2
	batchPerRound  = 20
	darkLuminance  = 6.0
	minFrameBytes  = 1024
	frameWidth     = 640
	itemPause      = time.Second // 条与条之间的停顿（Python _ITEM_PAUSE_SEC）
	defaultPollSec = 300
)

// Config 是 env 层旋钮（与 Python env 逐字对齐）。
type Config struct {
	LocalizeEnabled bool    // EMBY_LOCALIZE_IMAGES（默认关）
	ImageDir        string  // EMBY_IMAGE_DIR / EMBY_CACHE_DIR 派生
	FFmpegPath      string  // EMBY_FFMPEG_PATH，默认 "ffmpeg"
	PollSeconds     int     // EPISODE_STILL_POLL_SEC，默认 300，钳 [10,86400]
	ForegroundSec   float64 // FOREGROUND_ACTIVE_SECONDS，默认 60；<=0 关前台闸
}

// RoundConfig 是 system_configs 家族的每轮配置（Python resolve_config
// 的等价物：类型化＋钳制，读不到回代码默认，绝不抛）。
type RoundConfig struct {
	Enabled      bool // episode_still_enabled，默认开
	NightlyLimit int  // 默认 100，钳 [0,2000]
	TimeoutSec   int  // 默认 30，钳 [5,120]
	ProbeMB      int  // 默认 8，钳 [1,50]
	Concurrency  int  // 默认 1，钳 [1,2]
}

func envFlag(cfg *config.Config, key string, def bool) bool {
	raw := strings.ToLower(strings.TrimSpace(cfg.Get(key, "")))
	if raw == "" {
		return def
	}
	switch raw {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

func envInt(cfg *config.Config, key string, def, min, max int) int {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			v = n
		}
	}
	if v < min {
		v = min
	}
	if max > 0 && v > max {
		v = max
	}
	return v
}

func envFloat(cfg *config.Config, key string, def float64) float64 {
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			return f
		}
	}
	return def
}

// ConfigFromEnv 按 Python 口径从配置层组装 Config。
func ConfigFromEnv(cfg *config.Config) Config {
	imageDir := strings.TrimSpace(cfg.Get("EMBY_IMAGE_DIR", ""))
	if imageDir == "" {
		base := strings.TrimSpace(cfg.Get("EMBY_CACHE_DIR", ""))
		if base == "" {
			base = "/tmp/aetrix_cache"
		}
		imageDir = filepath.Join(base, "images")
	}
	return Config{
		LocalizeEnabled: envFlag(cfg, "EMBY_LOCALIZE_IMAGES", false),
		ImageDir:        imageDir,
		FFmpegPath:      strings.TrimSpace(cfg.Get("EMBY_FFMPEG_PATH", "ffmpeg")),
		PollSeconds:     envInt(cfg, "EPISODE_STILL_POLL_SEC", defaultPollSec, 10, 86400),
		ForegroundSec:   envFloat(cfg, "FOREGROUND_ACTIVE_SECONDS", 60),
	}
}

// Item 是 processItem 所需的条目字段子集（NULL 已归一化）。
type Item struct {
	ID                   int64
	GUID                 string
	ItemType             string
	FilePath             string
	Container            string
	Size                 int64
	DurationTicks        int64
	MetadataRuntimeTicks int64
	PosterPath           string
	PrimaryImageURL      string
	BackdropPath         string
	BackdropImageURL     string
	MetadataLocked       bool
	DeletedAt            *time.Time
	MergedIntoID         *int64
}

// Attempt 是 emby_episode_still_attempts 的一行。
type Attempt struct {
	ItemID        int64
	Attempts      int
	Status        string
	LastAttemptAt *time.Time
	LastError     string
}

// Store 是本工人对 PG 的全部需求（接口隔离便于单测用假实现）。
type Store interface {
	// FindCandidates 取本轮待补的单集 id（id 升序，Python find_candidates
	// 同口径；dayStart 为本地今日 0 点）。
	FindCandidates(ctx context.Context, limit int, dayStart time.Time) ([]int64, error)
	// LoadItem 读一条条目（不存在返回 (nil, nil)）。
	LoadItem(ctx context.Context, id int64) (*Item, error)
	// LoadAttempt 读一条尝试台账（不存在返回 (nil, nil)）。
	LoadAttempt(ctx context.Context, itemID int64) (*Attempt, error)
	// NightlyUsed 读今日已尝试条数（last_attempt_at 落在今天的行数）。
	NightlyUsed(ctx context.Context, dayStart time.Time) (int, error)
	// RecordAttempt 记一次尝试（Python _record_attempt 等价物：次数+1、
	// last_attempt_at=now；ok → done、last_error=NULL；失败 → attempts
	// 满 2 次记 given_up 否则 failed、last_error 截断 255 字符）。
	RecordAttempt(ctx context.Context, itemID int64, ok bool, errMsg string, now time.Time) error
	// LandItem 回写落图结果（poster_path＋来源标记＋blurhash，blurHash
	// 为 nil 时写 NULL）。与尝试记账分两次提交（与 Python 的两次
	// db.commit() 同序）。
	LandItem(ctx context.Context, itemID int64, posterPath string, blurHash *string) error
}

// Result 是一轮的计数（口径与 Python run_round 返回 dict 一致）。
type Result struct {
	Landed  int
	Failed  int
	Skipped int
	Yielded int
	Busy    int
	Quota   int
}

// Count 按 outcome 名累加（未知名忽略，与 Python counts.get 的容错同口径）。
func (r *Result) Count(outcome string) {
	switch outcome {
	case "landed":
		r.Landed++
	case "failed":
		r.Failed++
	case "skipped":
		r.Skipped++
	case "yielded":
		r.Yielded++
	case "busy":
		r.Busy++
	case "quota":
		r.Quota++
	}
}

// Runner 是 episode_still 工人。
type Runner struct {
	cfg      Config
	store    Store
	syscfg   *workers.SysConfig
	resolver *probe.Resolver
	redis    *workers.RedisMini
	log      *slog.Logger
	counters *workers.Counters
}

// New 建工人。redis 可为 nil（前台闸按不活跃降级）。
func New(cfg Config, store Store, syscfg *workers.SysConfig, resolver *probe.Resolver, redis *workers.RedisMini, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{
		cfg:      cfg,
		store:    store,
		syscfg:   syscfg,
		resolver: resolver,
		redis:    redis,
		log:      log.With("runner", "episode_still"),
		counters: workers.NewCounters(),
	}
}

func (r *Runner) Name() string                { return "episode_still" }
func (r *Runner) Counters() *workers.Counters { return r.counters }

// RunOnce 跑一轮（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	_, err := r.RunBatch(ctx)
	return err
}

// Run 是守护循环：先跑一轮，之后每 PollSeconds 一轮；轮次错误只记
// 日志不退出（与 Python 守护线程单轮失败不杀线程的口径一致），
// ctx 取消即返回。
func (r *Runner) Run(ctx context.Context) error {
	for {
		if _, err := r.RunBatch(ctx); err != nil && ctx.Err() == nil {
			r.log.Error("episode still round failed", "error", err)
			r.counters.Inc("round_errors")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(r.cfg.PollSeconds) * time.Second):
		}
	}
}

// RunBatch 跑一轮补图（Python run_round 等价物）。
func (r *Runner) RunBatch(ctx context.Context) (Result, error) {
	var res Result
	r.counters.Inc("rounds")
	rc := r.resolveConfig(ctx)
	if !rc.Enabled || !r.cfg.LocalizeEnabled {
		return res, nil
	}
	dayStart := DayStart(time.Now())
	used, err := r.store.NightlyUsed(ctx, dayStart)
	if err != nil {
		return res, err
	}
	remaining := rc.NightlyLimit - used
	if remaining <= 0 {
		return res, nil
	}
	limit := batchPerRound
	if remaining < limit {
		limit = remaining
	}
	ids, err := r.store.FindCandidates(ctx, limit, dayStart)
	if err != nil {
		return res, err
	}
	// 并发闸：Python 的 _gate(size) 是进程内信号量（配置变更时换新闸）；
	// Go 侧每轮按当轮并发建一个有界池，轮次串行派活（配额/尝试门要求
	// 逐条判定），同一时刻在途 job ≤1，与 Python 守护线程的串行形态
	// 一致。busy 口径见规格 §11.5 偏差。
	pool := workers.NewPool(rc.Concurrency)
	defer pool.Close()
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		outcome, err := r.processItem(ctx, rc, dayStart, pool, id)
		if err != nil {
			return res, err
		}
		res.Count(outcome)
		r.counters.Inc(outcome)
		if outcome == "yielded" {
			break // 前台活跃：整轮停手，下一轮再来
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(itemPause):
		}
	}
	if res.Landed+res.Failed+res.Skipped+res.Yielded+res.Busy+res.Quota > 0 {
		r.log.Info("episode still round",
			"landed", res.Landed, "failed", res.Failed, "skipped", res.Skipped,
			"yielded", res.Yielded, "busy", res.Busy, "quota", res.Quota)
	}
	return res, nil
}

// resolveConfig 读本家族配置（类型化＋钳制）；读不到回代码默认，
// 绝不抛（与 Python resolve_config 的 except→默认同口径）。
func (r *Runner) resolveConfig(ctx context.Context) RoundConfig {
	rc := RoundConfig{Enabled: true, NightlyLimit: 100, TimeoutSec: 30, ProbeMB: 8, Concurrency: 1}
	if r.syscfg == nil {
		return rc
	}
	readBool := func(key string, def bool) bool {
		v, err := r.syscfg.Get(ctx, key, "")
		if err != nil {
			r.log.Warn("episode still config read failed, using default", "key", key, "error", err)
			return def
		}
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" {
			return def
		}
		return v == "true" || v == "1" || v == "yes" || v == "on"
	}
	readInt := func(key string, def, lo, hi int) int {
		v, err := r.syscfg.Get(ctx, key, "")
		if err != nil {
			r.log.Warn("episode still config read failed, using default", "key", key, "error", err)
			return def
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return def
		}
		if n < lo {
			n = lo
		}
		if n > hi {
			n = hi
		}
		return n
	}
	rc.Enabled = readBool(keyEnabled, true)
	rc.NightlyLimit = readInt(keyNightlyLimit, 100, 0, 2000)
	rc.TimeoutSec = readInt(keyTimeoutSec, 30, 5, 120)
	rc.ProbeMB = readInt(keyProbeMB, 8, 1, 50)
	rc.Concurrency = readInt(keyConcurrency, 1, 1, 2)
	return rc
}

// DayStart 返回本地今日 0 点（Python _day_start 等价物）。
func DayStart(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// isImageless 是四图字段全空才算完全无图（任一有值即有图）。
func isImageless(it *Item) bool {
	for _, f := range []string{it.PosterPath, it.PrimaryImageURL, it.BackdropPath, it.BackdropImageURL} {
		if strings.TrimSpace(f) != "" {
			return false
		}
	}
	return true
}

// candidateOK 是单条复核（与 find_candidates 的 SQL 口径逐项一致）。
func candidateOK(it *Item) bool {
	if it == nil || it.ItemType != "episode" {
		return false
	}
	if it.DeletedAt != nil || it.MergedIntoID != nil {
		return false
	}
	if it.MetadataLocked {
		return false
	}
	if strings.TrimSpace(it.FilePath) == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(it.Container), "iso") {
		return false
	}
	return isImageless(it)
}

// attemptAllowed 是尝试门：没试过可试；失败未满 2 次且上次在今天
// 之前可重试（与 Python _attempt_allowed 逐字一致）。
func attemptAllowed(att *Attempt, dayStart time.Time) bool {
	if att == nil {
		return true
	}
	if att.Status != "failed" {
		return false
	}
	if att.Attempts >= maxAttempts {
		return false
	}
	if att.LastAttemptAt == nil {
		return true
	}
	return att.LastAttemptAt.Before(dayStart)
}

// durationSeconds 返回条目时长（秒；duration_ticks 优先，
// metadata_runtime_ticks 兜底，与 seek_seconds 的取数一致）。
func durationSeconds(it *Item) float64 {
	ticks := it.DurationTicks
	if ticks == 0 {
		ticks = it.MetadataRuntimeTicks
	}
	return float64(ticks) / 10_000_000.0
}

// seekSeconds 是截帧位置：时长约 1/3；时长未知/太短时用固定 10 秒兜底。
func seekSeconds(it *Item) float64 {
	if d := durationSeconds(it); d >= 30 {
		return d / 3.0
	}
	return 10.0
}

// processItem 同步处理一条（Python process_item 等价物）。返回结果
// 分类 landed/failed/skipped/quota/yielded/busy；error 仅用于基础设施
// 失败（DB 异常等，Python 侧会以异常打断整轮）。
func (r *Runner) processItem(ctx context.Context, rc RoundConfig, dayStart time.Time, pool *workers.Pool, itemID int64) (string, error) {
	item, err := r.store.LoadItem(ctx, itemID)
	if err != nil {
		return "", err
	}
	if !candidateOK(item) {
		return "skipped", nil
	}
	att, err := r.store.LoadAttempt(ctx, itemID)
	if err != nil {
		return "", err
	}
	if !attemptAllowed(att, dayStart) {
		return "skipped", nil
	}
	used, err := r.store.NightlyUsed(ctx, dayStart)
	if err != nil {
		return "", err
	}
	if used >= rc.NightlyLimit {
		return "quota", nil
	}
	if r.cfg.ForegroundSec > 0 && workers.ForegroundActive(ctx, r.redis,
		time.Duration(r.cfg.ForegroundSec*float64(time.Second))) {
		return "yielded", nil
	}
	// 并发闸内做慢活（解析＋截帧＋落图＋回写），与 Python 的
	// gate.acquire(blocking=False) → try/finally release 同构；守护
	// 串行形态下闸恒可获得，busy 在此不可达（见规格 §11.5）。
	var outcome string
	var jobErr error
	if submitErr := pool.Submit(ctx, func(jobCtx context.Context) error {
		outcome, jobErr = r.processOne(jobCtx, rc, item)
		return nil
	}); submitErr != nil {
		return "", submitErr
	}
	return outcome, jobErr
}

// processOne 是闸内的慢活：解析输入 → 截帧 → 落图 → 回写。
// 只写图片字段与尝试台账，绝不碰 enrich_status 等刮削状态。
func (r *Runner) processOne(ctx context.Context, rc RoundConfig, item *Item) (string, error) {
	probeItem := &probe.ItemRow{
		ID: item.ID, GUID: item.GUID, FilePath: item.FilePath,
		Container: item.Container, Size: item.Size,
		DurationTicks: item.DurationTicks,
	}
	resolved, kind, err := r.resolver.ResolveProbeInput(ctx, probeItem)
	if err != nil {
		return "", err
	}
	if resolved == nil {
		if kind == "deferred" {
			// 凭据型 provider 未移植（115/Drive/云 139，第 4 步）：不记
			// 尝试、不耗次数，下一轮再议（与 probe 的 D-1 同处置）。
			r.counters.Inc("deferred")
			return "skipped", nil
		}
		// resolved 为 nil：挂载缺失/解析失败/本机文件不存在（Python
		// resolve_probe_input 的本机分支用 os.path.isfile 查存在，
		// Go resolver 用 os.Stat＋IsRegular——同口径）。
		if err := r.store.RecordAttempt(ctx, item.ID, false, "无法解析读取地址", time.Now()); err != nil {
			return "", err
		}
		return "failed", nil
	}
	data, err := CaptureStill(ctx, resolved, item, rc, r.cfg.FFmpegPath)
	if err != nil {
		return "", err
	}
	if data == nil {
		if err := r.store.RecordAttempt(ctx, item.ID, false, "截帧失败", time.Now()); err != nil {
			return "", err
		}
		return "failed", nil
	}
	landed, err := LandFrame(item, data, r.cfg.ImageDir)
	if err != nil {
		return "", err
	}
	// 落图时算 poster_blur_hash；算不出写 NULL，不拖累落图（与 Python
	// 的 try/except → None 同口径）。
	blur := EncodeBlurHashFile(landed)
	if err := r.store.LandItem(ctx, item.ID, landed, blur); err != nil {
		return "", err
	}
	if err := r.store.RecordAttempt(ctx, item.ID, true, "", time.Now()); err != nil {
		return "", err
	}
	return "landed", nil
}

// LandFrame 把帧字节落进本地图床（与 image_store 相同的分片布局），
// 返回落盘绝对路径。tmp 唯一名＋os.Replace 原子发布（与 Python
// _land 同口径；不 fsync，Python 也不 fsync）。
func LandFrame(item *Item, data []byte, imageDir string) (string, error) {
	sum := sha1.Sum([]byte("episode-still:" + item.GUID))
	digest := hex.EncodeToString(sum[:])[:24]
	path := filepath.Join(imageDir, digest[:2], digest+".jpg")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	tmp := fmt.Sprintf("%s.%d.%s.part", path, os.Getpid(), randHex(16))
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return path, nil
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 极罕见失败时退回时间戳派生（tmp 名唯一性不依赖它）。
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
