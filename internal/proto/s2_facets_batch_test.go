package proto

// 批 2 /Studios 100 倍：proto 层端到端对拍。
//
// handleStudios 先批量预热派生封面、再逐名拼 DTO——
// 预热只填缓存，不许改 DTO 内容。本测试用真库种子：
// 响应里的 Primary/Backdrop tag 必须与另一台独立 readapi
// Server 的逐名口径（冷缓存）逐字一致；分段日志第一 call
// 记 cold、第二 call 记 hot（冷/热判定在预热前 peek）。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

const studiosBatchProtoDDL = `
DROP TABLE IF EXISTS emby_item_facets;
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_item_facets (id bigserial PRIMARY KEY, item_id bigint, kind text, value text);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, guid text NOT NULL, item_type text NOT NULL,
	name text, sort_name text, studios text, studios_logos text,
	networks text, networks_logos text, genres text,
	poster_path text, primary_image_url text, backdrop_path text,
	backdrop_image_url text, date_added timestamptz,
	last_content_added_at timestamptz,
	is_hidden boolean NOT NULL DEFAULT false,
	merged_into_id bigint, deleted_at timestamptz
);
INSERT INTO system_configs (key, value) VALUES ('item_facets_backfill_max_id', '999');
INSERT INTO emby_items
	(id, guid, item_type, name, sort_name, studios,
	 primary_image_url, backdrop_image_url, date_added, last_content_added_at, merged_into_id)
	VALUES
	(104, 'g104', 'movie', 'item-104', 'm104', 'Paramount',
	 'https://img/p104.jpg', 'https://img/b104.jpg', '2026-12-06 12:00:00+00', '2026-12-06 12:00:00+00', 101),
	(103, 'g103', 'movie', 'item-103', 'm103', 'Paramount',
	 '', '', '2026-12-06 11:00:00+00', '2026-12-06 11:00:00+00', NULL),
	(101, 'g101', 'movie', 'item-101', 'zeta', 'Paramount',
	 'https://img/p101.jpg', '', '2026-12-06 10:00:00+00', '2026-12-06 10:00:00+00', NULL),
	(114, 'g114', 'movie', 'item-114', 'alpha', 'Paramount',
	 'https://img/p114.jpg', '', '2026-12-06 10:00:00+00', '2026-12-06 10:00:00+00', NULL),
	(115, 'g115', 'movie', 'item-115', 'zulu', 'Paramount',
	 'https://img/p115.jpg', 'https://img/b115.jpg', '2026-12-06 09:00:00+00', '2026-12-06 09:00:00+00', NULL),
	(102, 'g102', 'movie', 'item-102', 'mike', 'Paramount',
	 'https://img/p102.jpg', 'https://img/b102.jpg', '2026-12-06 09:00:00+00', '2026-12-06 09:00:00+00', NULL),
	(106, 'g106', 'movie', 'item-106', 'm106', 'LonelyCopy',
	 'https://img/p106.jpg', 'https://img/b106.jpg', '2026-12-06 10:00:00+00', '2026-12-06 10:00:00+00', 999),
	(107, 'g107', 'movie', 'item-107', 'm107', 'NoImages',
	 '', '', '2026-12-06 10:00:00+00', '2026-12-06 10:00:00+00', NULL);
INSERT INTO emby_item_facets (item_id, kind, value) VALUES
	(104, 'studio', 'Paramount'), (103, 'studio', 'Paramount'),
	(101, 'studio', 'Paramount'), (114, 'studio', 'Paramount'),
	(114, 'studio', 'Paramount Pictures'),
	(115, 'studio', 'Paramount'), (115, 'studio', 'Paramount Pictures'),
	(102, 'studio', 'Paramount'), (106, 'studio', 'LonelyCopy'),
	(107, 'studio', 'NoImages');`

type studiosWarmItem struct {
	Name              string         `json:"Name"`
	ImageTags         map[string]any `json:"ImageTags"`
	BackdropImageTags []any          `json:"BackdropImageTags"`
}

type studiosWarmResult struct {
	Items            []studiosWarmItem `json:"Items"`
	TotalRecordCount int               `json:"TotalRecordCount"`
}

func studiosBatchServers(t *testing.T) (*Server, *readapi.Server, *bytes.Buffer) {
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
	if _, err := pool.Exec(ctx, studiosBatchProtoDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	s := New(pool, cfg)
	var buf bytes.Buffer
	s.log = slog.New(slog.NewJSONHandler(&buf, nil))
	// 独立的 readapi Server 作逐名口径的 oracle：缓存各自独立。
	oracle := readapi.New(pool, cfg)
	return s, oracle, &buf
}

func callStudiosWarm(t *testing.T, s *Server) studiosWarmResult {
	t.Helper()
	req := httptest.NewRequest("GET", "/emby/Studios", nil)
	rec := httptest.NewRecorder()
	s.handleStudios(rec, req, nil)
	if rec.Code != 200 {
		t.Fatalf("handleStudios status = %d, want 200", rec.Code)
	}
	var out studiosWarmResult
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是合法 JSON：%v", err)
	}
	return out
}

func TestHandleStudiosBatchWarmMatchesPerName(t *testing.T) {
	s, oracle, buf := studiosBatchServers(t)
	ctx := context.Background()

	got := callStudiosWarm(t, s)
	if got.TotalRecordCount != 4 {
		t.Fatalf("TotalRecordCount = %d, want 4（Paramount / Paramount Pictures / LonelyCopy / NoImages）",
			got.TotalRecordCount)
	}
	byName := map[string]studiosWarmItem{}
	for _, it := range got.Items {
		byName[it.Name] = it
	}
	for _, name := range []string{"Paramount", "Paramount Pictures", "LonelyCopy", "NoImages"} {
		it, ok := byName[name]
		if !ok {
			t.Fatalf("响应缺 %s 项", name)
		}
		wantPrimary, okP := oracle.FacetCoverTag(ctx, "Studio", name)
		wantBackdrop, okB := oracle.FacetCoverBackdropTag(ctx, "Studio", name)
		gotPrimary, hasP := it.ImageTags["Primary"]
		if okP && (!hasP || gotPrimary != wantPrimary) {
			t.Errorf("%s Primary = %v, want %q（批量预热改了挑选即回归）",
				name, gotPrimary, wantPrimary)
		}
		if !okP && hasP {
			t.Errorf("%s 不应有 Primary tag，实际 %v", name, gotPrimary)
		}
		gotBackdrop := ""
		if len(it.BackdropImageTags) > 0 {
			gotBackdrop, _ = it.BackdropImageTags[0].(string)
		}
		if okB && gotBackdrop != wantBackdrop {
			t.Errorf("%s Backdrop = %q, want %q", name, gotBackdrop, wantBackdrop)
		}
		if !okB && gotBackdrop != "" {
			t.Errorf("%s 不应有 Backdrop tag，实际 %q", name, gotBackdrop)
		}
	}

	// 分段日志：第一 call 冷、第二 call 热（预热前 peek 的口径）。
	var m map[string]any
	if err := json.Unmarshal([]byte(buf.String()), &m); err != nil {
		t.Fatalf("分段日志不是合法 JSON：%v", err)
	}
	if m["studio_items_cache"] != "cold" {
		t.Fatalf("第一 call studio_items_cache = %v, want cold", m["studio_items_cache"])
	}
	buf.Reset()
	callStudiosWarm(t, s)
	if err := json.Unmarshal([]byte(buf.String()), &m); err != nil {
		t.Fatalf("第二 call 分段日志不是合法 JSON：%v", err)
	}
	if m["studio_items_cache"] != "hot" {
		t.Fatalf("第二 call studio_items_cache = %v, want hot（批量已回填缓存）", m["studio_items_cache"])
	}
}

// TestSegmentLoggersTolerateNilLog 回归：分段日志 helper 在 Server
// 未设 log 时不许 panic（2026-12-10 实证：无 log 的测试 Server
// 调 handleStudios 时 logStudiosSegments 空指针 panic，
// TestStudiosEmitsLogoTags 全包跑时才现形；无 DB 门控，始终跑）。
func TestSegmentLoggersTolerateNilLog(t *testing.T) {
	s := &Server{}
	s.logStudiosSegments(context.Background(), studiosSegments{TotalCount: 1})
	s.logPersonsSegments(context.Background(), personsSegments{Rows: 1})
}
