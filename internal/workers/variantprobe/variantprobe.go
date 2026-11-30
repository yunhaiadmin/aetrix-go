// Package variantprobe 是第 3 步 probe 工人的附属工人：播放变体
// 可用性探活（cedar-stack 的 emby_server/variant_availability.py）。
// 从最近播放成功事件采样出「变体×挂载」目标，逐个做 1 字节 Range
// 探活，连续失败达阈值把变体标 unavailable（播放选路据此避让）。
//
// 与 Python 的明示偏差（规格 §10.6）：
//   - D-2 已结案（第 4 步 S0）：drive_relay/drive_direct 目标经
//     internal/driveauth 取 SA Bearer 实探（无 drive_file_id →
//     unknown、无 token → credential_error，与 Python 逐项一致）；
//     凭据层未注入时仍跳过不记账（保持旧保护口径，不把健康变体
//     误翻 unavailable）；
//   - D-5：mount_relay 目标解析不走 mounts 的解析缓存，每轮现解析
//     （结果等价，探活周期 300s/≤20 目标，量级可忽略）。
package variantprobe

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/probe"
)

// Config 是变体探活的全部旋钮（env 与 Python 逐字对齐）。
type Config struct {
	Enabled          bool    // VARIANT_AVAILABILITY_PROBE_ENABLED，默认关
	IntervalSec      float64 // VARIANT_AVAILABILITY_PROBE_INTERVAL_SEC，默认 300，钳 [10,86400]
	FailureThreshold int     // VARIANT_AVAILABILITY_FAILURE_THRESHOLD，默认 3，钳 [1,100]
	TimeoutSec       float64 // VARIANT_AVAILABILITY_PROBE_TIMEOUT_SEC，默认 10，钳 [0.5,120]
	MaxTargets       int     // VARIANT_AVAILABILITY_MAX_TARGETS_PER_CYCLE，默认 20，钳 [1,200]
	WindowHours      int     // VARIANT_AVAILABILITY_WINDOW_HOURS，默认 24，钳 [1,720]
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

func envInt(cfg *config.Config, key string, def, lo, hi int) int {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			v = n
		}
	}
	if v < lo {
		v = lo
	}
	if hi > 0 && v > hi {
		v = hi
	}
	return v
}

func envFloat(cfg *config.Config, key string, def, lo, hi float64) float64 {
	v := def
	if raw := strings.TrimSpace(cfg.Get(key, "")); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			v = f
		}
	}
	if v < lo {
		v = lo
	}
	if hi > 0 && v > hi {
		v = hi
	}
	return v
}

// ConfigFromEnv 按 Python 口径组装 Config。
func ConfigFromEnv(cfg *config.Config) Config {
	return Config{
		Enabled:          envFlag(cfg, "VARIANT_AVAILABILITY_PROBE_ENABLED", false),
		IntervalSec:      envFloat(cfg, "VARIANT_AVAILABILITY_PROBE_INTERVAL_SEC", 300, 10, 86400),
		FailureThreshold: envInt(cfg, "VARIANT_AVAILABILITY_FAILURE_THRESHOLD", 3, 1, 100),
		TimeoutSec:       envFloat(cfg, "VARIANT_AVAILABILITY_PROBE_TIMEOUT_SEC", 10, 0.5, 120),
		MaxTargets:       envInt(cfg, "VARIANT_AVAILABILITY_MAX_TARGETS_PER_CYCLE", 20, 1, 200),
		WindowHours:      envInt(cfg, "VARIANT_AVAILABILITY_WINDOW_HOURS", 24, 1, 720),
	}
}

// Outcome 是单目标探活结局（apply_probe_result 的输入语义）。
type Outcome string

const (
	OutcomeOK                Outcome = "ok"
	OutcomeUnknown           Outcome = "unknown"
	OutcomeCredentialError   Outcome = "credential_error"
	OutcomeRemoteUnavailable Outcome = "remote_unavailable"
	// OutcomeDeferred 是 Go 侧内部结局（Python 无）：依赖未移植子
	// 系统的目标跳过不记账（偏差 D-2）。
	OutcomeDeferred Outcome = "deferred"
)

// IsFailure 对应 Python 的失败两类判定。
func (o Outcome) IsFailure() bool {
	return o == OutcomeCredentialError || o == OutcomeRemoteUnavailable
}

// VariantKey 对应 variant_availability.variant_key。
func VariantKey(variant string, mountID *int64) string {
	if variant == "mount_relay" && mountID != nil {
		return "mount_relay:" + strconv.FormatInt(*mountID, 10)
	}
	return variant
}

// ClassifyHTTPStatus 对应 classify_http_status。
func ClassifyHTTPStatus(status int, contentType string) Outcome {
	switch {
	case status == 206:
		return OutcomeOK
	case status == 200:
		ctype := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
		if ctype == "text/html" {
			return OutcomeRemoteUnavailable
		}
		return OutcomeOK
	case status == 401 || status == 403:
		return OutcomeCredentialError
	case status == 404:
		return OutcomeUnknown
	default:
		return OutcomeRemoteUnavailable
	}
}

// Target 是一个探活目标（build_probe_targets 的产出）。
type Target struct {
	Key         string
	Variant     string
	MountID     *int64
	ItemID      int64
	FilePath    string
	DriveFileID string
}

// Result 是一轮的计数（probe_variants_once 的返回子集）。
type Result struct {
	Targets  int
	Probed   int
	OK       int
	Failed   int
	Unknown  int
	Deferred int
}

// Store 是变体探活对 PG 的全部需求。
type Store interface {
	// BuildTargets 采样最近播放成功事件并组装目标（去重/过滤/限量
	// 在实现内按 Python 口径完成）。
	BuildTargets(ctx context.Context, windowHours, limit int) ([]Target, error)
	// ApplyResults 在一个事务内逐个落状态机（整轮提交/回滚）。
	ApplyResults(ctx context.Context, results []TargetOutcome) error
}

// TargetOutcome 是 (目标键, 结局) 对。
type TargetOutcome struct {
	Key     string
	Outcome Outcome
}

// Runner 是变体探活工人本体。
type Runner struct {
	cfg       Config
	store     Store
	resolver  *probe.Resolver
	driveAuth probe.DriveAuth // 第 4 步 S0 凭据层（D-2 结案）；nil 时 drive 目标跳过
	counters  *workers.Counters
	log       *slog.Logger
}

// New 建 Runner。driveAuth 为凭据层（internal/driveauth 适配），
// 可为 nil（drive 类目标保持跳过不记账）。
func New(cfg Config, store Store, resolver *probe.Resolver, driveAuth probe.DriveAuth, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{cfg: cfg, store: store, resolver: resolver, driveAuth: driveAuth,
		counters: workers.NewCounters(), log: log.With("runner", "variant_availability_probe")}
}

// Name 返回 Runner 名。
func (r *Runner) Name() string { return "variant_availability_probe" }

// Counters 实现 workers.Countered。
func (r *Runner) Counters() *workers.Counters { return r.counters }

// httpRangeProbe 对应 http_range_probe：GET Range bytes=0-0，只读
// 状态行与 Content-Type 不读体；传输异常按 remote_unavailable。
func (r *Runner) httpRangeProbe(ctx context.Context, rawurl string, headers map[string]string) Outcome {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
	if err != nil {
		return OutcomeRemoteUnavailable
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Range", "bytes=0-0")
	client := &http.Client{Timeout: time.Duration(r.cfg.TimeoutSec * float64(time.Second))}
	resp, err := client.Do(req)
	if err != nil {
		return OutcomeRemoteUnavailable
	}
	defer func() {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 0))
		resp.Body.Close()
	}()
	return ClassifyHTTPStatus(resp.StatusCode, resp.Header.Get("Content-Type"))
}

// fetchOne 对应 build_fetch_fn 造出的单目标探活函数。
func (r *Runner) fetchOne(ctx context.Context, t Target) Outcome {
	switch t.Variant {
	case "mount_relay":
		target, err := r.resolver.ResolvePlayTarget(ctx, t.FilePath)
		if err != nil {
			if errors.Is(err, probe.ErrProviderDeferred) {
				return OutcomeDeferred
			}
			msg := err.Error()
			if strings.Contains(msg, "不存在") || strings.Contains(msg, "已停用") {
				return OutcomeUnknown
			}
			return OutcomeRemoteUnavailable
		}
		if target == nil {
			return OutcomeRemoteUnavailable
		}
		if target.Kind == "local" {
			f, err := os.Open(target.Value)
			if err != nil {
				if os.IsNotExist(err) {
					return OutcomeUnknown
				}
				return OutcomeRemoteUnavailable
			}
			defer f.Close()
			buf := make([]byte, 1)
			if _, err := f.Read(buf); err != nil && err != io.EOF {
				return OutcomeRemoteUnavailable
			}
			return OutcomeOK
		}
		return r.httpRangeProbe(ctx, target.Value, target.Headers)
	case "drive_relay", "drive_direct":
		// D-2 结案（第 4 步 S0）：与 Python build_fetch_fn 的 drive
		// 分支逐项一致——无 drive_file_id → unknown；凭据层未注入
		// 时跳过不记账（保护口径）；无 token → credential_error；
		// 其余带 Bearer 对 alt=media 地址做 1 字节 Range 探活。
		if t.DriveFileID == "" {
			return OutcomeUnknown
		}
		if r.driveAuth == nil {
			return OutcomeDeferred
		}
		token := r.driveAuth.BearerToken(ctx, "")
		if token == "" {
			return OutcomeCredentialError
		}
		url := "https://www.googleapis.com/drive/v3/files/" + t.DriveFileID +
			"?alt=media&supportsAllDrives=true"
		return r.httpRangeProbe(ctx, url,
			map[string]string{"Authorization": "Bearer " + token})
	default:
		return OutcomeUnknown
	}
}

// ProbeVariantsOnce 对应 probe_variants_once：开关关返回 (nil, nil)
// 零副作用；逐目标探活（异常只跳过该目标），整轮一个事务落账。
func (r *Runner) ProbeVariantsOnce(ctx context.Context) (*Result, error) {
	if !r.cfg.Enabled {
		return nil, nil
	}
	targets, err := r.store.BuildTargets(ctx, r.cfg.WindowHours, r.cfg.MaxTargets)
	if err != nil {
		return nil, err
	}
	res := &Result{Targets: len(targets)}
	var applies []TargetOutcome
	for _, t := range targets {
		outcome := func() (o Outcome) {
			defer func() {
				if rec := recover(); rec != nil {
					o = OutcomeRemoteUnavailable
				}
			}()
			return r.fetchOne(ctx, t)
		}()
		res.Probed++
		switch {
		case outcome == OutcomeOK:
			res.OK++
		case outcome == OutcomeUnknown:
			res.Unknown++
		case outcome == OutcomeDeferred:
			res.Deferred++
		case outcome.IsFailure():
			res.Failed++
		}
		r.counters.Inc("probe_" + string(outcome))
		if outcome == OutcomeDeferred {
			continue
		}
		applies = append(applies, TargetOutcome{Key: t.Key, Outcome: outcome})
	}
	if err := r.store.ApplyResults(ctx, applies); err != nil {
		return nil, err
	}
	return res, nil
}

// RunOnce 跑一轮（框架 Oncer）。
func (r *Runner) RunOnce(ctx context.Context) error {
	_, err := r.ProbeVariantsOnce(ctx)
	return err
}

// Run 是探活循环（run_probe_loop）：开关关直接退出；每 IntervalSec
// 一轮，单轮失败不停。
func (r *Runner) Run(ctx context.Context) error {
	if !r.cfg.Enabled {
		r.log.Info("variant availability probe disabled")
		return nil
	}
	for {
		if _, err := r.ProbeVariantsOnce(ctx); err != nil {
			r.log.Warn("variant probe cycle failed", "error", err)
		}
		t := time.NewTimer(time.Duration(r.cfg.IntervalSec * float64(time.Second)))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}
