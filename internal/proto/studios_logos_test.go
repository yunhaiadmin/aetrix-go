package proto

// 播出平台 PR-3（2026-12-09）/Studios 厂牌 logo 回归：
// Studio 与 Network 两类有 TMDB logo_path 时，/Studios 须在
// ImageTags 里宣告 Logo tag（客户端凭此向图片端点取 logo）；
// 无 logo 的项不宣告、不回落借图封面（Primary/Backdrop 仍按
// 派生封面口径独立宣告，不许把借图冒充成 logo）。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// studios_networks_test.go 同口径。

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

const studiosLogosDDL = `
DROP TABLE IF EXISTS emby_item_facets;
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, guid text, item_type text, name text,
	sort_name text, genres text, studios text, networks text,
	studios_logos text, networks_logos text,
	poster_path text, primary_image_url text,
	backdrop_path text, backdrop_image_url text,
	merged_into_id bigint, is_hidden boolean NOT NULL DEFAULT false,
	deleted_at timestamptz, date_added timestamptz,
	last_content_added_at timestamptz, production_year bigint);
CREATE TABLE emby_item_facets (id bigserial PRIMARY KEY, item_id bigint, kind text, value text);
INSERT INTO emby_items
	(id, guid, item_type, name, sort_name, studios, networks, studios_logos, networks_logos, primary_image_url, date_added, last_content_added_at)
VALUES
	(101, 'g101', 'movie', 'item-101', 'item-101', 'Paramount', NULL, '/para.png', NULL, 'https://img/p101.jpg', '2026-12-06 10:00:00+00', '2026-12-06 10:00:00+00'),
	(102, 'g102', 'series', 'item-102', 'item-102', 'Paramount', 'HBO,Netflix', '/para.png', '/hbo.png,', 'https://img/p102.jpg', '2026-12-06 09:00:00+00', '2026-12-06 09:00:00+00'),
	(103, 'g103', 'movie', 'item-103', 'item-103', 'NoLogoStudio', NULL, '', NULL, 'https://img/p103.jpg', '2026-12-06 08:00:00+00', '2026-12-06 08:00:00+00');
INSERT INTO emby_item_facets (item_id, kind, value) VALUES
	(101, 'studio', 'Paramount'),
	(102, 'studio', 'Paramount'),
	(102, 'network', 'HBO'),
	(102, 'network', 'Netflix'),
	(103, 'studio', 'NoLogoStudio');`

func studiosLogosServer(t *testing.T, pool *pgxpool.Pool, watermark string) *Server {
	t.Helper()
	if _, err := pool.Exec(context.Background(), studiosLogosDDL); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO system_configs (key, value) VALUES ('item_facets_backfill_max_id', $1)`, watermark); err != nil {
		t.Fatalf("setup watermark: %v", err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return &Server{
		pool:   pool,
		cfg:    cfg,
		shared: readapi.New(pool, cfg),
		facets: newFacetCache(cfg),
	}
}

func TestStudiosEmitsLogoTags(t *testing.T) {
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

	s := studiosLogosServer(t, pool, "999")
	res := callStudios(t, s)
	byKey := map[string]studiosHTTPItem{}
	for _, it := range res.Items {
		byKey[it.Type+":"+it.Name] = it
	}
	if len(res.Items) != 4 {
		t.Fatalf("/Studios = %d 项, want 4（Paramount/HBO/Netflix/NoLogoStudio）", len(res.Items))
	}
	// 有 logo 的两项必须宣告 Logo tag（lg- 前缀）。
	for _, key := range []string{"Studio:Paramount", "Network:HBO"} {
		it, ok := byKey[key]
		if !ok {
			t.Fatalf("/Studios 缺 %s", key)
		}
		tag, ok := it.ImageTags["Logo"]
		if !ok || tag == nil || !strings.HasPrefix(tag.(string), "lg-") {
			t.Errorf("%s 的 Logo tag = %v, want lg- 前缀", key, it.ImageTags["Logo"])
		}
	}
	// 无 logo 的两项不许宣告 Logo tag。
	for _, key := range []string{"Network:Netflix", "Studio:NoLogoStudio"} {
		it, ok := byKey[key]
		if !ok {
			t.Fatalf("/Studios 缺 %s", key)
		}
		if _, ok := it.ImageTags["Logo"]; ok {
			t.Errorf("%s 不应有 Logo tag, got %v", key, it.ImageTags["Logo"])
		}
	}
	// Logo 与派生封面互不顶替：有海报成员的 Paramount 仍有 Primary
	// tag（借图），NoLogoStudio 同样有 Primary、无 Logo。
	for _, key := range []string{"Studio:Paramount", "Studio:NoLogoStudio"} {
		it := byKey[key]
		if _, ok := it.ImageTags["Primary"]; !ok {
			t.Errorf("%s 应有 Primary 派生封面 tag, got %v", key, it.ImageTags)
		}
	}
	// Network 项仍无 Primary/Backdrop 派生封面（PR-2 口径不变）。
	for _, key := range []string{"Network:HBO", "Network:Netflix"} {
		it := byKey[key]
		if _, ok := it.ImageTags["Primary"]; ok {
			t.Errorf("%s 不应有 Primary tag, got %v", key, it.ImageTags)
		}
		if len(it.BackdropImageTags) != 0 {
			t.Errorf("%s 不应有 Backdrop tag, got %v", key, it.BackdropImageTags)
		}
	}
}

func TestStudiosLogoImageEndpointNoLogoIs404(t *testing.T) {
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

	s := studiosLogosServer(t, pool, "999")
	res := callStudios(t, s)
	var netflixID string
	for _, it := range res.Items {
		if it.Type == "Network" && it.Name == "Netflix" {
			netflixID = it.ID
		}
	}
	if netflixID == "" {
		t.Fatal("/Studios 里找不到 Network/Netflix")
	}
	// 无 logo 的 facet guid 请求 Logo 图：404（匿名亦 404）。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/Items/"+netflixID+"/Images/Logo", nil)
	s.shared.Handler().ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("无 logo 的 Logo 图请求状态 = %d, want 404", rec.Code)
	}
}
