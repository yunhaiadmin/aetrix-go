package readapi

// 未播出集占位行（W5 / PR-2）§5.4 读侧排除回归（真库，
// MB_TEST_DATABASE_URL 门控）：占位行只进日历，货架/片库浏览、
// 详情选集区、搜索、下一集四处一律排除。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

const announcedReadAPIDDL = `
DROP TABLE IF EXISTS web_users, emby_api_tokens, emby_libraries, emby_items,
	emby_user_media_data, emby_people, emby_item_facets CASCADE;
CREATE TABLE web_users (id bigint PRIMARY KEY, username text,
	is_active boolean, is_staff boolean, parent_user_id bigint, admin_role text);
CREATE TABLE emby_api_tokens (id bigserial PRIMARY KEY, user_id bigint,
	token text, is_revoked boolean, expires_at timestamp);
CREATE TABLE emby_libraries (id bigint PRIMARY KEY, guid text, name text, is_enabled boolean);
CREATE TABLE emby_user_media_data (id bigint PRIMARY KEY, user_id bigint, item_id bigint,
	playback_position_ticks bigint, max_position_ticks bigint, play_count bigint,
	played boolean, is_favorite boolean, hide_from_resume boolean,
	last_played_at timestamptz, updated_at timestamptz);
CREATE TABLE emby_people (id bigint PRIMARY KEY, item_id bigint, name text, role text,
	image text, sort_order bigint, person_tmdb_id text);
CREATE TABLE emby_item_facets (id bigserial PRIMARY KEY, item_id bigint, kind text, value text);
` + latestTestItemsDDL + `;
ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS is_announced boolean NOT NULL DEFAULT false;
INSERT INTO web_users (id, username, is_active, is_staff) VALUES (1, 'u1', true, true);
INSERT INTO emby_libraries (id, guid, name, is_enabled) VALUES (10, 'lib-10', '剧', true);
INSERT INTO emby_items (id, guid, library_id, item_type, name, sort_name, series_id, season_number, episode_number, file_path, has_identity, is_announced, premiere_date, tmdb_id)
VALUES
	(100, 'g-series', 10, 'series', '测试剧', '测试剧', NULL, NULL, NULL, NULL, true, false, NULL, '100'),
	(101, 'g-ep1', 10, 'episode', '第1集', '测试剧', 100, 1, 1, '/mnt/x/s1e1.mkv', true, false, NULL, NULL),
	(102, 'announced:tmdb:999', 10, 'episode', '第2集', '测试剧', 100, 1, 2, NULL, true, true, now() + interval '20 days', '999'),
	(200, 'g-series2', 10, 'series', '只有占位行的剧', '只有占位行的剧', NULL, NULL, NULL, NULL, true, false, NULL, '200'),
	(201, 'announced:tmdb:1001', 10, 'episode', '第1集', '只有占位行的剧', 200, 1, 1, NULL, true, true, now() + interval '20 days', '1001');
`

func announcedReadAPIServer(t *testing.T) (*Server, *pgxpool.Pool, string) {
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
	if _, err := pool.Exec(ctx, announcedReadAPIDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	raw := "announced-token-1"
	sum := sha256.Sum256([]byte(raw))
	if _, err := pool.Exec(ctx, `INSERT INTO emby_api_tokens (user_id, token, is_revoked) VALUES (1, $1, false)`, hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("seed token: %v", err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return New(pool, cfg), pool, raw
}

// TestAnnouncedExcludedFromItems：货架/片库浏览（handleItems）排除占位行。
func TestAnnouncedExcludedFromItems(t *testing.T) {
	s, _, token := announcedReadAPIServer(t)
	req := httptest.NewRequest("GET", "/emby/Items?IncludeItemTypes=episode", nil)
	req.Header.Set("X-Emby-Token", token)
	rec := httptest.NewRecorder()
	s.handleItems(rec, req, nil)
	if rec.Code != 200 {
		t.Fatalf("Items = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "g-ep1") {
		t.Errorf("Items 缺真实集 g-ep1: %s", body)
	}
	if strings.Contains(body, "announced:tmdb:999") || strings.Contains(body, "announced:tmdb:1001") {
		t.Errorf("Items 含占位行: %s", body)
	}
}

// TestAnnouncedExcludedFromEpisodes：详情选集区（handleEpisodes）排除占位行。
func TestAnnouncedExcludedFromEpisodes(t *testing.T) {
	s, _, token := announcedReadAPIServer(t)
	req := httptest.NewRequest("GET", "/emby/Items/g-series/Episodes", nil)
	req.Header.Set("X-Emby-Token", token)
	rec := httptest.NewRecorder()
	s.handleEpisodes(rec, req, map[string]string{"id": "g-series"})
	if rec.Code != 200 {
		t.Fatalf("Episodes = %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "g-ep1") {
		t.Errorf("Episodes 缺真实集 g-ep1: %s", body)
	}
	if strings.Contains(body, "announced:tmdb:999") {
		t.Errorf("Episodes 含占位行: %s", body)
	}
}

// TestAnnouncedExcludedFromSearch：搜索排除占位行（按集名搜到占位行名应为空）。
func TestAnnouncedExcludedFromSearch(t *testing.T) {
	s, _, _ := announcedReadAPIServer(t)
	ctx := context.Background()
	user := &User{ID: 1, Username: "u1", IsActive: true, IsStaff: true}
	_, items, err := s.SearchSurface(ctx, user, "第2集", "", true)
	if err != nil {
		t.Fatalf("SearchSurface 第2集: %v", err)
	}
	for _, it := range items {
		if it.GUID == "announced:tmdb:999" {
			t.Errorf("搜索含占位行 announced:tmdb:999")
		}
	}
	if len(items) != 0 {
		t.Errorf("搜“第2集”得 %d 条, want 0（该名只属于占位行）", len(items))
	}
	_, items, err = s.SearchSurface(ctx, user, "第1集", "", true)
	if err != nil {
		t.Fatalf("SearchSurface 第1集: %v", err)
	}
	found := false
	for _, it := range items {
		if it.GUID == "g-ep1" {
			found = true
		}
		if it.GUID == "announced:tmdb:1001" {
			t.Errorf("搜“第1集”含占位行 announced:tmdb:1001")
		}
	}
	if !found {
		t.Errorf("搜“第1集”缺真实集 g-ep1，得 %d 条", len(items))
	}
}

// TestAnnouncedExcludedFromNextUnwatched：下一集排除占位行；只有占位行的剧不返回下一集。
func TestAnnouncedExcludedFromNextUnwatched(t *testing.T) {
	s, _, _ := announcedReadAPIServer(t)
	ctx := context.Background()
	out, err := s.nextUnwatchedEpisode(ctx, 1, []int64{100, 200})
	if err != nil {
		t.Fatalf("nextUnwatchedEpisode: %v", err)
	}
	ep, ok := out[100]
	if !ok || ep == nil {
		t.Fatalf("剧 100 无下一集，want S1E1")
	}
	if ep.GUID != "g-ep1" {
		t.Errorf("剧 100 下一集 = %s, want g-ep1（占位行不得当选）", ep.GUID)
	}
	if _, ok := out[200]; ok {
		t.Errorf("剧 200 返回了下一集（只有占位行，应无下一集）")
	}
}
