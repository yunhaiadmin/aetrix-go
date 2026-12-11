package dynamiclibrary

// 未播出集占位行（W5 / PR-2）动态库回归（真库，
// MB_TEST_DATABASE_URL 门控）：baseItemQuery 排除占位行。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const announcedDynlibDDL = `
DROP TABLE IF EXISTS emby_items;
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, item_type text, library_id bigint,
	tmdb_id text, imdb_id text, external_ids text,
	production_year bigint, community_rating double precision,
	date_added timestamptz, sort_name text, name text,
	file_path text, width bigint, genres text,
	has_identity boolean, is_hidden boolean NOT NULL DEFAULT false,
	merged_into_id bigint, deleted_at timestamptz,
	series_id bigint, season_number bigint, episode_number bigint,
	is_announced boolean NOT NULL DEFAULT false);
INSERT INTO emby_items (id, item_type, library_id, name, sort_name, series_id, season_number, episode_number, has_identity, is_announced)
VALUES
	(901, 'series', 1, '测试剧', '测试剧', NULL, NULL, NULL, true, false),
	(902, 'episode', 1, '第1集', '测试剧', 901, 1, 1, true, false),
	(903, 'episode', 1, '第2集', '测试剧', 901, 1, 2, true, true);
`

func TestBaseItemQuerySkipsAnnounced(t *testing.T) {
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
	if _, err := pool.Exec(ctx, announcedDynlibDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	r := &Runner{pool: pool}
	rows, err := r.baseItemQuery(ctx, &Rule{ContentTypes: []string{"episode"}}, []int64{1}, nil)
	if err != nil {
		t.Fatalf("baseItemQuery: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("baseItemQuery = %d 行, want 1（只留真实集）", len(rows))
	}
	if rows[0].ID != 902 {
		t.Errorf("baseItemQuery 行 id = %d, want 902", rows[0].ID)
	}
}
