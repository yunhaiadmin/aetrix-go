package readapi

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// facetsReady 回源失败（DB 不可达）不许把 false 缓存 30s：
// 故障恢复后应立即重试，而不是半分钟内一直走文本列回退。
func TestFacetsReadyFailureNotCached(t *testing.T) {
	pool, err := pgxpool.New(context.Background(),
		"postgres://postgres@127.0.0.1:1/none?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := &Server{store: newStore(pool, false)}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.facetsReady(ctx) {
		t.Fatal("DB 不可达时 facetsReady 应为 false")
	}
	c := s.facetMetaCache()
	c.facetsReady.mu.Lock()
	has := c.facetsReady.has
	c.facetsReady.mu.Unlock()
	if has {
		t.Fatal("facetsReady 失败结果被缓存（has=true），应不缓存以便重试")
	}
}

// facetMetaCache 必须挂在 store 实例上随实例回收，不许用全局
// sync.Map 注册表永久持有（每个 store 实例泄漏一份）。
func TestFacetMetaCacheOwnedByStore(t *testing.T) {
	st1, st2 := &store{}, &store{}
	s1 := &Server{store: st1}
	s2 := &Server{store: st2}
	if s1.facetMetaCache() != s1.facetMetaCache() {
		t.Fatal("同一 store 应复用同一份 facetMetaCache")
	}
	if s1.facetMetaCache() == s2.facetMetaCache() {
		t.Fatal("不同 store 不应共享 facetMetaCache")
	}
	if st1.facetMeta == nil {
		t.Fatal("facetMetaCache 应存放在 store 实例字段上")
	}
}
