package webauth

import (
	"context"
	"strings"
	"sync"
	"time"
)

// ---- 滑动窗口限流（ratelimit.SlidingWindowLimiter 逐字复刻） ----

// SlidingLimiter 对齐 ratelimit.SlidingWindowLimiter：单调时钟、
// 窗口内记账、超限时 Retry-After 按最老条目算
// int(window - (now - q[0])) + 1（下限 1）；key 数超 5000 时按
// 见过的最大窗口清死桶。不换令牌桶（DV-32）。
type SlidingLimiter struct {
	mu        sync.Mutex
	hits      map[string][]time.Time
	maxWindow float64
}

func NewSlidingLimiter() *SlidingLimiter {
	return &SlidingLimiter{hits: map[string][]time.Time{}}
}

func (l *SlidingLimiter) pruneLocked(key string, now time.Time, windowSeconds float64) []time.Time {
	q := l.hits[key]
	cutoff := now.Add(-time.Duration(windowSeconds * float64(time.Second)))
	i := 0
	for i < len(q) && q[i].Before(cutoff) {
		i++
	}
	return q[i:]
}

func retryAfter(windowSeconds float64, now time.Time, oldest time.Time) int {
	retry := int(windowSeconds-now.Sub(oldest).Seconds()) + 1
	if retry < 1 {
		retry = 1
	}
	return retry
}

// Check 对齐 limiter.check：窗口内计数未满 → 记一笔放行；满 →
// 拒绝并回 Retry-After 秒数。
func (l *SlidingLimiter) Check(key string, maxEvents int, windowSeconds float64) (bool, int) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if windowSeconds > l.maxWindow {
		l.maxWindow = windowSeconds
	}
	q := l.pruneLocked(key, now, windowSeconds)
	if len(q) >= maxEvents {
		l.hits[key] = q
		return false, retryAfter(windowSeconds, now, q[0])
	}
	q = append(q, now)
	l.hits[key] = q
	if len(l.hits) > 5000 {
		l.purgeLocked(now)
	}
	return true, 0
}

// Peek 对齐 limiter.peek：同 Check 的剪枝与判定，不记账。
func (l *SlidingLimiter) Peek(key string, maxEvents int, windowSeconds float64) (bool, int) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if windowSeconds > l.maxWindow {
		l.maxWindow = windowSeconds
	}
	q := l.pruneLocked(key, now, windowSeconds)
	l.hits[key] = q
	if len(q) >= maxEvents {
		return false, retryAfter(windowSeconds, now, q[0])
	}
	return true, 0
}

// Reset 对齐 limiter.reset：删一个 key 的全部记账。
func (l *SlidingLimiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.hits, key)
}

func (l *SlidingLimiter) purgeLocked(now time.Time) {
	span := l.maxWindow
	if span == 0 {
		span = 60
	}
	cutoff := now.Add(-time.Duration(span * float64(time.Second)))
	for k, v := range l.hits {
		if len(v) == 0 || v[len(v)-1].Before(cutoff) {
			delete(l.hits, k)
		}
	}
}

// ---- 失败锁定（ratelimit.LoginLockoutGuard 逐字复刻） ----

// LockoutConfig 对齐 ratelimit.LoginLockoutConfig。
type LockoutConfig struct {
	Enabled    bool
	AccountMax int
	IPMax      int
	WindowSec  int
	LockSec    int
}

// DefaultLockoutConfig 是 login_lockout_config 的缺省组。
func DefaultLockoutConfig() LockoutConfig {
	return LockoutConfig{Enabled: true, AccountMax: 10, IPMax: 30, WindowSec: 900, LockSec: 900}
}

// LoadLockoutConfig 对齐 ratelimit.login_lockout_config：5 键直查
// DB（不走热读缓存）、缺行/非法/读库异常一律回默认；enabled 叠
// 加 env 接管（store.switch_env_value 口径，经 envOverride 注入：
// proto 传 PanelRemovedEnvValue、biz 传同映射实现）。
func LoadLockoutConfig(ctx context.Context, q Querier, envOverride func(key string) (string, bool)) LockoutConfig {
	cfg := DefaultLockoutConfig()
	values := map[string]string{}
	rows, err := q.Query(ctx,
		`SELECT key, value FROM system_configs
		 WHERE key IN ('login_lockout_enabled', 'login_lockout_account_max_failures',
		               'login_lockout_ip_max_failures', 'login_lockout_window_sec',
		               'login_lockout_lock_sec')`)
	if err == nil {
		func() {
			defer rows.Close()
			for rows.Next() {
				var k string
				var v *string
				if err := rows.Scan(&k, &v); err == nil {
					if v != nil {
						values[k] = *v
					} else {
						values[k] = ""
					}
				}
			}
			if rows.Err() != nil {
				values = map[string]string{}
			}
		}()
	}
	parseInt := func(key string, def int) int {
		n, ok := PyIntFromString(values[key])
		if !ok || n < 1 {
			return def
		}
		return int(n)
	}
	cfg.AccountMax = parseInt("login_lockout_account_max_failures", 10)
	cfg.IPMax = parseInt("login_lockout_ip_max_failures", 30)
	cfg.WindowSec = parseInt("login_lockout_window_sec", 900)
	cfg.LockSec = parseInt("login_lockout_lock_sec", 900)
	rawEnabled := strings.ToLower(strings.TrimSpace(values["login_lockout_enabled"]))
	if envOverride != nil {
		if v, ok := envOverride("login_lockout_enabled"); ok {
			rawEnabled = strings.ToLower(strings.TrimSpace(v))
		}
	}
	switch rawEnabled {
	case "false", "0", "no", "off":
		cfg.Enabled = false
	}
	return cfg
}

// LockoutGuard 对齐 ratelimit.LoginLockoutGuard：账号 + IP 双维
// 度失败计数与临时锁定（进程内、单调时钟）；锁定中不累加不续
// 期；成功只清账号维度。
type LockoutGuard struct {
	mu          sync.Mutex
	fails       map[string][]time.Time
	lockedUntil map[string]time.Time
}

func NewLockoutGuard() *LockoutGuard {
	return &LockoutGuard{
		fails:       map[string][]time.Time{},
		lockedUntil: map[string]time.Time{},
	}
}

func lockoutAcctKey(scope, account string) string {
	a := strings.ToLower(strings.TrimSpace(account))
	if a == "" {
		a = "-"
	}
	return scope + ":acct:" + a
}

func lockoutIPKey(scope, ip string) string {
	v := strings.TrimSpace(ip)
	if v == "" {
		v = "unknown"
	}
	return scope + ":ip:" + v
}

// Check 对齐 guard.check：任一维度锁未到期 → (True, 最大剩余秒
// 数 int(until-now)+1)。
func (g *LockoutGuard) Check(scope, account, ip string, cfg LockoutConfig) (bool, int) {
	if !cfg.Enabled {
		return false, 0
	}
	now := time.Now()
	retry := 0
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, key := range []string{lockoutAcctKey(scope, account), lockoutIPKey(scope, ip)} {
		if until, ok := g.lockedUntil[key]; ok {
			if until.After(now) {
				if r := int(until.Sub(now).Seconds()) + 1; r > retry {
					retry = r
				}
			} else {
				delete(g.lockedUntil, key)
			}
		}
	}
	return retry > 0, retry
}

// RecordFailure 对齐 guard.record_failure：已锁维度跳过；剪窗
// 口后追加，达阈值 → 锁定 lock_sec 并清该维队列。
func (g *LockoutGuard) RecordFailure(scope, account, ip string, cfg LockoutConfig) {
	if !cfg.Enabled {
		return
	}
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	dims := []struct {
		key       string
		threshold int
	}{
		{lockoutAcctKey(scope, account), cfg.AccountMax},
		{lockoutIPKey(scope, ip), cfg.IPMax},
	}
	for _, d := range dims {
		if until, ok := g.lockedUntil[d.key]; ok {
			if until.After(now) {
				continue
			}
			delete(g.lockedUntil, d.key)
		}
		q := g.fails[d.key]
		cutoff := now.Add(-time.Duration(float64(cfg.WindowSec) * float64(time.Second)))
		i := 0
		for i < len(q) && q[i].Before(cutoff) {
			i++
		}
		q = append(q[i:], now)
		if len(q) >= d.threshold {
			g.lockedUntil[d.key] = now.Add(time.Duration(float64(cfg.LockSec) * float64(time.Second)))
			q = nil
		}
		g.fails[d.key] = q
	}
	if len(g.fails) > 5000 {
		g.purgeLocked(now, cfg)
	}
}

// RecordSuccess 对齐 guard.record_success：只清账号维度（失败
// 队列 + 锁）。
func (g *LockoutGuard) RecordSuccess(scope, account string) {
	key := lockoutAcctKey(scope, account)
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.fails, key)
	delete(g.lockedUntil, key)
}

func (g *LockoutGuard) purgeLocked(now time.Time, cfg LockoutConfig) {
	cutoff := now.Add(-time.Duration(float64(cfg.WindowSec) * float64(time.Second)))
	for k, v := range g.fails {
		if len(v) == 0 || v[len(v)-1].Before(cutoff) {
			delete(g.fails, k)
		}
	}
	for k, u := range g.lockedUntil {
		if !u.After(now) {
			delete(g.lockedUntil, k)
		}
	}
}
