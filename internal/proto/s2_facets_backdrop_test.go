package proto

// 播出平台治本（2026-12-07）namedItems 的 Backdrop 宣告对拍：
//   - 此前 namedItem.BackdropImageTags 恒为空数组——facet 派生
//     封面明明算出了 backdrop 借图条目，命名项却从不宣告，
//     宽卡客户端拿不到服务端宽图只能拿分区条目自行拼贴。
//   - 本测试钉住：Genre/Studio 派生得出横图时宣告
//     BackdropImageTags（值与 readapi 派生 tag 逐字一致），
//     无横图时维持空数组；Primary 宣告行为不变。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// audit_null_scan_test 同口径。成员池形态与 readapi 侧
// facetcover_backdrop_test 同构（最新条目只有海报、横图在
// 次新条目）。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

const namedBackdropDDL = `
DROP TABLE IF EXISTS emby_item_facets;
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, guid text, item_type text, name text,
	sort_name text, genres text, studios text,
	poster_path text, primary_image_url text,
	backdrop_path text, backdrop_image_url text,
	merged_into_id bigint, is_hidden boolean NOT NULL DEFAULT false,
	deleted_at timestamptz, date_added timestamptz,
	last_content_added_at timestamptz, production_year bigint);
CREATE TABLE emby_item_facets (id bigserial PRIMARY KEY, item_id bigint, kind text, value text);
INSERT INTO system_configs (key, value) VALUES ('item_facets_backfill_max_id', '999');
INSERT INTO emby_items
	(id, guid, item_type, name, sort_name, studios, primary_image_url, backdrop_image_url, date_added, last_content_added_at)
VALUES
	(101, 'g101', 'movie', 'item-101', 'item-101', 'Paramount', 'https://img/p101.jpg', NULL, '2026-12-06 10:00:00+00', '2026-12-06 10:00:00+00'),
	(102, 'g102', 'movie', 'item-102', 'item-102', 'Paramount', 'https://img/p102.jpg', 'https://img/b102.jpg', '2026-12-06 09:00:00+00', '2026-12-06 09:00:00+00'),
	(103, 'g103', 'movie', 'item-103', 'item-103', 'NoBackdropWorks', 'https://img/p103.jpg', NULL, '2026-12-06 08:00:00+00', '2026-12-06 08:00:00+00');
INSERT INTO emby_item_facets (item_id, kind, value) VALUES
	(101, 'studio', 'Paramount'),
	(102, 'studio', 'Paramount'),
	(103, 'studio', 'NoBackdropWorks'),
	(102, 'genre', '动作');`

func TestNamedItemsDeclaresBackdropTags(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, namedBackdropDDL); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	s := &Server{
		pool:   pool,
		cfg:    cfg,
		shared: readapi.New(pool, cfg),
		facets: newFacetCache(cfg),
	}

	res := s.namedItems(ctx, "Studio", []string{"Paramount", "NoBackdropWorks"})
	if len(res.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(res.Items))
	}
	para := res.Items[0]
	if _, ok := para.ImageTags["Primary"]; !ok {
		t.Errorf("Paramount 应宣告 Primary tag（既有行为）")
	}
	if len(para.BackdropImageTags) != 1 {
		t.Fatalf("Paramount BackdropImageTags = %v, want 恰一项（派生横图必须宣告）",
			para.BackdropImageTags)
	}
	wantTag, ok := s.shared.FacetCoverBackdropTag(ctx, "Studio", "Paramount")
	if !ok {
		t.Fatalf("FacetCoverBackdropTag 应给出 Paramount 的 backdrop tag")
	}
	if got, _ := para.BackdropImageTags[0].(string); got != wantTag {
		t.Errorf("宣告的 Backdrop tag = %q, want 与派生同源的 %q", got, wantTag)
	}

	nb := res.Items[1]
	if len(nb.BackdropImageTags) != 0 {
		t.Errorf("NoBackdropWorks BackdropImageTags = %v, want 空（无横图不宣告）",
			nb.BackdropImageTags)
	}
	if _, ok := nb.ImageTags["Primary"]; !ok {
		t.Errorf("NoBackdropWorks 有海报，Primary 仍应宣告")
	}

	// Genre 同路径宣告。
	gres := s.namedItems(ctx, "Genre", []string{"动作"})
	if len(gres.Items) != 1 || len(gres.Items[0].BackdropImageTags) != 1 {
		t.Errorf("Genre 动作 BackdropImageTags = %v, want 恰一项",
			gres.Items[0].BackdropImageTags)
	}

	// 无派生封面的 kind（Year）维持全空，与既有同形。
	yres := s.namedItems(ctx, "Year", []string{"2026"})
	if len(yres.Items[0].ImageTags) != 0 || len(yres.Items[0].BackdropImageTags) != 0 {
		t.Errorf("Year 项应维持空 ImageTags/BackdropImageTags，得 %v/%v",
			yres.Items[0].ImageTags, yres.Items[0].BackdropImageTags)
	}
}
