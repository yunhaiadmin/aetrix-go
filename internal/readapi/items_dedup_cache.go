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
	ids      []int64
	expires  time.Time
	versions string
	lastUse  time.Time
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

// dedupVersionSnapshot 库版本快照串（merge/dynamic bump 后变化）。
func (s *Server) dedupVersionSnapshot(ctx context.Context) string {
	if s.store == nil || s.store.pool == nil {
		return ""
	}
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
	ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_, _ = s.statsRedis.Incr(ctx, "items:list:stats:"+field, 0)
}

// cachedPrimaryIDs 普通分支 primaryIDs 经缓存取：命中回缓存
// （candidate/dedup 段计时由调用方按实际耗时记，命中自然趋零）；
// 未命中合并重算后入缓存。compute 失败不入缓存。
func (s *Server) cachedPrimaryIDs(ctx context.Context, key string,
	compute func() ([]int64, error)) ([]int64, bool, error) {
	enabled, ttl, maxEntries := s.dedupCacheConfig(ctx)
	if !enabled || s.dedupCache == nil {
		ids, err := compute()
		return ids, false, err
	}
	versions := s.dedupVersionSnapshot(ctx)
	c := s.dedupCache
	now := time.Now()
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && now.Before(e.expires) && e.versions == versions {
		e.lastUse = now
		ids := e.ids
		c.mu.Unlock()
		s.dedupCacheStat(ctx, "hit")
		return ids, true, nil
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

	ids, err := compute()
	call.ids, call.err = ids, err
	c.mu.Lock()
	delete(c.inflight, key)
	if err == nil && len(ids) <= dedupCacheMaxTotalIDs {
		if old, ok := c.entries[key]; ok {
			c.totalIDs -= len(old.ids)
		}
		c.entries[key] = &dedupCacheEntry{
			ids: ids, expires: time.Now().Add(ttl),
			versions: versions, lastUse: time.Now(),
		}
		c.totalIDs += len(ids)
		// 双上限淘汰最久未用（条目数/总 id 数）。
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
	c.mu.Unlock()
	close(call.done)
	if err == nil {
		s.dedupCacheStat(ctx, "put")
	}
	return ids, false, err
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
