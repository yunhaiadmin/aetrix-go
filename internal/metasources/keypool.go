package metasources

import (
	"context"
	"math"
	"sync"
	"time"
)

// 多源密钥池：复刻 metasources/keypool.py（与 TMDB 同一套语义，按源
// 各管各的）。轮转起点、逐把冷却、全冷却仍发、冷却只存进程内。

const (
	DefaultCooldownSec        = 900.0   // 15 分钟
	DefaultInvalidCooldownSec = 21600.0 // 6 小时
)

type coolEntry struct {
	until  time.Time
	reason string
	hits   int
}

// KeyPool 一个源的密钥池：轮换 + 逐把冷却（并发安全）。
type KeyPool struct {
	SourceID string

	mu          sync.Mutex
	keys        []string
	index       int
	cooldown    map[string]*coolEntry
	cooldownSec float64
	invalidSec  float64
	nowFn       func() time.Time
}

func NewKeyPool(sourceID string, keys []string) *KeyPool {
	return NewKeyPoolWithCooldown(sourceID, keys, DefaultCooldownSec, DefaultInvalidCooldownSec)
}

func NewKeyPoolWithCooldown(sourceID string, keys []string, cooldownSec, invalidSec float64) *KeyPool {
	if cooldownSec < 1 {
		cooldownSec = 1
	}
	if invalidSec < 1 {
		invalidSec = 1
	}
	cp := make([]string, len(keys))
	copy(cp, keys)
	return &KeyPool{
		SourceID: sourceID, keys: cp, cooldown: map[string]*coolEntry{},
		cooldownSec: cooldownSec, invalidSec: invalidSec, nowFn: time.Now,
	}
}

func (p *KeyPool) now() time.Time { return p.nowFn() }

// Keys 池内密钥副本。
func (p *KeyPool) Keys() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.keys))
	copy(out, p.keys)
	return out
}

// Usable 池内是否有密钥。
func (p *KeyPool) Usable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.keys) > 0
}

// Resize 换掉整池，并丢掉已不在池子里的冷却记录。
func (p *KeyPool) Resize(keys []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	alive := map[string]bool{}
	for _, k := range keys {
		alive[k] = true
	}
	p.keys = append([]string{}, keys...)
	p.index = 0
	for k := range p.cooldown {
		if !alive[k] {
			delete(p.cooldown, k)
		}
	}
}

// Pick 挑一把能用的 key（exclude 是本次调用已经试过的）。
func (p *KeyPool) Pick(exclude map[string]bool, allowCooled bool) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.keys) == 0 {
		return ""
	}
	now := p.now()
	total := len(p.keys)
	for step := 0; step < total; step++ {
		idx := (p.index + step) % total
		key := p.keys[idx]
		if exclude[key] {
			continue
		}
		if e := p.cooldown[key]; e != nil && e.until.After(now) && !allowCooled {
			continue
		}
		p.index = (idx + 1) % total
		return key
	}
	return ""
}

// PickAny 先跳冷却的，全冷却时退而用一把（冷却是优化，不是锁死）。
func (p *KeyPool) PickAny() string {
	if k := p.Pick(nil, false); k != "" {
		return k
	}
	return p.Pick(nil, true)
}

func (p *KeyPool) cool(key, reason string, seconds float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.cooldown[key]
	if e == nil {
		e = &coolEntry{}
		p.cooldown[key] = e
	}
	until := p.now().Add(time.Duration(seconds * float64(time.Second)))
	if until.After(e.until) {
		e.until = until
	}
	e.reason = reason
	e.hits++
}

// NoteThrottled 429：按 Retry-After 冷却这把，返回实际冷却秒数。
func (p *KeyPool) NoteThrottled(key string, retryAfter *float64, capSec float64) float64 {
	wait := 0.0
	if retryAfter != nil && *retryAfter > 0 {
		wait = *retryAfter
	}
	if wait <= 0 {
		wait = p.cooldownSec
	}
	if capSec != 0 {
		maxCap := capSec
		if maxCap < 1 {
			maxCap = 1
		}
		if wait > maxCap {
			wait = maxCap
		}
	}
	p.cool(key, "限流（HTTP 429）", wait)
	return wait
}

// NoteInvalid 401：这把 key 基本废了，冷却更久。
func (p *KeyPool) NoteInvalid(key string) {
	p.cool(key, "无效（HTTP 401）", p.invalidSec)
}

// Clear 清掉全部冷却记录，返回条数。
func (p *KeyPool) Clear() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.cooldown)
	p.cooldown = map[string]*coolEntry{}
	return n
}

// CoolingCount 正在冷却的 key 数。
func (p *KeyPool) CoolingCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	n := 0
	for _, e := range p.cooldown {
		if e.until.After(now) {
			n++
		}
	}
	return n
}

// Mask 掩码：只露后 4 位（与 TMDB 同一口径）。
func Mask(key string) string {
	r := []rune(key)
	if len(r) > 4 {
		return "****" + string(r[len(r)-4:])
	}
	return "****"
}

// ---- 按源取池的进程内登记（pool_for）----

var (
	poolsMu sync.Mutex
	pools   = map[string]*KeyPool{}
)

// PoolFor 按源取密钥池：首次创建、之后复用（keys 变化时 resize）。
func PoolFor(sourceID string, keys []string) *KeyPool {
	poolsMu.Lock()
	defer poolsMu.Unlock()
	pool := pools[sourceID]
	if pool == nil {
		pool = NewKeyPool(sourceID, keys)
		pools[sourceID] = pool
		return pool
	}
	cur := pool.Keys()
	same := len(cur) == len(keys)
	if same {
		for i := range cur {
			if cur[i] != keys[i] {
				same = false
				break
			}
		}
	}
	if !same {
		pool.Resize(keys)
	}
	return pool
}

// ResetAllPools 测试用：丢掉全部池。
func ResetAllPools() {
	poolsMu.Lock()
	defer poolsMu.Unlock()
	pools = map[string]*KeyPool{}
}

// ---- RateGate：每源一个最小请求间隔 ----

// RateGate 与 keypool.RateGate 同语义。注意：引擎 _fetch_one 每次
// 都新建一个 Gate（_last 恒为零值），所以引擎路径上 acquire 从不
// 等待——真实限速在各源自己的请求层（altmeta/tmdb/douban），
// 这里逐字保留该形态，不「顺手优化」成全局单例以免改变行为。
type RateGate struct {
	SourceID    string
	MinInterval float64

	mu   sync.Mutex
	last time.Time
}

func NewRateGate(sourceID string, minInterval float64) *RateGate {
	if minInterval < 0 {
		minInterval = 0
	}
	return &RateGate{SourceID: sourceID, MinInterval: minInterval}
}

// Acquire 等到与上一次调用至少间隔 MinInterval。
func (g *RateGate) Acquire(ctx context.Context) {
	if g.MinInterval <= 0 {
		return
	}
	g.mu.Lock()
	now := time.Now()
	wait := g.MinInterval - now.Sub(g.last).Seconds()
	if !g.last.IsZero() && wait > 0 {
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(wait * float64(time.Second))):
		}
		g.mu.Lock()
		now = time.Now()
	}
	g.last = now
	g.mu.Unlock()
}

// KeyStatusRow 逐把状态（keypool.status 的管理面导出，S5a 多源视图用）。
type KeyStatusRow struct {
	Index             int
	Masked            string
	Cooling           bool
	CooldownRemaining int
	Reason            string
	Hits              int
}

// Status 逐把状态（只给掩码），对齐 Python KeyPool.status。
func (p *KeyPool) Status() []KeyStatusRow {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	rows := make([]KeyStatusRow, 0, len(p.keys))
	for i, key := range p.keys {
		var e *coolEntry
		if p.cooldown != nil {
			e = p.cooldown[key]
		}
		remaining := 0.0
		reason := ""
		hits := 0
		if e != nil {
			if d := e.until.Sub(now).Seconds(); d > 0 {
				remaining = d
			}
			reason = e.reason
			hits = e.hits
		}
		rows = append(rows, KeyStatusRow{
			Index:             i + 1,
			Masked:            Mask(key),
			Cooling:           remaining > 0,
			CooldownRemaining: int(math.RoundToEven(remaining)),
			Reason:            reason,
			Hits:              hits,
		})
	}
	return rows
}
