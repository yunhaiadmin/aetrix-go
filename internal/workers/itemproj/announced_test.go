package itemproj

// 未播出集占位行（W5 / PR-2）剧集排序投影回归（真库，
// MB_TEST_DATABASE_URL 门控）：rebuildEpisodes 的候选查询排除
// 占位行，占位行不进 emby_episode_sort_projection。

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const announcedItemprojDDL = `
DROP TABLE IF EXISTS emby_items, emby_episode_sort_projection, emby_episode_projection_state;
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, library_id bigint, item_type text,
	name text, sort_name text, overview text,
	poster_path text, primary_image_url text, tmdb_id text,
	production_year bigint,
	series_id bigint, season_number bigint, episode_number bigint,
	has_identity boolean, is_hidden boolean NOT NULL DEFAULT false,
	merged_into_id bigint, deleted_at timestamptz,
	is_announced boolean NOT NULL DEFAULT false);
` + episodeTablesDDL + `
INSERT INTO emby_items (id, library_id, item_type, name, sort_name, series_id, season_number, episode_number, has_identity, is_hidden, is_announced)
VALUES
	(801, 1, 'series', '测试剧', '测试剧', NULL, NULL, NULL, true, false, false),
	(802, 1, 'episode', '第1集', '测试剧', 801, 1, 1, true, false, false),
	(803, 1, 'episode', '第2集', '测试剧', 801, 1, 2, true, false, true);
`

func TestRebuildEpisodesSkipsAnnounced(t *testing.T) {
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
	if _, err := pool.Exec(ctx, announcedItemprojDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	s := NewPgStore(pool)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	updated, _, err := s.rebuildEpisodes(ctx, tx, []int64{1}, map[int64]bool{1: false}, false, time.Now())
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("rebuildEpisodes: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if updated != 1 {
		t.Errorf("rebuildEpisodes updated = %d, want 1（只建真实集）", updated)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM emby_episode_sort_projection WHERE item_id = 803`).Scan(&n); err != nil {
		t.Fatalf("read proj 803: %v", err)
	}
	if n != 0 {
		t.Errorf("投影含占位行 803，want 0")
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM emby_episode_sort_projection WHERE item_id = 802`).Scan(&n); err != nil {
		t.Fatalf("read proj 802: %v", err)
	}
	if n != 1 {
		t.Errorf("投影缺真实集 802，want 1")
	}
}
