package driveauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/tokenbucket"
)

// ------------------------------------------------------------- 错误类型

// PermissionError 对应 drive_changes.PermissionError（401，不重试）。
type PermissionError struct{ Msg string }

func (e *PermissionError) Error() string { return e.Msg }

// NotFoundError 对应 drive_changes.DriveNotFoundError（404）。
type NotFoundError struct {
	Msg     string
	DriveID string
}

func (e *NotFoundError) Error() string { return e.Msg }

// PageTokenExpiredError 对应 drive_changes.PageTokenExpiredError（410）。
type PageTokenExpiredError struct{ Msg string }

func (e *PageTokenExpiredError) Error() string { return e.Msg }

// StatusError 是重试耗尽或不可重试的 HTTP 失败（对应 Python 的
// httpx.HTTPStatusError / 最终 resp 抛出）。
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("driveauth: HTTP %d", e.Status)
}

// quotaErrorReasons 是 _api_get 的限流类 403 reason 集
// （drive_changes._QUOTA_ERROR_REASONS）。
var quotaErrorReasons = map[string]bool{
	"rateLimitExceeded":     true,
	"userRateLimitExceeded": true,
	"quotaExceeded":         true,
	"dailyLimitExceeded":    true,
	"downloadQuotaExceeded": true,
}

// permissionErrorReasons 是明确的非配额权限拒绝 reason 集
// （drive_changes._PERMISSION_ERROR_REASONS）。
var permissionErrorReasons = map[string]bool{
	"insufficientFilePermissions":       true,
	"fileNotDownloadable":               true,
	"teamDriveFileLimitExceeded":        true,
	"sharingRateLimitExceeded":          true,
	"appNotAuthorizedToFile":            true,
	"insufficientParentPermissions":     true,
	"fileWriterTeamDriveMoveInDisabled": true,
	"domainPolicy":                      true,
	"invalidSharingRequest":             true,
	"notFound":                          true,
	"forbidden":                         true,
}

// unknown403MaxRetries 对应 drive_changes.UNKNOWN_403_MAX_RETRIES。
const unknown403MaxRetries = 2

// ------------------------------------------------------------- API 限流

// apiQPSDefault 对应 drive_changes 的 ApiRateLimiter 默认 QPS（8）。
const apiQPSDefault = 8.0

// apiLimiter 是 Drive API 全局限流（自研 tokenbucket 令牌桶（批 14 剥离 x/time/rate）：桶容量
// = qps、持续速率 qps/s——与 Python ApiRateLimiter 的语义同构；
// Python acquire 的等待抖动不复刻，见规格 D-S0-3）。
type apiLimiter struct {
	mu      sync.Mutex
	lim     *tokenbucket.Limiter
	qps     float64
	total   int64
	timeout int64
}

func newAPILimiter(qps float64) *apiLimiter {
	qps = clampQPS(qps)
	return &apiLimiter{lim: tokenbucket.New(qps, int(qps)), qps: qps}
}

// clampQPS 对应 ApiRateLimiter 的 [1, 20] 钳（非法值回默认 8）。
func clampQPS(qps float64) float64 {
	if math.IsNaN(qps) || qps <= 0 {
		return apiQPSDefault
	}
	if qps < 1 {
		return 1
	}
	if qps > 20 {
		return 20
	}
	return qps
}

// SetQPS 对应 set_qps：速率变化时重建桶（Python 重建并重置桶满）。
func (l *apiLimiter) SetQPS(qps float64) {
	qps = clampQPS(qps)
	l.mu.Lock()
	defer l.mu.Unlock()
	if qps != l.qps {
		l.qps = qps
		l.lim = tokenbucket.New(qps, int(qps))
	}
}

// QPS 返回当前限流速率。
func (l *apiLimiter) QPS() float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.qps
}

// acquire 对应 ApiRateLimiter.acquire：阻塞取令牌（ctx 取消即返回）。
func (l *apiLimiter) acquire(ctx context.Context) error {
	l.mu.Lock()
	lim := l.lim
	l.total++
	l.mu.Unlock()
	return lim.Wait(ctx)
}

// TryAcquire 对应 ApiRateLimiter.try_acquire：非阻塞取令牌。
func (l *apiLimiter) TryAcquire() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	ok := l.lim.Allow()
	if ok {
		l.total++
	}
	return ok
}

// LimiterStats 对应 ApiRateLimiter.stats 的可观测子集。
func (p *Pool) LimiterStats() map[string]any {
	l := p.limiter
	l.mu.Lock()
	defer l.mu.Unlock()
	return map[string]any{
		"qps":        l.qps,
		"total":      l.total,
		"timeout":    l.timeout,
		"queue_size": 0,
	}
}

// SetQPSProvider 接线 refresh_api_qps 的配置来源（生产 =
// SystemConfig 的 drive_api_qps 键）；APIGet 入口按 30 秒节流刷新。
func (p *Pool) SetQPSProvider(fn func() (float64, bool)) {
	p.qpsMu.Lock()
	defer p.qpsMu.Unlock()
	p.qpsProvider = fn
}

// refreshAPIQPS 对应 drive_changes.refresh_api_qps：节流 30 秒读一次
// 配置并更新限流器；无 provider 时不动（默认 8）。
func (p *Pool) refreshAPIQPS() {
	p.qpsMu.Lock()
	fn := p.qpsProvider
	checked := p.qpsCheckedAt
	p.qpsMu.Unlock()
	if fn == nil {
		return
	}
	now := p.cfg.Now()
	if !checked.IsZero() && now.Sub(checked) < 30*time.Second {
		return
	}
	p.qpsMu.Lock()
	p.qpsCheckedAt = now
	p.qpsMu.Unlock()
	if qps, ok := fn(); ok {
		p.limiter.SetQPS(qps)
	}
}

// ------------------------------------------------------------- 退避口径

// retrySleepSec 对应 drive_changes._retry_sleep_sec：
//   - 普通瞬时故障：min(60, 2·2^attempt)·U(0.8, 1.2)
//   - 限流：带 Retry-After → min(300, max(1, ra))·U(0.8, 1.2)；
//     无 → min(60, 4·2^attempt)·U(0.8, 1.2)
func (p *Pool) retrySleepSec(attempt int, rateLimited bool, retryAfter string) time.Duration {
	var base float64
	if rateLimited {
		if ra := strings.TrimSpace(retryAfter); ra != "" {
			if v, err := strconv.ParseFloat(ra, 64); err == nil && v > 0 {
				base = math.Min(300, math.Max(1, v))
			}
		}
		if base == 0 {
			base = math.Min(60, 4*math.Pow(2, float64(attempt)))
		}
	} else {
		base = math.Min(60, 2*math.Pow(2, float64(attempt)))
	}
	secs := base * (0.8 + p.cfg.RandFloat()*0.4)
	return time.Duration(secs * float64(time.Second))
}

// extractErrorReason 对应 drive_changes._extract_error_reason：解析
// Google API 错误体的 errors[0].reason；非 JSON/缺字段回 ""。
func extractErrorReason(body []byte) string {
	var payload struct {
		Error struct {
			Errors []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	if len(payload.Error.Errors) == 0 {
		return ""
	}
	return payload.Error.Errors[0].Reason
}

// ------------------------------------------------------------- API 读口

// maxAPIRetries 对应 _api_get 的 range(6) 尝试上限（首次 + 5 次重试）。
const maxAPIRetries = 5

// APIGet 对应 drive_changes._api_get：带 Authorization 的 Drive API
// GET。口径（与 Python 逐项对齐）：
//   - 入口先刷新全局 QPS 并走全局限流；单请求超时 60s；
//   - 401→PermissionError 不重试；404→NotFoundError（DriveID 取
//     params 的 driveId）；410→PageTokenExpiredError；
//   - 429/5xx/403 进重试：429 与配额 reason 的 403 走限流退避、
//     5xx 走普通退避，最多重试 5 次；
//   - 403 明确权限 reason 直接抛 StatusError 不重试；403 body
//     不可解析（reason 为空）限流退避、最多额外重试 2 次；
//   - 网络层瞬时异常（超时/连接/协议/读错）按 5xx 同款普通退避；
//   - 成功回 JSON 解码体；返回的 retries 是本调用实际重试次数
//     （Python 是线程本地计数，Go 收敛为返回值，规格 D-S0-4）。
//
// 已知差异：Python 在 403/429 时顺手写 drive_error_events 观测行；
// 本包只记日志不写库（观测落点由消费方决定，规格 D-S0-5）。
func (p *Pool) APIGet(ctx context.Context, token, rawURL string, params map[string]string) (map[string]any, int, error) {
	p.refreshAPIQPS()
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, 0, err
	}
	q := u.Query()
	for k, v := range params {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()

	client := &http.Client{Timeout: 60 * time.Second}
	retries := 0
	unknown403Retries := 0
	var lastErr error
	for attempt := 0; attempt <= maxAPIRetries; attempt++ {
		if err := p.limiter.acquire(ctx); err != nil {
			return nil, retries, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, retries, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			if attempt < maxAPIRetries {
				retries++
				if serr := p.sleepCtx(ctx, p.retrySleepSec(attempt, false, "")); serr != nil {
					return nil, retries, serr
				}
				continue
			}
			return nil, retries, err
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if rerr != nil {
			lastErr = rerr
			if attempt < maxAPIRetries {
				retries++
				if serr := p.sleepCtx(ctx, p.retrySleepSec(attempt, false, "")); serr != nil {
					return nil, retries, serr
				}
				continue
			}
			return nil, retries, rerr
		}
		status := resp.StatusCode
		switch {
		case status >= 200 && status < 300:
			var data map[string]any
			if jerr := json.Unmarshal(body, &data); jerr != nil {
				return nil, retries, jerr
			}
			return data, retries, nil
		case status == 401:
			return nil, retries, &PermissionError{Msg: "drive API permission denied (401)"}
		case status == 404:
			return nil, retries, &NotFoundError{
				Msg:     fmt.Sprintf("drive not found: %s", rawURL),
				DriveID: params["driveId"],
			}
		case status == 410:
			return nil, retries, &PageTokenExpiredError{Msg: "drive page token expired (410)"}
		}
		// 403 细分（_api_get 的三分支＋兜底通用重试）：
		//   - reason 在配额集 → 限流退避重试；
		//   - reason 在明确权限集 → 直接抛 StatusError 不重试；
		//   - reason 为空（body 不可解析）→ 限流退避、最多额外重试
		//     UNKNOWN_403_MAX_RETRIES 次；
		//   - 其余 reason → 落通用重试（普通退避）。
		reason := ""
		if status == 403 {
			reason = extractErrorReason(body)
			if reason != "" && permissionErrorReasons[reason] && !quotaErrorReasons[reason] {
				return nil, retries, &StatusError{Status: status, Body: string(body)}
			}
			if reason == "" && unknown403Retries >= unknown403MaxRetries {
				return nil, retries, &StatusError{Status: status, Body: string(body)}
			}
		}
		retryable := status == 429 || status == 403 ||
			status == 500 || status == 502 || status == 503 || status == 504
		if !retryable {
			return nil, retries, &StatusError{Status: status, Body: string(body)}
		}
		lastErr = &StatusError{Status: status, Body: string(body)}
		if attempt >= maxAPIRetries {
			break
		}
		if status == 403 && reason == "" {
			unknown403Retries++
		}
		retries++
		rateLimited := status == 429 ||
			(status == 403 && (reason == "" || quotaErrorReasons[reason]))
		retryAfter := ""
		if status == 429 || status == 403 {
			retryAfter = resp.Header.Get("Retry-After")
		}
		if serr := p.sleepCtx(ctx, p.retrySleepSec(attempt, rateLimited, retryAfter)); serr != nil {
			return nil, retries, serr
		}
	}
	if lastErr != nil {
		return nil, retries, lastErr
	}
	return nil, retries, errors.New("driveauth: api get failed")
}

// sleepCtx 是可取消的退避睡眠。
func (p *Pool) sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
