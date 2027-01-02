package readapi

import (
	"context"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/errgroup"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// 本文件是第 2 步「强化」小阶段的性能层设施（规格 §20）：并发扇出
// 与进程内短 TTL 缓存。只许加速，不许改变响应语义：
//   - 扇出的任务必须互相独立（各自只写自己的结果槽位/自有 map），
//     汇合顺序与串行版逐字一致；错误口径与串行版同级（调用方只
//     区分成败，fanout 返回第一个非 nil 错误）。
//   - 缓存只收「贵且稳」的数据（库表快照、库条目计数、派生封面、
//     库最早入库时间），陈旧上界 = TTL，逐项裁定见规格 §20.2。
//     用户态数据（收藏/续播/进度/可见范围/令牌）一律不进缓存。

// 缓存 TTL（规格 §20.2 逐项裁定）。
const (
	libsSnapshotTTL = 30 * time.Second // emby_libraries 全表快照
	libCountTTL     = 30 * time.Second // 每库 ChildCount
	libCoverTTL     = 60 * time.Second // 动态/虚拟库派生封面
	libEarliestTTL  = 60 * time.Second // 库内最早 date_added
)

// facetStaleBound 是 facet 封面/logo 缓存的陈旧供数上界
// （SWR，2026-12-17 /Studios 尖峰治本）：新鲜期仍为
// libCoverTTL 60 秒，过期后先供陈旧值、后台单飞刷新，
// 陈旧超过本上界（或从未算过）才同步重建。取 24 小时
// 的依据：/Studios 端点稀有（2026-12-15~17 三晚高峰只
// 出现 1 次），60 秒纯 TTL 下每次真实调用必冷、冷重建
// 同步压在用户请求上实测 2.9 秒；facet 数据只随扫描/
// 刮削变化，陈旧供数一次、刷新数秒后落地的代价远小于
// 秒级尖峰。启动预热（proto.PrewarmFacets）覆盖部署后
// 首调，陈旧窗口只兜长间隔复访。
const facetStaleBound = 24 * time.Hour

// facetRefreshBackoff 是 SWR 后台刷新失败/触发后的退避
// （与 items 去重缓存 SWR 同口径 10 秒），防陈旧命中
// 风暴反复触发重建。
const facetRefreshBackoff = 10 * time.Second

// fanout 并发执行一组互相独立的任务（limit>0 时限并发），返回第
// 一个非 nil 错误。任务收到 errgroup.WithContext 派生的 ctx：任一
// 任务先出错时其余任务的 ctx 即取消，不再白跑完（审计 1a）。
func fanout(ctx context.Context, limit int, tasks ...func(ctx context.Context) error) error {
	g, gctx := errgroup.WithContext(ctx)
	if limit > 0 {
		g.SetLimit(limit)
	}
	for _, t := range tasks {
		g.Go(func() error { return t(gctx) })
	}
	return g.Wait()
}

// parallelFor 对 [0,n) 有界并发执行 fn 并等待全部完成。fn 不返回
// 错误：失败口径由 fn 内部按串行版原样处理（跳过/回退）。
func parallelFor(n, limit int, fn func(i int)) {
	if n <= 0 {
		return
	}
	if limit <= 0 || limit > n {
		limit = n
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		i := i
		safego.Go(nil, "readapi-parallel-for", func() {
			defer wg.Done()
			defer func() { <-sem }()
			fn(i)
		})
	}
	wg.Wait()
}

// ttlValue 是单值短 TTL 缓存。过期时持锁回源（同一时刻只放一个
// 加载者，防击穿）；加载失败不更新快照、错误原样返回，与无缓存
// 时的失败口径一致。
type ttlValue[T any] struct {
	mu  sync.Mutex
	val T
	at  time.Time
	ttl time.Duration
	has bool
}

func newTTLValue[T any](ttl time.Duration) *ttlValue[T] {
	return &ttlValue[T]{ttl: ttl}
}

func (c *ttlValue[T]) get(load func() (T, error)) (T, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.has && time.Since(c.at) < c.ttl {
		return c.val, nil
	}
	v, err := load()
	if err != nil {
		var zero T
		return zero, err
	}
	c.val, c.at, c.has = v, time.Now(), true
	return v, nil
}

// ttlMap 是按 key 的短 TTL 缓存（每 key 独立过期）。同 key 并发回
// 源可接受（回源均为幂等只读查询），不做加载互斥。
type ttlMap[K comparable, V any] struct {
	mu  sync.Mutex
	m   map[K]ttlEntry[V]
	ttl time.Duration
}

type ttlEntry[V any] struct {
	val V
	at  time.Time
}

func newTTLMap[K comparable, V any](ttl time.Duration) *ttlMap[K, V] {
	return &ttlMap[K, V]{m: map[K]ttlEntry[V]{}, ttl: ttl}
}

// peek 只读未过期快照，不回源。
func (c *ttlMap[K, V]) peek(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.m[key]; ok && time.Since(e.at) < c.ttl {
		return e.val, true
	}
	var zero V
	return zero, false
}

// peekStale 只读快照并报告新鲜度（SWR 供数判定）：
// age < ttl 为 fresh；ttl <= age < ttl+maxStale 为陈旧
// 可供（fresh=false、ok=true）；无条目或陈旧超界
// ok=false（调用方同步重建）。不回源、不刷新时间戳。
func (c *ttlMap[K, V]) peekStale(key K, maxStale time.Duration) (v V, fresh bool, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, present := c.m[key]
	if !present {
		return v, false, false
	}
	age := time.Since(e.at)
	if age < c.ttl {
		return e.val, true, true
	}
	if age < c.ttl+maxStale {
		return e.val, false, true
	}
	return v, false, false
}

// refreshGate 是 SWR 后台刷新的单飞 + 退避闸门：同一 key
// 同时只许一份刷新在飞，触发后 facetRefreshBackoff 内
// 不重复触发（刷新失败保留陈旧值、靠退避防打爆重算，
// 与 items 去重缓存 SWR 同口径）。零值可用。
type refreshGate struct {
	mu       sync.Mutex
	inflight map[string]bool
	lastTry  map[string]time.Time
}

// tryStart 尝试占用 key 的刷新位：占用成功返回 true，
// 调用方必须在刷新结束后调 done 释放。
func (g *refreshGate) tryStart(key string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inflight == nil {
		g.inflight = map[string]bool{}
		g.lastTry = map[string]time.Time{}
	}
	if g.inflight[key] || time.Since(g.lastTry[key]) < facetRefreshBackoff {
		return false
	}
	g.inflight[key] = true
	g.lastTry[key] = time.Now()
	return true
}

func (g *refreshGate) done(key string) {
	g.mu.Lock()
	delete(g.inflight, key)
	g.mu.Unlock()
}

// set 写入/刷新一个 key 的快照。
func (c *ttlMap[K, V]) set(key K, v V) {
	c.mu.Lock()
	c.m[key] = ttlEntry[V]{val: v, at: time.Now()}
	c.mu.Unlock()
}

// get 命中未过期快照直接返回，否则 load 回源并刷新；load 失败不
// 更新快照、错误原样返回。
func (c *ttlMap[K, V]) get(key K, load func() (V, error)) (V, error) {
	if v, ok := c.peek(key); ok {
		return v, nil
	}
	v, err := load()
	if err != nil {
		var zero V
		return zero, err
	}
	c.set(key, v)
	return v, nil
}

// TTLMap 是 ttlMap 的导出薄封装，供其他包（如 internal/proto 的
// /Persons 分组总数缓存）复用同一轻量短 TTL 缓存实现。
type TTLMap[K comparable, V any] struct {
	m *ttlMap[K, V]
}

// NewTTLMap 构造一个按 key 独立过期的短 TTL 缓存。
func NewTTLMap[K comparable, V any](ttl time.Duration) *TTLMap[K, V] {
	return &TTLMap[K, V]{m: newTTLMap[K, V](ttl)}
}

// Get 命中未过期快照直接返回，否则回源并刷新；回源失败不写缓存、
// 错误原样返回。
func (c *TTLMap[K, V]) Get(key K, load func() (V, error)) (V, error) {
	return c.m.get(key, load)
}
