package enrich

import (
	"context"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/metasources"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/douban"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// Env 是 enrich 工人的依赖束，对应 Python enrich_worker 的模块级单例
// 集合（tmdb_client / douban client / metasources deps / 配置缓存）。
// 进程内缓存（豆瓣/altmeta 开关 60s、别名索引 300s、等待计次、奇偶
// 已判集、none 空结果缓存、图片冷却、feed 节流、组认领快照）都挂在
// 这里，随 Runner 生命周期存在，与 Python 的模块级全局同口径。
type Env struct {
	Pool     *pgxpool.Pool
	TMDB     *tmdb.Client
	Douban   *douban.Client
	MS       *metasources.Deps
	Sys      *workers.SysConfig
	Tuning   *Tuning
	Log      *slog.Logger
	Counters *workers.Counters

	mu             sync.Mutex
	sysCache       map[string]sysCacheEntry
	doubanCfg      *cfgCache2
	altmetaCfg     *cfgCache3
	alias          *aliasIndex
	parentWaits    map[int64]int
	parityDone     map[[2]int64]bool
	noneEmptyUntil time.Time
	feedLast       time.Time
	claims         *claimState

	// 图片队列（图文解耦）：懒启动，imgMu 保护启动状态与生命周期 ctx。
	imgMu       sync.Mutex
	imgStarted  bool
	imgQ        chan int64
	imgQCtx     context.Context
	imgQCancel  context.CancelFunc
	imgWg       sync.WaitGroup // 已入队未完成的任务数（排队中 + 处理中）
	imgWorkerWg sync.WaitGroup // worker 退出计数

	stageMu     sync.Mutex
	stageStart  time.Time
	stageCounts map[string]int64
}

type sysCacheEntry struct {
	val string
	ok  bool
	at  time.Time
}

type cfgCache2 struct {
	on       bool
	interval float64
	at       time.Time
}

type cfgCache3 struct {
	on       bool
	interval float64
	bgm      float64
	at       time.Time
}

// NewEnv 组装依赖束。msCfg 是 metasources 的配置读取函数
// （config.ConfigFunc 口径：同步、无 ctx）。
func NewEnv(pool *pgxpool.Pool, tmdbClient *tmdb.Client, doubanClient *douban.Client, ms *metasources.Deps, sys *workers.SysConfig, log *slog.Logger) *Env {
	if log == nil {
		log = slog.Default()
	}
	return &Env{
		Pool:        pool,
		TMDB:        tmdbClient,
		Douban:      doubanClient,
		MS:          ms,
		Sys:         sys,
		Tuning:      NewTuning(sys),
		Log:         log,
		Counters:    workers.NewCounters(),
		sysCache:    map[string]sysCacheEntry{},
		parentWaits: map[int64]int{},
		parityDone:  map[[2]int64]bool{},
		stageCounts: map[string]int64{},
	}
}

// sysValue 读 SystemConfig（store.get_value 口径：60s TTL 进程内缓存）。
// 读失败返回 (def, false)——调用方按各自口径决定保守方向（多数开关
// 读不到按关处理，与 Python 的 except 分支一致）。
func (e *Env) sysValue(ctx context.Context, key, def string) (string, bool) {
	e.mu.Lock()
	if ent, hit := e.sysCache[key]; hit && time.Since(ent.at) < 60*time.Second {
		v, ok := ent.val, ent.ok
		e.mu.Unlock()
		return v, ok
	}
	e.mu.Unlock()
	v, err := e.Sys.Get(ctx, key, def)
	ok := err == nil
	if !ok {
		v = def
	}
	e.mu.Lock()
	e.sysCache[key] = sysCacheEntry{val: v, ok: ok, at: time.Now()}
	e.mu.Unlock()
	return v, ok
}

// ConfigFunc 给 altmeta / metasources 用的同步配置读取（关 ctx 版）。
func (e *Env) ConfigFunc() func(key, def string) string {
	return func(key, def string) string {
		v, _ := e.sysValue(context.Background(), key, def)
		return v
	}
}

func truthyFlag(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// BanDowngradeFlagOn 读 enrich_douban_ban_downgrade（缺省开；读不到按关）。
func (e *Env) BanDowngradeFlagOn(ctx context.Context) bool {
	v, ok := e.sysValue(ctx, "enrich_douban_ban_downgrade", "1")
	if !ok {
		return false
	}
	return truthyFlag(v)
}

// BanDowngradeActive 降级是否激活：flag 开 + 豆瓣封禁中。
func (e *Env) BanDowngradeActive(ctx context.Context) bool {
	if !e.BanDowngradeFlagOn(ctx) {
		return false
	}
	if e.Douban == nil {
		return false
	}
	return e.Douban.BanRemaining() > 0
}

// UnifiedFallbackOn 读 enrich_unified_fallback（代码缺省 "1"；读不到按关）。
func (e *Env) UnifiedFallbackOn(ctx context.Context) bool {
	v, ok := e.sysValue(ctx, "enrich_unified_fallback", "1")
	if !ok {
		return false
	}
	return truthyFlag(v)
}

// CachedDoubanCfg 豆瓣开关 (enabled, minIntervalSec)，60s TTL 缓存
// （_cached_douban_cfg）。关时 interval=0。
func (e *Env) CachedDoubanCfg(ctx context.Context) (bool, float64) {
	e.mu.Lock()
	if e.doubanCfg != nil && time.Since(e.doubanCfg.at) < 60*time.Second {
		c := *e.doubanCfg
		e.mu.Unlock()
		return c.on, c.interval
	}
	e.mu.Unlock()
	on := false
	var iv float64
	if e.Douban != nil {
		on = e.Douban.Enabled(ctx)
		if on {
			iv = e.Douban.MinInterval(ctx).Seconds()
		}
	}
	e.mu.Lock()
	e.doubanCfg = &cfgCache2{on: on, interval: iv, at: time.Now()}
	e.mu.Unlock()
	return on, iv
}

// DoubanSwitchOn 豆瓣可选开关（_douban_switch_on，读不到按关）。
func (e *Env) DoubanSwitchOn(ctx context.Context) bool {
	on, _ := e.CachedDoubanCfg(ctx)
	return on
}

// CachedAltmetaCfg altmeta 开关 (enabled, minInterval, bangumiInterval)，
// 60s TTL 缓存（_cached_altmeta_cfg）。实现见 fetch.go 的 altmeta 部分
// 需要 altmeta 包的 ConfigFunc——这里直接经 ConfigFunc 读。
func (e *Env) CachedAltmetaCfg(ctx context.Context) (bool, float64, float64) {
	e.mu.Lock()
	if e.altmetaCfg != nil && time.Since(e.altmetaCfg.at) < 60*time.Second {
		c := *e.altmetaCfg
		e.mu.Unlock()
		return c.on, c.interval, c.bgm
	}
	e.mu.Unlock()
	on, iv, bgm := altmetaCfgVia(e.ConfigFunc())
	e.mu.Lock()
	e.altmetaCfg = &cfgCache3{on: on, interval: iv, bgm: bgm, at: time.Now()}
	e.mu.Unlock()
	return on, iv, bgm
}

// noteStage 阶段计数（progress.note_stage 的进程内等价；janitor 发布
// stage_stats 时消费）。
func (e *Env) noteStage(name string, n int) {
	if n <= 0 {
		return
	}
	e.stageMu.Lock()
	if e.stageStart.IsZero() {
		e.stageStart = time.Now()
	}
	e.stageCounts[name] += int64(n)
	e.stageMu.Unlock()
	if e.Counters != nil {
		e.Counters.Add("stage_"+name, int64(n))
	}
}

// MakeSortName 对应 pinyin_sort.make_sort_name（PINYIN_SORT_ENABLED
// 在 Python 是 import 时读 env 定版，这里同口径进程级读一次）。
var pinyinSortEnabled = func() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("PINYIN_SORT_ENABLED")))
	if v == "" {
		v = "1"
	}
	return v != "0" && v != "false" && v != "no"
}()

func MakeSortName(name string) string {
	return pinyin.MakeSortName(name, pinyinSortEnabled)
}

var strictPunctRe = regexp.MustCompile(`[\s:：·\-—_.,，!！?？~～'"“”‘’()（）\[\]【】]+`)

// StrictHitOK 封禁降级从严匹配（_ban_downgrade_strict_hit_ok）：
// 清洗（去空白与常见标点、转小写）后标题须完全一致或互为前缀；
// 年份双方都有值时必须相等；标题任一为空直接否决。
func StrictHitOK(itemName string, itemYear *int, candTitle string, candYear any) bool {
	got := strictPunctRe.ReplaceAllString(strings.ToLower(candTitle), "")
	want := strictPunctRe.ReplaceAllString(strings.ToLower(itemName), "")
	if got == "" || want == "" {
		return false
	}
	if got != want && !strings.HasPrefix(got, want) && !strings.HasPrefix(want, got) {
		return false
	}
	var cy *int
	switch v := candYear.(type) {
	case int:
		cy = &v
	case int64:
		i := int(v)
		cy = &i
	case float64:
		i := int(v)
		cy = &i
	case string:
		if len(v) >= 4 {
			if n, err := strconv.Atoi(v[:4]); err == nil {
				cy = &n
			}
		}
	}
	if itemYear != nil && cy != nil && *itemYear != *cy {
		return false
	}
	return true
}

// anyPtr 把 int 转 *int（小工具）。
func intPtr(v int) *int { return &v }

// sysVal0 取 sysValue 的值部分（忽略命中标志）。
func sysVal0(e *Env, ctx context.Context, key string) string {
	v, _ := e.sysValue(ctx, key, "0")
	return v
}
