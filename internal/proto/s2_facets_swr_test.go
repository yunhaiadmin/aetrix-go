package proto

// /Studios 冷重建尖峰回归（proto 侧，2026-12-17 晚高峰
// /emby/Studios?Limit=10000 rt=2.882s，分段日志 menu
// miss 94+9ms、studio_items cold 2248ms、network cold
// 220ms）：名单缓存与 readapi 封面/logo 同款 SWR——新鲜
// 期 600 秒不变，过期先供陈旧名单、后台单飞刷新，绝不
// 同步回源压用户请求；启动预热兜部署后首调。无 DB
// 门控，CI 必跑（shared 为 nil 时陈旧供数仍须成立、
// 后台刷新不许 panic）。

import (
	"context"
	"testing"
	"time"
)

// TestKindValuesServesStale：名单过期（>600s 新鲜期）但在
// 陈旧窗口内时供陈旧名单并报 stale；新鲜时报 hit；
// 从未算过报 miss。修复前：过期即同步回源（shared 为
// nil 时直接 panic，生产上即名单段同步 DISTINCT 查询）。
func TestKindValuesServesStale(t *testing.T) {
	s := &Server{facets: newFacetCache(nil)}
	want := []string{"Paramount", "HBO"}
	s.facets.kinds["studio"] = facetEntry[[]string]{
		at:  time.Now().Add(-11 * time.Minute),
		val: want,
	}
	got, state := s.kindValues(context.Background(), "studio")
	if state != "stale" {
		t.Fatalf("陈旧窗口内 state = %q, want stale", state)
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("陈旧窗口内应供陈旧名单 %v，实际 %v", want, got)
	}

	s.facets.kinds["studio"] = facetEntry[[]string]{at: time.Now(), val: want}
	if _, state := s.kindValues(context.Background(), "studio"); state != "hit" {
		t.Fatalf("新鲜期内 state = %q, want hit", state)
	}

	if _, state := s.kindValues(context.Background(), "network"); state != "miss" {
		t.Fatalf("从未算过 state = %q, want miss", state)
	}

	// 陈旧超界（>600s+24h）不再供陈旧，同步回源报 miss。
	s.facets.kinds["studio"] = facetEntry[[]string]{
		at:  time.Now().Add(-25 * time.Hour),
		val: want,
	}
	if _, state := s.kindValues(context.Background(), "studio"); state != "miss" {
		t.Fatalf("陈旧超界 state = %q, want miss", state)
	}
}

// TestPrewarmFacetsNilGuard：预热在 shared/facets 未装配
// 时静默返回，绝不 panic 阻断启动。
func TestPrewarmFacetsNilGuard(t *testing.T) {
	s := &Server{}
	s.PrewarmFacets(context.Background())
	s2 := &Server{facets: newFacetCache(nil)}
	s2.PrewarmFacets(context.Background())
}
