package probe

import (
	"strings"
	"sync"
	"time"
)

// MountBreaker 是 probe_worker.MountBreaker 的逐项移植：每个挂载
// （mount_key）一个熔断器，连续 N 次超时后打开，冷却时长每次翻倍
// 封顶；record_ok 清零连续失败并复位冷却（但不提前关闭已打开的
// 熔断——与 Python 一致，open_until 不动）。
type MountBreaker struct {
	threshold int
	base      float64 // 秒
	maxCool   float64 // 秒

	mu    sync.Mutex
	state map[string]*breakerState
}

type breakerState struct {
	fails     int
	openUntil float64 // unix 秒（float，与 Python time.time() 同口径）
	cooldown  float64
	trips     int
}

// NewMountBreaker 按配置建熔断器（threshold<=0 用配置默认 3 的
// 语义已在 Config 层处理，这里原样使用传入值）。
func NewMountBreaker(threshold int, cooldownSec, maxCooldownSec float64) *MountBreaker {
	if threshold <= 0 {
		threshold = 3
	}
	if cooldownSec <= 0 {
		cooldownSec = 300
	}
	if maxCooldownSec <= 0 {
		maxCooldownSec = 3600
	}
	return &MountBreaker{
		threshold: threshold,
		base:      cooldownSec,
		maxCool:   maxCooldownSec,
		state:     make(map[string]*breakerState),
	}
}

func (b *MountBreaker) get(key string) *breakerState {
	st, ok := b.state[key]
	if !ok {
		st = &breakerState{cooldown: b.base}
		b.state[key] = st
	}
	return st
}

// Allow 判该挂载当前是否允许探测（未打开或冷却已过）。
func (b *MountBreaker) Allow(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.state[key]
	return !ok || float64(time.Now().UnixNano())/1e9 >= st.openUntil
}

// OpenUntil 返回熔断打开到的 unix 秒（未打开为 0）。
func (b *MountBreaker) OpenUntil(key string) float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st, ok := b.state[key]; ok {
		return st.openUntil
	}
	return 0
}

// RecordTimeout 记一次超时；返回本次是否触发熔断打开。
func (b *MountBreaker) RecordTimeout(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := float64(time.Now().UnixNano()) / 1e9
	st := b.get(key)
	st.fails++
	if st.fails >= b.threshold && now >= st.openUntil {
		st.openUntil = now + st.cooldown
		st.trips++
		st.cooldown = min(b.maxCool, st.cooldown*2)
		return true
	}
	return false
}

// RecordRateLimit 记一次远端限流（HTTP 429）：该挂载立即进入
// 冷却（复用熔断的冷却参数：时长取当前 cooldown、每次翻倍封顶
// maxCool），冷却期内认领排除该挂载，不再连环打限流端点。
// 与超时熔断不同，429 是端点明示限流，不等连续失败达阈值；
// 也不清零/累加超时失败计数（快照的 consecutive_timeouts 口径
// 不变）。已在冷却中时不延长、不重复计 trips（同 RecordTimeout
// 口径）。返回本次是否触发冷却打开。
func (b *MountBreaker) RecordRateLimit(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := float64(time.Now().UnixNano()) / 1e9
	st := b.get(key)
	if now < st.openUntil {
		return false
	}
	st.openUntil = now + st.cooldown
	st.trips++
	st.cooldown = min(b.maxCool, st.cooldown*2)
	return true
}

// RecordOK 记一次端点有回应：清零连续失败并复位冷却时长。
func (b *MountBreaker) RecordOK(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st, ok := b.state[key]; ok {
		st.fails = 0
		st.cooldown = b.base
	}
}

// OpenKeys 返回当前熔断打开中的挂载键（认领排除用）。
func (b *MountBreaker) OpenKeys() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := float64(time.Now().UnixNano()) / 1e9
	var out []string
	for k, st := range b.state {
		if st.openUntil > now {
			out = append(out, k)
		}
	}
	return out
}

// BreakerSnapshot 是 runtime_status 里的熔断快照一项。
type BreakerSnapshot struct {
	ConsecutiveTimeouts int `json:"consecutive_timeouts"`
	Trips               int `json:"trips"`
	OpenForSec          int `json:"open_for_sec"`
}

// Snapshot 返回有失败记录或正打开的挂载快照（口径同 Python）。
func (b *MountBreaker) Snapshot() map[string]BreakerSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := float64(time.Now().UnixNano()) / 1e9
	out := make(map[string]BreakerSnapshot)
	for k, st := range b.state {
		if st.fails != 0 || st.openUntil > now {
			open := int(st.openUntil - now)
			if open < 0 {
				open = 0
			}
			out[k] = BreakerSnapshot{ConsecutiveTimeouts: st.fails, Trips: st.trips, OpenForSec: open}
		}
	}
	return out
}

// MountKey 计算条目所属的挂载键（并发/熔断单位），逐字对齐
// probe_worker.mount_key。
func MountKey(filePath string) string {
	fp := strings.TrimSpace(filePath)
	if strings.HasPrefix(fp, "mount://") {
		mid := fp[len("mount://"):]
		if i := strings.IndexByte(mid, '/'); i >= 0 {
			mid = mid[:i]
		}
		return "mount://" + mid + "/"
	}
	if strings.HasPrefix(fp, "http://") || strings.HasPrefix(fp, "https://") {
		scheme, rest, _ := strings.Cut(fp, "://")
		host := rest
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			host = rest[:i]
		}
		return scheme + "://" + host + "/"
	}
	var parts []string
	for _, p := range strings.Split(fp, "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	switch {
	case len(parts) >= 3:
		return "/" + parts[0] + "/" + parts[1] + "/"
	case len(parts) >= 1:
		return "/" + parts[0] + "/"
	default:
		return "/"
	}
}
