package mergeversions

// 未播出集占位行（W5 / PR-2）季折叠计数回归（真库，
// MB_TEST_DATABASE_URL 门控）：episodeCounts 不含占位行。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const announcedSeasonfoldDDL = `
DROP TABLE IF EXISTS emby_items;
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, item_type text,
	series_id bigint, season_number bigint, episode_number bigint,
	merged_into_id bigint, deleted_at timestamptz,
	is_announced boolean NOT NULL DEFAULT false);
INSERT INTO emby_items (id, item_type, series_id, season_number, episode_number, is_announced)
VALUES
	(1001, 'series', NULL, NULL, NULL, false),
	(1002, 'episode', 1001, 1, 1, false),
	(1003, 'episode', 1001, 1, 2, true);
`

func TestEpisodeCountsSkipsAnnounced(t *testing.T) {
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
	if _, err := pool.Exec(ctx, announcedSeasonfoldDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	r := &Runner{pool: pool}
	counts, err := r.episodeCounts(ctx, []int64{1001})
	if err != nil {
		t.Fatalf("episodeCounts: %v", err)
	}
	if counts[1001] != 1 {
		t.Errorf("episodeCounts(1001) = %d, want 1（占位行不计）", counts[1001])
	}
}
