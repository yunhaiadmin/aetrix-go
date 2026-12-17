package readapi

// /Studios 冷重建尖峰回归（2026-12-17 晚高峰实测：
// /emby/Studios?Limit=10000 单次 rt=2.882s，n=1 为当晚浏览
// 最高值；分段日志 studio_items cold 2248ms + network cold
// 220ms + menu miss 103ms，total 2575ms）。
//
// 根因：/Studios 恒返全量（16,092 厂牌 + 626 网络，Limit
// 截断被 s2_facets_studios_fulllist_test 契约钉死不许改），
// 而封面/logo 缓存 TTL 只有 60 秒、名单 600 秒，端点又稀有
// （三晚只出现 1 次）——每次真实调用必冷，冷重建（封面批量
// 窗口查询 + 两次 logo 全表扫 + 16k DTO）全额同步压在用户
// 请求上。治法与 step121 列表缓存同款 SWR：新鲜期不变，
// 过期后先供陈旧值、后台单飞刷新；从未算过或陈旧超界才
// 同步重建。本文件钉住陈旧供数行为（无 DB 门控，CI 必跑）：
// store 为 nil（回源不可能）时陈旧值仍须供出，绝不同步回源
// 把尖峰还给用户请求。

import (
	"context"
	"testing"
	"time"
)

// seedStaleFacetCover 把一个封面条目以指定年龄塞进缓存。
func seedStaleFacetCover(s *Server, key string, cover facetCover, age time.Duration) {
	s.facetCovers.mu.Lock()
	s.facetCovers.m[key] = ttlEntry[facetCover]{val: cover, at: time.Now().Add(-age)}
	s.facetCovers.mu.Unlock()
}

func seedStaleFacetLogos(s *Server, kind string, m map[string]string, age time.Duration) {
	s.facetLogos.mu.Lock()
	s.facetLogos.m[kind] = ttlEntry[map[string]string]{val: m, at: time.Now().Add(-age)}
	s.facetLogos.mu.Unlock()
}

func newFacetSWRTestServer() *Server {
	return &Server{
		facetCovers: newTTLMap[string, facetCover](libCoverTTL),
		facetLogos:  newTTLMap[string, map[string]string](libCoverTTL),
		// store 故意为 nil：陈旧供数路径不许触 DB。
	}
}

// TestFacetCoversForServesStale：封面过期（>60s 新鲜期）但在
// 陈旧窗口内时，FacetCoversFor 必须先供陈旧封面（后台刷新
// 另行触发），不许同步冷重建。修复前：peek 未命中即走批量
// 冷重建，store 为 nil 时回零值封面——生产上即 2.2 秒尖峰。
func TestFacetCoversForServesStale(t *testing.T) {
	s := newFacetSWRTestServer()
	want := facetCover{primaryID: 101, backdropID: 102, tag: "vb-stale", backdropTag: "vb-stale-b"}
	seedStaleFacetCover(s, "studio:Paramount", want, 5*time.Minute)

	got := s.FacetCoversFor(context.Background(), "Studio", []string{"Paramount"})
	if got["Paramount"] != want {
		t.Fatalf("陈旧窗口内应供陈旧封面 %+v，实际 %+v（同步冷重建即尖峰回归）",
			want, got["Paramount"])
	}
}

// TestFacetLogoTagServesStale：logo 映射过期但在陈旧窗口内
// 时，FacetLogoTag 必须用陈旧映射出 tag，不许同步全表扫
// （生产实测单次 logo 全表扫约 230ms，两 kind 合计约
// 470ms）。修复前：get 未命中即同步 resolveFacetLogos 回源。
func TestFacetLogoTagServesStale(t *testing.T) {
	s := newFacetSWRTestServer()
	seedStaleFacetLogos(s, "studio", map[string]string{"Paramount": "/logo/p.png"}, 5*time.Minute)

	tag, ok := s.FacetLogoTag(context.Background(), "Studio", "Paramount")
	if !ok || tag == "" {
		t.Fatalf("陈旧窗口内应以陈旧 logo 映射出 tag，实际 ok=%v tag=%q", ok, tag)
	}
	want := "lg-" + md5hex("Studio:Paramount|/logo/p.png")[:12]
	if tag != want {
		t.Fatalf("tag = %q, want %q（陈旧映射口径须与新鲜期一致）", tag, want)
	}
}

// TestFacetCoverTagServesStale：逐名取 tag（namedItems 对
// 16k 名逐个调 FacetCoverTag）同样必须陈旧供数——否则
// FacetCoversFor 的陈旧供数会被逐名同步回源逐个打穿，
// 退化成 16k 次单名查询，比原尖峰更糟。修复前：
// facetCoverFor 走 ttlMap.get，过期即同步 resolveFacetCover。
func TestFacetCoverTagServesStale(t *testing.T) {
	s := newFacetSWRTestServer()
	seedStaleFacetCover(s, "studio:Paramount",
		facetCover{primaryID: 101, backdropID: 102, tag: "vb-stale", backdropTag: "vb-stale-b"},
		5*time.Minute)
	tag, ok := s.FacetCoverTag(context.Background(), "Studio", "Paramount")
	if !ok || tag != "vb-stale" {
		t.Fatalf("陈旧窗口内 FacetCoverTag = %q/%v, want vb-stale/true", tag, ok)
	}
	btag, ok := s.FacetCoverBackdropTag(context.Background(), "Studio", "Paramount")
	if !ok || btag != "vb-stale-b" {
		t.Fatalf("陈旧窗口内 FacetCoverBackdropTag = %q/%v, want vb-stale-b/true", btag, ok)
	}
}

// TestFacetCoverForErrorNotCached：回源失败（store 不可用）
// 时不许把零封面写进缓存——SWR 陈旧窗口 24 小时下，毒化
// 的零封面会被陈旧供数放大一整天。修复前：resolveFacetCover
// 查询失败回零值且 facetCoverFor 无条件回填缓存。
func TestFacetCoverForErrorNotCached(t *testing.T) {
	s := newFacetSWRTestServer()
	if _, ok := s.FacetCoverTag(context.Background(), "Studio", "Paramount"); ok {
		t.Fatal("回源失败时不应有封面 tag")
	}
	if _, present := s.facetCovers.peek("studio:Paramount"); present {
		t.Fatal("回源失败的零封面被写进缓存（毒化）")
	}
}

// TestFacetCoversStateStale：分段日志的冷/热判定须能区分
// stale（供陈旧、后台刷新）与 cold（同步重建），否则尖峰
// 是否消除在生产日志里看不见。全部陈旧可供时判 stale；
// 任一名从未算过（无陈旧可供）判 cold；全新鲜判 hot。
func TestFacetCoversStateStale(t *testing.T) {
	s := newFacetSWRTestServer()
	seedStaleFacetCover(s, "studio:A", facetCover{primaryID: 1, tag: "vb-a"}, 5*time.Minute)
	seedStaleFacetLogos(s, "studio", map[string]string{}, 5*time.Minute)
	if st := s.FacetCoversState("Studio", []string{"A"}); st != "stale" {
		t.Fatalf("封面与 logo 均陈旧可供时应判 stale，实际 %q", st)
	}
	if st := s.FacetCoversState("Studio", []string{"A", "B"}); st != "cold" {
		t.Fatalf("B 从未算过（无陈旧可供）时应判 cold，实际 %q", st)
	}
	s.facetCovers.set("studio:A", facetCover{primaryID: 1, tag: "vb-a"})
	s.facetLogos.set("studio", map[string]string{})
	if st := s.FacetCoversState("Studio", []string{"A"}); st != "hot" {
		t.Fatalf("封面与 logo 均新鲜时应判 hot，实际 %q", st)
	}
	if st := s.FacetCoversState("Studio", nil); st != "hot" {
		t.Fatalf("空名单应判 hot，实际 %q", st)
	}
}
