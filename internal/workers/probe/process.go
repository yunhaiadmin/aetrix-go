package probe

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// formatG 对齐 Python 的 f"{x:g}" 格式化（20.0 → "20"）。
func formatG(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// needsProbeItem 对应 probe_worker.needs_probe_item（处理前复核的
// 条目字段部分）。
func (r *Runner) needsProbeItem(item *ItemRow) bool {
	if !r.cfg.ItemTypes[item.ItemType] {
		return false
	}
	if strings.TrimSpace(item.FilePath) == "" {
		return false
	}
	// 合并副本（merged_into_id 非空且未软删）有自己的 file_path，
	// 是 PlaybackInfo 版本组里的独立 MediaSource，仍需探测写回
	// width/height/bitrate 与内部流；只有软删行不在探测形态内。
	if item.DeletedAt != nil {
		return false
	}
	if item.VideoCodec == "" {
		return true
	}
	return item.DurationTicks <= 0 && item.LastProbedAt == nil
}

// streamBackfillCandidate 对应 _stream_backfill_candidate。
// 与 ClaimRows 第二分支同口径：从未探过（last_probed_at 为空）且
// 无内部流同样是补流候选，否则认领后 needsProbeItem 与本判定双假、
// 被 FinishSkipFilled 直接标 done，认领了也不探（2026-12-12
// step90 续单）。已探过的仍受 startedAt 新鲜度门约束。
func (r *Runner) streamBackfillCandidate(ctx context.Context, item *ItemRow) bool {
	if !r.cfg.ItemTypes[item.ItemType] {
		return false
	}
	if strings.TrimSpace(item.FilePath) == "" || item.VideoCodec == "" {
		return false
	}
	if item.LastProbedAt != nil && !item.LastProbedAt.Before(r.startedAt) {
		return false
	}
	has, err := r.store.HasInternalStreams(ctx, item.ID)
	if err != nil {
		return false
	}
	return !has
}

// finish 是 _finish 的分发：把结局落库并返回 process 的结果标签。
// kind 仅 long_retry 用（quota/ratelimit/server/auth/timeout）。
func (r *Runner) finish(ctx context.Context, id int64, outcome, reason string, info *ProbeInfo, kind string) string {
	switch outcome {
	case "ok":
		if err := r.store.ApplyWriteBack(ctx, id, info); err != nil {
			r.setError(fmt.Sprintf("写回失败 item=%d: %v", id, err))
			r.log.Warn("probe write back failed", "item", id, "error", err)
			return "retry"
		}
		// 落盘持久化（serialize）：失败只记日志（Python 同口径）。
		if item, err := r.store.LoadItem(ctx, id); err == nil && item != nil {
			if err := r.persist.Serialize(ctx, item); err != nil {
				r.log.Debug("mediainfo serialize failed", "item", id, "error", err)
			}
		}
		return "ok"
	case "failed":
		if err := r.store.FinishFailed(ctx, id, reason); err != nil {
			r.log.Warn("probe mark failed error", "item", id, "error", err)
		}
		return "failed"
	case "quota_retry":
		if err := r.store.FinishLongRetry(ctx, id, reason, "quota"); err != nil {
			r.log.Warn("probe mark long retry error", "item", id, "error", err)
		}
		return "retry"
	case "long_retry":
		if kind == "" {
			kind = "ratelimit"
		}
		if err := r.store.FinishLongRetry(ctx, id, reason, kind); err != nil {
			r.log.Warn("probe mark long retry error", "item", id, "error", err)
		}
		return "retry"
	case "auth_retry":
		status, err := r.store.FinishRetry(ctx, id, reason, false, AuthMaxAttempts)
		if err != nil {
			r.log.Warn("probe mark auth retry error", "item", id, "error", err)
			return "retry"
		}
		if status == "failed" {
			return "failed"
		}
		return "retry"
	case "timeout_retry":
		status, err := r.store.FinishRetry(ctx, id, reason, true, 0)
		if err != nil {
			r.log.Warn("probe mark timeout retry error", "item", id, "error", err)
			return "retry"
		}
		if status == "failed" {
			return "failed"
		}
		return "retry"
	default: // "retry"
		status, err := r.store.FinishRetry(ctx, id, reason, false, 0)
		if err != nil {
			r.log.Warn("probe mark retry error", "item", id, "error", err)
			return "retry"
		}
		if status == "failed" {
			return "failed"
		}
		return "retry"
	}
}

// processItem 处理一条已认领的条目，对应 probe_worker.process_item。
// 返回结果标签：ok / retry / failed / skip / timeout / deferred。
func (r *Runner) processItem(ctx context.Context, id int64, key string) string {
	item, err := r.store.LoadItem(ctx, id)
	if err != nil {
		r.log.Warn("probe load item failed", "item", id, "error", err)
		return "skip"
	}
	if item == nil || item.ProbeStatus != "probing" {
		return "skip"
	}
	if key == "" {
		key = MountKey(item.FilePath)
	}
	// 抢到之后信息可能已被别的路补上。
	if !r.needsProbeItem(item) && !r.streamBackfillCandidate(ctx, item) {
		if err := r.store.FinishSkipFilled(ctx, id); err != nil {
			r.log.Warn("probe skip-filled finish failed", "item", id, "error", err)
		}
		return "skip"
	}
	// 先试 JSON 恢复（本地盘，零探测）。
	if r.cfg.PersistEnabled() {
		if restored, err := r.persist.TryDeserialize(ctx, item); err == nil && restored {
			if has, err := r.store.HasInternalStreams(ctx, id); err == nil && has {
				return "ok"
			}
		} else if err != nil {
			r.log.Debug("mediainfo deserialize failed", "item", id, "error", err)
		}
	}

	// 1) 解析地址（可放弃，硬上限 ResolveTimeoutSec）。
	type resolveOut struct {
		res  *Resolved
		kind string
		err  error
	}
	rout, rerr := callWithTimeout(ctx,
		time.Duration(r.cfg.ResolveTimeoutSec*float64(time.Second)),
		func(cctx context.Context) (resolveOut, error) {
			res, kind, err := r.resolver.ResolveProbeInput(cctx, item)
			return resolveOut{res, kind, err}, nil
		})
	if errors.Is(rerr, ErrCallTimeout) {
		r.breaker.RecordTimeout(key)
		r.counters.Inc("timeouts")
		r.finish(ctx, id, "timeout_retry",
			fmt.Sprintf("解析探测地址超时（>%ss，挂载无响应）", formatG(r.cfg.ResolveTimeoutSec)), nil, "")
		return "timeout"
	}
	if rout.err != nil {
		return r.finish(ctx, id, "retry", "解析探测地址异常: "+rout.err.Error(), nil, "")
	}
	if rout.res == nil {
		switch rout.kind {
		case "deferred":
			// provider 未移植（偏差 D-1）：无损放回，不计失败。
			if _, err := r.store.Release(ctx, []int64{id}, nil); err != nil {
				r.log.Warn("probe release deferred failed", "item", id, "error", err)
			}
			r.counters.Inc("deferred")
			return "deferred"
		case "quota":
			return r.finishLong(ctx, id, "解析探测地址：远端配额耗尽", "quota")
		case "ratelimit":
			r.breaker.RecordRateLimit(key)
			return r.finishLong(ctx, id, "解析探测地址：远端限流（HTTP 429）", "ratelimit")
		case "server":
			return r.finishLong(ctx, id, "解析探测地址：远端服务异常", "server")
		case "auth":
			return r.finish(ctx, id, "auth_retry", "解析探测地址：远端认证失败（HTTP 401）", nil, "")
		}
		return r.finish(ctx, id, "retry", "无法解析探测地址", nil, "")
	}
	resolved := rout.res

	// 2) 探测（所有子进程共享总预算）。
	budget := NewBudget(time.Duration(r.cfg.ItemTimeoutSec * float64(time.Second)))
	probe, perr := callWithTimeout(ctx,
		time.Duration((r.cfg.ItemTimeoutSec+KillGraceSec+3)*float64(time.Second)),
		func(cctx context.Context) (*ProbeInfo, error) {
			return r.cfg.ProbeMetadata(cctx, budget, resolved.Path, resolved.Headers,
				resolved.Size, resolved.Container), nil
		})
	if errors.Is(perr, ErrCallTimeout) {
		r.breaker.RecordTimeout(key)
		r.counters.Inc("timeouts")
		r.finish(ctx, id, "timeout_retry",
			fmt.Sprintf("探测超时（>%ss）", formatG(r.cfg.ItemTimeoutSec)), nil, "")
		return "timeout"
	}
	if perr != nil {
		return r.finish(ctx, id, "retry", "ffprobe 异常: "+perr.Error(), nil, "")
	}
	nTimeouts := budget.TimeoutCount()

	errKind := probe.Err
	httpCode := probe.HTTPCode
	switch {
	case errKind == "login_page":
		r.breaker.RecordOK(key)
		return r.finishLong(ctx, id, "远端返回登录页（需要有效授权）", "auth")
	case errKind == "quota" || httpCode == 403:
		r.breaker.RecordOK(key)
		return r.finish(ctx, id, "quota_retry", "远端配额耗尽（HTTP 403）", nil, "")
	case errKind == "ratelimit" || httpCode == 429:
		r.breaker.RecordRateLimit(key)
		return r.finishLong(ctx, id, "远端限流（HTTP 429），约24h后重试", "ratelimit")
	case errKind == "server_error" || IsTransientHTTP(httpCode):
		r.breaker.RecordOK(key)
		return r.finishLong(ctx, id,
			fmt.Sprintf("远端服务异常（HTTP %d），约24h后重试", httpCode), "server")
	case errKind == "auth" || httpCode == 401:
		r.breaker.RecordOK(key)
		return r.finish(ctx, id, "auth_retry", "远端认证失败（HTTP 401）", nil, "")
	case IsNoRetryHTTP(httpCode):
		r.breaker.RecordOK(key)
		return r.finish(ctx, id, "failed",
			fmt.Sprintf("远端返回 HTTP %d，地址无效", httpCode), nil, "")
	case probe.HasUsefulData():
		r.breaker.RecordOK(key)
		return r.finish(ctx, id, "ok", "", probe, "")
	case nTimeouts > 0:
		r.breaker.RecordTimeout(key)
		r.counters.Inc("timeouts")
		r.finish(ctx, id, "timeout_retry", "ffprobe 超时（挂载或端点无响应）", nil, "")
		return "timeout"
	default:
		r.breaker.RecordOK(key)
		reason := probe.ErrorDetail
		if reason == "" {
			reason = "探测未返回有效媒体信息"
		}
		return r.finish(ctx, id, "retry", reason, nil, "")
	}
}

// finishLong 是带 kind 的 long_retry 收尾（_finish 的 long_retry 分支）。
func (r *Runner) finishLong(ctx context.Context, id int64, reason, kind string) string {
	return r.finish(ctx, id, "long_retry", reason, nil, kind)
}
