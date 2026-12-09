package enrich

// 播出平台 PR-3（2026-12-09）厂牌 logo 存量回填通道回归：
// LogosBackfillRecovery 把「有 tmdb_id、logo 空」的 done 条目
// 按 id 水位分批翻回 pending。水位语义与 studios/networks 通道
// 同口径：
//   - 开关 enrich_logos_backfill 关（缺省）时纹丝不动；
//   - 开后只翻候选（movie/series、done、未删未合并、未锁定
//     未解绑、有 tmdb_id，且 studios_logos 空、或剧的
//     networks_logos 空），优先级 -10；
//   - 电影只认 studios_logos（电影详情天生无 networks 字段）；
//   - 水位只前进：已翻/不合条件/水位之下的条目不重复翻，
//     TMDB 无 logo 的条目也只会被翻一次；
//   - 水位之后新出现的候选下一轮能接上。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// networks_backfill_test.go 同口径。

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

const logosBackfillDDL = `
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, name text, production_year bigint,
	item_type text, enrich_status text, enrich_attempts bigint DEFAULT 0,
	enrich_next_retry_at timestamptz, enrich_priority bigint DEFAULT 0,
	deleted_at timestamptz, merged_into_id bigint,
	metadata_locked boolean, manual_unbound boolean,
	tmdb_id text, studios text, networks text,
	studios_logos text, networks_logos text);
INSERT INTO emby_items
	(id, name, production_year, item_type, enrich_status, tmdb_id, studios, networks, studios_logos, networks_logos, metadata_locked, manual_unbound, deleted_at)
VALUES
	(401, '电影缺studio logo', 2021, 'movie', 'done', '111', 'Paramount', NULL, NULL, NULL, false, false, NULL),
	(402, '剧只缺network logo', 2021, 'series', 'done', '222', 'Paramount', 'HBO', '/para.png', NULL, false, false, NULL),
	(403, '剧两logo都缺', 2021, 'series', 'done', '333', 'Paramount', 'HBO', NULL, NULL, false, false, NULL),
	(404, '电影network logo空不算', 2020, 'movie', 'done', '444', 'Paramount', NULL, '/para.png', NULL, false, false, NULL),
	(405, 'logo已齐', 2020, 'series', 'done', '555', 'Paramount', 'HBO', '/para.png', '/hbo.png', false, false, NULL),
	(406, '无tmdb', 2020, 'series', 'done', NULL, 'Paramount', 'HBO', NULL, NULL, false, false, NULL),
	(407, '锁定条目', 2020, 'series', 'done', '777', 'Paramount', 'HBO', NULL, NULL, true, false, NULL),
	(408, '单集不入', 2020, 'episode', 'done', '888', 'Paramount', NULL, NULL, NULL, false, false, NULL),
	(409, '已在队列', 2020, 'series', 'pending', '999', 'Paramount', 'HBO', NULL, NULL, false, false, NULL),
	(410, '已合并副本', 2020, 'series', 'done', '1000', 'Paramount', 'HBO', NULL, NULL, false, false, NULL),
	(411, '已软删', 2020, 'series', 'done', '1001', 'Paramount', 'HBO', NULL, NULL, false, false, now());
UPDATE emby_items SET merged_into_id = 401 WHERE id = 410;`

func logosBackfillEnv(t *testing.T, pool *pgxpool.Pool) *Env {
	t.Helper()
	sys := workers.NewSysConfig(pool)
	return &Env{
		Pool:   pool,
		Sys:    sys,
		Tuning: NewTuning(sys),
		TMDB:   &tmdb.Client{},
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestLogosBackfillRecovery(t *testing.T) {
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
	if _, err := pool.Exec(ctx, logosBackfillDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// 开关关（缺省）：纹丝不动，水位不建。
	env := logosBackfillEnv(t, pool)
	if n := env.LogosBackfillRecovery(ctx); n != 0 {
		t.Fatalf("开关关时翻了 %d 条, want 0", n)
	}
	if st, _ := itemStatus(t, pool, 401); st != "done" {
		t.Fatalf("开关关时 401 状态 = %s, want done", st)
	}

	// 开关开：只翻 401/402/403，水位推到 403。
	if _, err := pool.Exec(ctx, `
		INSERT INTO system_configs (key, value) VALUES ('enrich_logos_backfill', '1')`); err != nil {
		t.Fatalf("open flag: %v", err)
	}
	env = logosBackfillEnv(t, pool)
	if n := env.LogosBackfillRecovery(ctx); n != 3 {
		t.Fatalf("首轮翻 %d 条, want 3（401/402/403）", n)
	}
	for _, id := range []int64{401, 402, 403} {
		st, prio := itemStatus(t, pool, id)
		if st != "pending" || prio != -10 {
			t.Errorf("条目 %d = %s/%d, want pending/-10", id, st, prio)
		}
	}
	for _, id := range []int64{404, 405, 406, 407, 408, 409, 410, 411} {
		want := "done"
		if id == 409 {
			want = "pending"
		}
		if st, _ := itemStatus(t, pool, id); st != want {
			t.Errorf("条目 %d 状态 = %s, want %s（非候选不许动）", id, st, want)
		}
	}
	sys := workers.NewSysConfig(pool)
	wm, err := sys.Get(ctx, logosBackfillKey, "")
	if err != nil || wm != "403" {
		t.Fatalf("水位 = %q, %v；want 403", wm, err)
	}

	// 再跑一轮：水位之下不重翻、无新候选时归零。
	env = logosBackfillEnv(t, pool)
	if n := env.LogosBackfillRecovery(ctx); n != 0 {
		t.Fatalf("第二轮翻 %d 条, want 0（不许重复翻烧配额）", n)
	}

	// 水位之后新增候选：下一轮接上，水位继续前进。
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, name, production_year, item_type, enrich_status, tmdb_id, studios, networks, studios_logos, networks_logos)
		VALUES (412, '新增候选电影', 2022, 'movie', 'done', '1012', 'Paramount', NULL, NULL, NULL)`); err != nil {
		t.Fatalf("insert 412: %v", err)
	}
	env = logosBackfillEnv(t, pool)
	if n := env.LogosBackfillRecovery(ctx); n != 1 {
		t.Fatalf("第三轮翻 %d 条, want 1（412）", n)
	}
	if st, _ := itemStatus(t, pool, 412); st != "pending" {
		t.Fatalf("412 状态 = %s, want pending", st)
	}
	if wm, _ := sys.Get(ctx, logosBackfillKey, ""); wm != "412" {
		t.Fatalf("水位 = %q, want 412", wm)
	}
}
