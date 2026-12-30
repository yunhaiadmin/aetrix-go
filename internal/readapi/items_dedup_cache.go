package readapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// 普通分支去重结果缓存（恢复 Python items_dedup_cache 本体）：
// 迁移时本体丢失，只剩管理端配置（items_dedup_cache_*）、版本
// bump（workers/dedupcache）与 Redis 统计探针（admindash 读
// items:list:stats:*）——计数器全天不动即此因。最贵形态
// （DatePlayed 全库 32.6 万候选）每次重算 1.5–3.5s，缓存
// primaryIDs 全集后重复请求只剩分页回取。
//
// 失效口径：TTL（配置 items_dedup_cache_ttl_seconds，缺省 60、
// 钳 10–3600，与管理端同口径）+ 库版本快照（merge/dynamic
// bump items_dedup_version_lib_<id> 后立即失效）。扫描/刮削
// 写路径不 bump，靠 TTL 兜底——新入库条目最迟 TTL 后出现在
// 列表（Python 原口径即如此，管理端可调/可关）。
// 键 = 候选 SQL 形态（from+orderCols）+ 参数值 + 门控开关，
// 参数含 user/库集/筛选值，形态不同不串。条目数与总 id 数
// 双上限（max_entries 配置 + 800 万 id 硬顶约 64MB），超限
// 淘汰最久未用。并发同键合并重算（coalesced 计数）。

type dedupCacheEntry struct {
	ids        []int64
	expires    time.Time // 新鲜期截止（TTL）
	staleUntil time.Time // 陈旧供数截止（SWR 窗口，见 cachedPrimaryIDs）
	versions   string
	lastUse    time.Time
	refreshAt  time.Time // 上次后台刷新尝试（失败退避用）
}

type dedupCacheCall struct {
	done chan struct{}
	ids  []int64
	err  error
}

type dedupCache struct {
	mu       sync.Mutex
	entries  map[string]*dedupCacheEntry
	inflight map[string]*dedupCacheCall
	totalIDs int
	// 版本快照短缓存：原实现每请求查一次 system_configs
	// LIKE 前缀，命中路径也付这笔往返；2 秒缓存把 merge/
	// dynamic 失效延迟钳在 2 秒内（远小于 TTL 本身）。
	snap   string
	snapAt time.Time
}

func newDedupCache() *dedupCache {
	return &dedupCache{
		entries:  map[string]*dedupCacheEntry{},
		inflight: map[string]*dedupCacheCall{},
	}
}

const dedupCacheMaxTotalIDs = 8_000_000

// dedupCacheConfig 读管理端同口径配置（60s 热读缓存）。
func (s *Server) dedupCacheConfig(ctx context.Context) (enabled bool, ttl time.Duration, maxEntries int) {
	if s.store == nil || s.store.pool == nil {
		return true, 60 * time.Second, 2000
	}
	raw, _ := s.store.GetValueCtx(ctx, "items_dedup_cache_enabled")
	enabled = true
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		enabled = false
	}
	ttlSec := 60
	if raw, _ := s.store.GetValueCtx(ctx, "items_dedup_cache_ttl_seconds"); raw != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
			ttlSec = n
		}
	}
	if ttlSec < 10 {
		ttlSec = 10
	}
	if ttlSec > 3600 {
		ttlSec = 3600
	}
	maxEntries = 2000
	if raw, _ := s.store.GetValueCtx(ctx, "items_dedup_cache_max_entries"); raw != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
			maxEntries = n
		}
	}
	if maxEntries < 100 {
		maxEntries = 100
	}
	if maxEntries > 20000 {
		maxEntries = 20000
	}
	return enabled, time.Duration(ttlSec) * time.Second, maxEntries
}

// dedupVersionSnapshot 库版本快照串（merge/dynamic bump 后变化），
// 2 秒进程内缓存（见 dedupCache.snap 注释）。
func (s *Server) dedupVersionSnapshot(ctx context.Context) string {
	if s.store == nil || s.store.pool == nil {
		return ""
	}
	if s.dedupCache != nil {
		s.dedupCache.mu.Lock()
		if time.Since(s.dedupCache.snapAt) < 2*time.Second {
			v := s.dedupCache.snap
			s.dedupCache.mu.Unlock()
			return v
		}
		s.dedupCache.mu.Unlock()
	}
	v := s.dedupVersionSnapshotFresh(ctx)
	if s.dedupCache != nil {
		s.dedupCache.mu.Lock()
		s.dedupCache.snap, s.dedupCache.snapAt = v, time.Now()
		s.dedupCache.mu.Unlock()
	}
	return v
}

func (s *Server) dedupVersionSnapshotFresh(ctx context.Context) string {
	rows, err := s.store.pool.Query(ctx,
		`SELECT key, value FROM system_configs WHERE key LIKE 'items_dedup_version_lib_%' ORDER BY key`)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var parts []string
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return ""
		}
		parts = append(parts, k+"="+v)
	}
	if rows.Err() != nil {
		return ""
	}
	return strings.Join(parts, ";")
}

// dedupCacheStat Redis 统计计数（admindash 探针读口径）；
// Redis 不可用静默跳过，绝不给主链路添堵（短超时）。
func (s *Server) dedupCacheStat(ctx context.Context, field string) {
	if s.statsRedis == nil {
		return
	}
	// 异步计数：RedisMini 每调用新建 TCP 连接，同步计数让命中
	// 路径也付拨号往返（miss 路径付三次）。计数是观测口，
	// 最终一致即可，不许给主链路添堵。
	// TTL 必须为正：RedisMini.Incr 在键首次创建（INCR 返回 1）时发
	// EXPIRE key ttl 秒，ttl=0 会把刚建好的计数键立刻删掉——低频计数
	// （played_head_hits/misses 每 50–70 分钟才 +1）永远读不到键，高频
	// 计数只因并发 INCR 抢在 EXPIRE 前把值顶成 >1 才“幸存”。7 天
	// 滚动窗口既保留观测口径，也让低频键可见。
	const statsTTLSec = 7 * 24 * 3600
	safego.Go(s.log, "readapi-dedup-cache-stat", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, _ = s.statsRedis.Incr(ctx, "items:list:stats:"+field, statsTTLSec)
	})
}

// cachedPrimaryIDs 普通分支 primaryIDs 经缓存取：新鲜期内命中
// 直接回；陈旧窗口（新鲜期后 4×TTL）内命中先回旧值、后台
// 单飞刷新（stale-while-revalidate）——生产实测同列表重复
// 间隔 ≤60s 只占约 21%、≤300s 约 39%，纯 TTL 60s 把命中率
// 钳在两成；SWR 后活跃列表的新鲜度仍约 TTL 量级（首个陈旧
// 请求触发刷新、后续拿新值），命中面扩到陈旧窗口。版本
// bump（merge/dynamic）不走陈旧供数，立即同步重算。
// 陈旧命中与新鲜命中同记 hit 且同跳 C1 影子采样（live 序列
// 可滞后，采样会记假差异——口径不变）。
// compute 接收 ctx：同步重算传请求 ctx，后台刷新传脱钩 ctx。
func (s *Server) cachedPrimaryIDs(ctx context.Context, key string,
	compute func(ctx context.Context) ([]int64, error)) ([]int64, bool, error) {
	enabled, ttl, maxEntries := s.dedupCacheConfig(ctx)
	if !enabled || s.dedupCache == nil {
		ids, err := compute(ctx)
		return ids, false, err
	}
	versions := s.dedupVersionSnapshot(ctx)
	c := s.dedupCache
	now := time.Now()
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && e.versions == versions {
		if now.Before(e.expires) {
			e.lastUse = now
			ids := e.ids
			c.mu.Unlock()
			s.dedupCacheStat(ctx, "hit")
			return ids, true, nil
		}
		if now.Before(e.staleUntil) {
			e.lastUse = now
			ids := e.ids
			// 后台刷新单飞 + 失败退避 10 秒防打爆重算。
			if _, flying := c.inflight[key]; !flying &&
				now.Sub(e.refreshAt) >= 10*time.Second {
				e.refreshAt = now
				call := &dedupCacheCall{done: make(chan struct{})}
				c.inflight[key] = call
				go s.dedupRefresh(key, call, compute, ttl, maxEntries, versions)
			}
			c.mu.Unlock()
			s.dedupCacheStat(ctx, "hit")
			return ids, true, nil
		}
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		s.dedupCacheStat(ctx, "coalesced")
		select {
		case <-call.done:
			return call.ids, true, call.err
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	call := &dedupCacheCall{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()
	s.dedupCacheStat(ctx, "miss")
	s.dedupCacheStat(ctx, "recompute")

	ids, err := compute(ctx)
	call.ids, call.err = ids, err
	c.mu.Lock()
	delete(c.inflight, key)
	if err == nil {
		s.dedupStoreLocked(key, ids, ttl, maxEntries, versions)
	}
	c.mu.Unlock()
	close(call.done)
	if err == nil {
		s.dedupCacheStat(ctx, "put")
	}
	return ids, false, err
}

// dedupRefresh SWR 后台刷新：脱钩 ctx、30 秒上限；失败保留
// 陈旧条目（refreshAt 退避由调用方记），成功换新条目。
func (s *Server) dedupRefresh(key string, call *dedupCacheCall,
	compute func(ctx context.Context) ([]int64, error),
	ttl time.Duration, maxEntries int, versions string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ids, err := compute(ctx)
	call.ids, call.err = ids, err
	c := s.dedupCache
	c.mu.Lock()
	delete(c.inflight, key)
	if err == nil {
		s.dedupStoreLocked(key, ids, ttl, maxEntries, versions)
	}
	c.mu.Unlock()
	close(call.done)
	if err == nil {
		s.dedupCacheStat(ctx, "put")
	}
}

// dedupStoreLocked 入缓存 + 双上限淘汰（调用方持 c.mu）。
func (s *Server) dedupStoreLocked(key string, ids []int64,
	ttl time.Duration, maxEntries int, versions string) {
	if len(ids) > dedupCacheMaxTotalIDs {
		return
	}
	c := s.dedupCache
	if old, ok := c.entries[key]; ok {
		c.totalIDs -= len(old.ids)
	}
	now := time.Now()
	c.entries[key] = &dedupCacheEntry{
		ids: ids, expires: now.Add(ttl),
		staleUntil: now.Add(5 * ttl),
		versions:   versions, lastUse: now,
	}
	c.totalIDs += len(ids)
	for len(c.entries) > maxEntries || c.totalIDs > dedupCacheMaxTotalIDs {
		var oldestKey string
		var oldest time.Time
		for k, e := range c.entries {
			if k == key {
				continue
			}
			if oldestKey == "" || e.lastUse.Before(oldest) {
				oldestKey, oldest = k, e.lastUse
			}
		}
		if oldestKey == "" {
			break
		}
		c.totalIDs -= len(c.entries[oldestKey].ids)
		delete(c.entries, oldestKey)
	}
}

// dedupCacheKey 候选形态键：from/orderCols 原文 + 参数值 +
// 门控开关。参数 %#v 格式化对切片/标量确定性足够（构建序固定）。
func (s *Server) dedupCacheKey(from string, orderCols []string, args []any) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%s\n%#v\ngate=%v phase3=%v soft=%v",
		from, strings.Join(orderCols, ","), args, s.gateShelf, s.phase3On(), s.softDelete)
	return hex.EncodeToString(h.Sum(nil))
}

// statsRedisClient 装配统计计数 Redis（与 foregroundWriter 同
// 条件：REDIS_ENABLED=true）。
func statsRedisClient(cfg interface{ Get(string, string) string }) *workers.RedisMini {
	if cfg == nil || !strings.EqualFold(strings.TrimSpace(cfg.Get("REDIS_ENABLED", "")), "true") {
		return nil
	}
	raw := strings.TrimSpace(cfg.Get("REDIS_URL", ""))
	if raw == "" {
		raw = "redis://localhost:6379/0"
	}
	rm, err := workers.RedisFromURL(raw)
	if err != nil {
		return nil
	}
	return rm
}
