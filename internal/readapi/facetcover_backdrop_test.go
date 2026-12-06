package readapi

// 播出平台治本（2026-12-07）Backdrop 宣告对拍：
//   - 病根：facet 派生封面 2026-12-02 只补了 Primary，命名项
//     从不宣告 BackdropImageTags，宽卡客户端拿不到服务端宽图
//     只能拿分区条目自行拼贴（派拉蒙池多为花絮，拼出大半灰格）。
//   - 本测试钉住：FacetCoverBackdropTag 宣告的 tag 与图片端点
//     facetCoverItem 对 Backdrop 的挑选同源——宣告哪张横图，
//     端点就按同 guid 出哪张；无横图的工作室不宣告、端点维持
//     nil（调用方 404），不伪造占位。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// person_image_test 同口径。

import (
	"context"
	"os"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

const facetBackdropDDL = `
DROP TABLE IF EXISTS emby_item_facets;
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_item_facets (id bigserial PRIMARY KEY, item_id bigint, kind text, value text);
INSERT INTO system_configs (key, value) VALUES ('item_facets_backfill_max_id', '999');`

const facetBackdropFacetDDL = `
INSERT INTO emby_item_facets (item_id, kind, value) VALUES
	(101, 'studio', 'Paramount'),
	(102, 'studio', 'Paramount'),
	(103, 'studio', 'NoBackdropWorks'),
	(102, 'genre', '动作');`

func facetBackdropServer(t *testing.T) *Server {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, facetBackdropDDL); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	if _, err := pool.Exec(ctx, latestTestItemsDDL); err != nil {
		t.Fatalf("setup items table: %v", err)
	}
	// 成员池刻意复刻派拉蒙形态：最新条目只有海报、无横图，
	// 横图在次新条目上——Primary 与 Backdrop 必须各借一行。
	items := []struct {
		id       int64
		studios  string
		poster   string
		backdrop string
		added    string
	}{
		{101, "Paramount", "https://img/p101.jpg", "", "2026-12-06 10:00:00+00"},
		{102, "Paramount", "https://img/p102.jpg", "https://img/b102.jpg", "2026-12-06 09:00:00+00"},
		{103, "NoBackdropWorks", "https://img/p103.jpg", "", "2026-12-06 08:00:00+00"},
	}
	for _, it := range items {
		var backdrop any
		if it.backdrop != "" {
			backdrop = it.backdrop
		}
		sid := strconv.FormatInt(it.id, 10)
		if _, err := pool.Exec(ctx, `
			INSERT INTO emby_items
			(id, guid, library_id, item_type, name, sort_name, studios,
			 primary_image_url, backdrop_image_url, date_added, last_content_added_at)
			VALUES ($1, $2, 1, 'movie', $3, $3, $4, $5, $6, $7, $7)`,
			it.id, "g"+sid, "item-"+sid, it.studios,
			it.poster, backdrop, it.added); err != nil {
			t.Fatalf("insert item %d: %v", it.id, err)
		}
	}
	if _, err := pool.Exec(ctx, facetBackdropFacetDDL); err != nil {
		t.Fatalf("setup facets: %v", err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return New(pool, cfg)
}

func TestFacetCoverBackdropTagAndClaim(t *testing.T) {
	s := facetBackdropServer(t)
	ctx := context.Background()

	cover := s.facetCoverFor(ctx, "studio", "Paramount")
	if cover.primaryID != 101 || cover.backdropID != 102 {
		t.Fatalf("cover picks = primary %d / backdrop %d, want 101/102（各借一行）",
			cover.primaryID, cover.backdropID)
	}

	tagP, ok := s.FacetCoverTag(ctx, "Studio", "Paramount")
	if !ok || tagP == "" || tagP != cover.tag {
		t.Fatalf("FacetCoverTag = %q, %v；want 派生 tag %q", tagP, ok, cover.tag)
	}
	tagB, ok := s.FacetCoverBackdropTag(ctx, "Studio", "Paramount")
	if !ok || tagB == "" {
		t.Fatalf("FacetCoverBackdropTag 未宣告（宽卡将继续自行拼贴）")
	}
	if tagB != cover.backdropTag {
		t.Fatalf("Backdrop tag = %q, want 与挑选同源的 %q", tagB, cover.backdropTag)
	}
	if tagB == tagP {
		t.Fatalf("Backdrop tag 与 Primary tag 相同（%q）：借图行不同不许串 tag", tagB)
	}

	// 图片端点认领：同一 guid 的 Backdrop 必须落回 backdrop
	// 借图条目 102，Primary 落回 101——宣告与出图同源。
	guid := md5hex("Studio:Paramount")
	if item := s.facetCoverItem(ctx, guid, "Backdrop"); item == nil || item.ID != 102 {
		t.Fatalf("facetCoverItem(Backdrop) = %v, want 条目 102", item)
	}
	if item := s.facetCoverItem(ctx, guid, "Primary"); item == nil || item.ID != 101 {
		t.Fatalf("facetCoverItem(Primary) = %v, want 条目 101", item)
	}

	// Genre 同路径。
	if _, ok := s.FacetCoverBackdropTag(ctx, "Genre", "动作"); !ok {
		t.Errorf("Genre 动作 应宣告 Backdrop tag")
	}

	// 无横图的工作室：不宣告、端点不认领（维持无封面口径）。
	if _, ok := s.FacetCoverBackdropTag(ctx, "Studio", "NoBackdropWorks"); ok {
		t.Errorf("NoBackdropWorks 无横图成员，不许宣告 Backdrop tag")
	}
	if item := s.facetCoverItem(ctx, md5hex("Studio:NoBackdropWorks"), "Backdrop"); item != nil {
		t.Errorf("facetCoverItem(NoBackdropWorks, Backdrop) = %v, want nil", item)
	}
	if _, ok := s.FacetCoverTag(ctx, "Studio", "NoBackdropWorks"); !ok {
		t.Errorf("NoBackdropWorks 有海报，Primary 仍应宣告")
	}

	// 非 Genre/Studio kind 不出派生封面。
	if _, ok := s.FacetCoverBackdropTag(ctx, "Tag", "Paramount"); ok {
		t.Errorf("Tag kind 不许出 Backdrop tag")
	}
}
