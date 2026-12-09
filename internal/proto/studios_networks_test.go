package proto

// 播出平台 PR-2（2026-12-09）/Studios 回归：networks 必须在
// /Studios 里出来，且与 studios 分开——分开的 kind（Type
// "Studio" / "Network"，GUID 按 kind 区分），绝不混进 studios
// 列表。分面就绪（facet 表 kind='network' 行）与未就绪（文本
// 列直查）两条路都须出 networks。Network 项在 PR-2 无派生封面
// （facetcover 不认 Network kind），ImageTags/BackdropImageTags
// 维持空，不伪造占位图（logo 与封面是 PR-3 的事）。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// s2_facets_backdrop_test.go 同口径。

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

const studiosNetworksDDL = `
DROP TABLE IF EXISTS emby_item_facets;
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, guid text, item_type text, name text,
	sort_name text, genres text, studios text, networks text,
	poster_path text, primary_image_url text,
	backdrop_path text, backdrop_image_url text,
	merged_into_id bigint, is_hidden boolean NOT NULL DEFAULT false,
	deleted_at timestamptz, date_added timestamptz,
	last_content_added_at timestamptz, production_year bigint);
CREATE TABLE emby_item_facets (id bigserial PRIMARY KEY, item_id bigint, kind text, value text);
INSERT INTO emby_items
	(id, guid, item_type, name, sort_name, studios, networks, primary_image_url, date_added, last_content_added_at)
VALUES
	(101, 'g101', 'movie', 'item-101', 'item-101', 'Paramount', NULL, 'https://img/p101.jpg', '2026-12-06 10:00:00+00', '2026-12-06 10:00:00+00'),
	(102, 'g102', 'series', 'item-102', 'item-102', 'Paramount', 'HBO,Netflix', 'https://img/p102.jpg', '2026-12-06 09:00:00+00', '2026-12-06 09:00:00+00');
INSERT INTO emby_item_facets (item_id, kind, value) VALUES
	(101, 'studio', 'Paramount'),
	(102, 'studio', 'Paramount'),
	(102, 'network', 'HBO'),
	(102, 'network', 'Netflix');`

type studiosHTTPItem struct {
	Name              string         `json:"Name"`
	ID                string         `json:"Id"`
	Type              string         `json:"Type"`
	ImageTags         map[string]any `json:"ImageTags"`
	BackdropImageTags []any          `json:"BackdropImageTags"`
}

type studiosHTTPResult struct {
	Items            []studiosHTTPItem `json:"Items"`
	TotalRecordCount int               `json:"TotalRecordCount"`
	StartIndex       int               `json:"StartIndex"`
}

func studiosNetworksServer(t *testing.T, pool *pgxpool.Pool, watermark string) *Server {
	t.Helper()
	if _, err := pool.Exec(context.Background(), studiosNetworksDDL); err != nil {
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

func callStudios(t *testing.T, s *Server) studiosHTTPResult {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/Studios", nil)
	s.handleStudios(rec, req, nil)
	if rec.Code != 200 {
		t.Fatalf("GET /Studios 状态 = %d, want 200", rec.Code)
	}
	var res studiosHTTPResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("解析 /Studios 响应失败: %v", err)
	}
	return res
}

func TestStudiosListsNetworksAsSeparateKind(t *testing.T) {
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

	// 分面就绪：facet 表 kind='network' 行出 networks。
	s := studiosNetworksServer(t, pool, "999")
	res := callStudios(t, s)
	want := []studiosHTTPItem{
		{Name: "Paramount", Type: "Studio"},
		{Name: "HBO", Type: "Network"},
		{Name: "Netflix", Type: "Network"},
	}
	if len(res.Items) != len(want) || res.TotalRecordCount != len(want) {
		t.Fatalf("/Studios = %+v (总数 %d), want %d 项：%v", res.Items, res.TotalRecordCount, len(want), want)
	}
	for i, w := range want {
		if res.Items[i].Name != w.Name || res.Items[i].Type != w.Type {
			t.Errorf("第 %d 项 = %s/%s, want %s/%s", i, res.Items[i].Name, res.Items[i].Type, w.Name, w.Type)
		}
	}
	// Network 项与 Studio 项 GUID 按 kind 区分，不许撞。
	if res.Items[0].ID == res.Items[1].ID {
		t.Errorf("Studio 与 Network 的 Id 撞了：%s", res.Items[0].ID)
	}
	// PR-2 的 Network 项无派生封面：两 tag 维持空。
	for _, it := range res.Items[1:] {
		if len(it.ImageTags) != 0 || len(it.BackdropImageTags) != 0 {
			t.Errorf("Network %s 的封面 tag 应为空，得 %v/%v", it.Name, it.ImageTags, it.BackdropImageTags)
		}
	}

	// 分面未就绪：文本列直查同样出 networks（与 studios 同口径）。
	s2 := studiosNetworksServer(t, pool, "0")
	res2 := callStudios(t, s2)
	if len(res2.Items) != len(want) || res2.TotalRecordCount != len(want) {
		t.Fatalf("未就绪时 /Studios = %+v (总数 %d), want %d 项：%v", res2.Items, res2.TotalRecordCount, len(want), want)
	}
	for i, w := range want {
		if res2.Items[i].Name != w.Name || res2.Items[i].Type != w.Type {
			t.Errorf("未就绪第 %d 项 = %s/%s, want %s/%s", i, res2.Items[i].Name, res2.Items[i].Type, w.Name, w.Type)
		}
	}
}
