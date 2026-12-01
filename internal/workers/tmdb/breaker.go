package tmdb

import (
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// randInt63n 是 math/rand/v2 的小包装（limiter.go 的抖动用）。
func randInt63n(n int64) int64 { return rand.Int64N(n) }

// shared 是进程级熔断注册表单例（复刻 Python metasources/breaker.py
// 的模块级 _states：同一进程内 TMDB 与豆瓣共用一份状态）。
var shared = newBreaker()

// SharedAllow / SharedRecordSuccess / SharedRecordFailure /
// SharedReleaseProbe 是单例的导出入口，供 douban 包共用。
func SharedAllow(provider string) bool    { return shared.allow(provider) }
func SharedRecordSuccess(provider string) { shared.recordSuccess(provider) }
func SharedRecordFailure(provider string, status int, errMsg string) {
	shared.recordFailure(provider, status, errMsg)
}
func SharedReleaseProbe(provider string) { shared.releaseProbe(provider) }

// breaker 是多源熔断注册表的 Go 移植（backend/emby_server/
// metasources/breaker.py，全源共用一套；本包只用 "tmdb"/"douban" 两个源）：
//   - 连续失败到阈值（默认 3）开断；403/429 一次即开断；
//   - 半开只放一个探测（名额占用超 120s 可回收）；
//   - 成功清零关断；总开关关时只记账不开断；状态进程内。
type breaker struct {
	mu           sync.Mutex
	states       map[string]*providerState
	enabled      bool
	threshold    int
	cooldown     time.Duration
	fastCooldown time.Duration
}

type providerState struct {
	failures      int
	openUntil     time.Time
	probeInFlight bool
	probeSince    time.Time
	trips         int
	lastError     string
}

const probeStaleSec = 120 * time.Second

func newBreaker() *breaker {
	return &breaker{states: map[string]*providerState{}}
}

// refresh 复刻 Python 的「配置全部 env、动态读」：每次判定前重读。
// reset 清空全部熔断状态（测试用：单例在测试间共享，
// 每个 newTestClient 都先复位，避免 429/401 测试打跳闸后污染后者）。
func (b *breaker) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.states = map[string]*providerState{}
}

func (b *breaker) refresh() {
	b.enabled = envFlag(os.Getenv("PROVIDER_BREAKER_ENABLED"), true)
	b.threshold = envIntRaw(os.Getenv("PROVIDER_BREAKER_THRESHOLD"), 3, 1, 100)
	b.cooldown = time.Duration(envFloatRaw(os.Getenv("PROVIDER_BREAKER_COOLDOWN_SEC"), 60, 0) * float64(time.Second))
	b.fastCooldown = time.Duration(envFloatRaw(os.Getenv("PROVIDER_BREAKER_FAST_SEC"), 60, 0) * float64(time.Second))
}

func envIntRaw(raw string, def, lo, hi int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if v < lo {
		v = lo
	}
	if hi > 0 && v > hi {
		v = hi
	}
	return v
}

func envFloatRaw(raw string, def, lo float64) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	if v < lo {
		return lo
	}
	return v
}

func (b *breaker) stateFor(provider string) *providerState {
	s, ok := b.states[provider]
	if !ok {
		s = &providerState{}
		b.states[provider] = s
	}
	return s
}

// allow 判断这个源现在还能不能打：关断→true；开断未到期→false；
// 开断到期→半开，第一个调用方拿探测名额（true），其余 false。
func (b *breaker) allow(provider string) bool {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refresh()
	if !b.enabled {
		return true
	}
	s, ok := b.states[provider]
	if !ok || s.openUntil.IsZero() {
		return true
	}
	if s.openUntil.After(now) {
		return false
	}
	if s.probeInFlight {
		if now.Sub(s.probeSince) <= probeStaleSec {
			return false
		}
		// 名额被占超时 = 上一个探测多半死在半路：偷走名额自愈。
		s.probeSince = now
		return true
	}
	s.probeInFlight = true
	s.probeSince = now
	return true
}

// releaseProbe 归还半开探针名额（领了名额但请求最终没发出去）。
func (b *breaker) releaseProbe(provider string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if s, ok := b.states[provider]; ok {
		s.probeInFlight = false
		s.probeSince = time.Time{}
	}
}

// recordSuccess 一次成功：清零并关断。
func (b *breaker) recordSuccess(provider string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.states[provider]
	if !ok {
		return
	}
	s.failures = 0
	s.openUntil = time.Time{}
	s.probeInFlight = false
	s.probeSince = time.Time{}
	s.lastError = ""
}

// recordFailure 一次失败：403/429 立即开断；其余累计到阈值开断；
// 半开探测失败直接再开断。总开关关时只记账不开断。
func (b *breaker) recordFailure(provider string, status int, errMsg string) {
	fast := status == 403 || status == 429
	reason := errMsg
	if reason == "" && status != 0 {
		reason = "HTTP " + itoa(status)
	}
	if reason == "" {
		reason = "请求失败"
	}
	if len(reason) > 200 {
		reason = reason[:200]
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refresh()
	s := b.stateFor(provider)
	s.failures++
	s.lastError = reason
	if !b.enabled {
		return
	}
	var trip *time.Duration
	if s.probeInFlight {
		s.probeInFlight = false
		s.probeSince = time.Time{}
		if fast {
			d := b.fastCooldown
			trip = &d
		} else {
			d := b.cooldown
			trip = &d
		}
	} else if fast {
		d := b.fastCooldown
		trip = &d
	} else if s.failures >= b.threshold {
		d := b.cooldown
		trip = &d
	}
	if trip != nil {
		s.openUntil = time.Now().Add(*trip)
		s.trips++
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// BreakerRow 熔断状态一行（breaker.status 的管理面导出，S5a 多源视图用）。
type BreakerRow struct {
	State            string
	Failures         int
	OpenRemainingSec int
	Trips            int
	LastError        string
}

// SharedStatus 逐源熔断状态（没喂过数的源不出现），对齐 Python
// metasources/breaker.status。
func SharedStatus() map[string]BreakerRow {
	shared.mu.Lock()
	defer shared.mu.Unlock()
	now := time.Now()
	rows := map[string]BreakerRow{}
	for provider, st := range shared.states {
		phase := "closed"
		remaining := 0
		if st.openUntil.After(now) {
			phase = "open"
			remaining = int(math.RoundToEven(st.openUntil.Sub(now).Seconds()))
		} else if !st.openUntil.IsZero() {
			phase = "half_open"
		}
		rows[provider] = BreakerRow{
			State:            phase,
			Failures:         st.failures,
			OpenRemainingSec: remaining,
			Trips:            st.trips,
			LastError:        st.lastError,
		}
	}
	return rows
}
