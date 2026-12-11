package readapi

// 工程攻坚批 6b：/Items/Counts 物化聚合对拍（真库，
// MB_TEST_DATABASE_URL 门控）。物化口径与旧现算
// （computeCountsLegacy）在 gate/phase3/softDelete/scope
// 全组合、写路径变更（触发器同步）与空表下逐字段一致。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/countsagg"
)

const countsAggTestDDL = `
DROP TABLE IF EXISTS item_counts_agg, item_counts_groups CASCADE;
DROP FUNCTION IF EXISTS item_counts_sync_ins(), item_counts_sync_upd(),
	item_counts_sync_del(), item_counts_rebuild() CASCADE;
DROP TABLE IF EXISTS emby_items CASCADE;
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, item_type text, library_id bigint,
	is_hidden boolean NOT NULL DEFAULT false, deleted_at timestamptz,
	has_identity boolean, tmdb_id text, imdb_id text);
INSERT INTO emby_items (id, item_type, library_id, is_hidden, deleted_at, has_identity, tmdb_id, imdb_id) VALUES
	(1,  'movie',   10, false, NULL,  true,  '100',  NULL),
	(2,  'movie',   10, false, NULL,  true,  '100',  NULL),
	(3,  'movie',   20, false, NULL,  true,  '100',  NULL),
	(4,  'movie',   10, false, NULL,  true,  ' 200 ', NULL),
	(5,  'movie',   10, false, NULL,  true,  '',     'tt5'),
	(6,  'movie',   10, false, NULL,  true,  NULL,   'tt5'),
	(7,  'movie',   10, false, NULL,  true,  NULL,   NULL),
	(8,  'series',  10, false, NULL,  true,  '300',  NULL),
	(9,  'series',  10, false, NULL,  true,  '300',  NULL),
	(10, 'episode', 10, false, NULL,  true,  NULL,   NULL),
	(11, 'episode', 10, false, NULL,  false, NULL,   NULL),
	(12, 'season',  10, false, NULL,  NULL,  NULL,   NULL),
	(13, 'folder',  10, false, NULL,  NULL,  NULL,   NULL),
	(14, 'movie',   10, true,  NULL,  true,  '400',  NULL),
	(15, 'movie',   10, false, now(), true,  '500',  NULL),
	(16, 'movie',   10, false, NULL,  false, '600',  NULL),
	(17, 'movie',   NULL, false, NULL, true, '700',  NULL),
	(18, 'series',  20, false, NULL,  true,  NULL,   'tt18'),
	(19, 'movie',   20, false, NULL,  true,  '   ',  'tt19');
`

func countsAggTestServer(t *testing.T) (*Server, *pgxpool.Pool) {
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
	if _, err := pool.Exec(ctx, countsAggTestDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := countsagg.Ensure(ctx, pool); err != nil {
		t.Fatalf("ensure counts agg: %v", err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return New(pool, cfg), pool
}

func assertCountsEqual(t *testing.T, s *Server, stage string) {
	t.Helper()
	ctx := context.Background()
	scopes := map[string]idSet{
		"all": nil, "lib10": {10: true}, "lib10+20": {10: true, 20: true}, "empty": {},
	}
	for _, gate := range []bool{true, false} {
		for _, phase3 := range []bool{true, false} {
			for _, soft := range []bool{true, false} {
				s.gateShelf, s.gatePhase3, s.softDelete = gate, phase3, soft
				for name, allowed := range scopes {
					got, err := s.computeCounts(ctx, allowed)
					if err != nil {
						t.Fatalf("%s gate=%v phase3=%v soft=%v scope=%s agg err: %v",
							stage, gate, phase3, soft, name, err)
					}
					want, err := s.computeCountsLegacy(ctx, allowed)
					if err != nil {
						t.Fatalf("%s legacy err: %v", stage, err)
					}
					if got != want {
						t.Errorf("%s gate=%v phase3=%v soft=%v scope=%s: agg=%+v legacy=%+v",
							stage, gate, phase3, soft, name, got, want)
					}
				}
			}
		}
	}
}

func TestCountsAggMatchesLegacy(t *testing.T) {
	s, pool := countsAggTestServer(t)
	ctx := context.Background()
	assertCountsEqual(t, s, "seed")

	// 写路径变更：触发器同步后仍与现算一致。
	mutations := []string{
		`INSERT INTO emby_items (id,item_type,library_id,has_identity,tmdb_id)
		 VALUES (100,'movie',10,true,'100'), (101,'series',20,true,'300')`,
		`UPDATE emby_items SET tmdb_id='999' WHERE id=2`,
		`UPDATE emby_items SET is_hidden=true WHERE id=8`,
		`UPDATE emby_items SET deleted_at=now() WHERE id=3`,
		`UPDATE emby_items SET library_id=20 WHERE id=1`,
		`UPDATE emby_items SET has_identity=false WHERE id=4`,
		`UPDATE emby_items SET item_type='series' WHERE id=7`,
		`DELETE FROM emby_items WHERE id IN (5,10,17)`,
		`UPDATE emby_items SET tmdb_id=NULL, imdb_id='tt5' WHERE id=6`,
	}
	for i, q := range mutations {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("mutation %d: %v", i, err)
		}
		assertCountsEqual(t, s, "mutation")
	}

	// 空表：两边同为全零。
	if _, err := pool.Exec(ctx, `DELETE FROM emby_items`); err != nil {
		t.Fatalf("clear: %v", err)
	}
	assertCountsEqual(t, s, "empty")
}
