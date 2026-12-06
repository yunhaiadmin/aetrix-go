package enrich

// 播出平台治本（2026-12-07）存量回填通道回归：
// StudiosBackfillRecovery 把「有 tmdb_id、studios 为空」的
// done 条目按 id 水位分批翻回 pending。水位语义是本通道的
// 防烧配额命门，在此钉住：
//   - 开关 enrich_studios_backfill 关（缺省）时纹丝不动；
//   - 开后只翻候选（movie/series、done、未删未合并、未锁定
//     未解绑、有 tmdb_id、studios 空），优先级 -10；
//   - 水位只前进：已翻/不合条件/水位之下的条目不重复翻，
//     TMDB 无公司的条目也只会被翻一次；
//   - 水位之后新出现的候选下一轮能接上。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// l061_test 同口径。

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

const studiosBackfillDDL = `
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, name text, production_year bigint,
	item_type text, enrich_status text, enrich_attempts bigint DEFAULT 0,
	enrich_next_retry_at timestamptz, enrich_priority bigint DEFAULT 0,
	deleted_at timestamptz, merged_into_id bigint,
	metadata_locked boolean, manual_unbound boolean,
	tmdb_id text, studios text);
INSERT INTO emby_items
	(id, name, production_year, item_type, enrich_status, tmdb_id, studios, metadata_locked, manual_unbound, deleted_at)
VALUES
	(201, '候选电影', 2020, 'movie', 'done', '111', NULL, false, false, NULL),
	(202, '候选剧集', 2021, 'series', 'done', '222', '', false, false, NULL),
	(203, '已有公司', 2020, 'movie', 'done', '333', 'Paramount', false, false, NULL),
	(204, '无tmdb', 2020, 'movie', 'done', NULL, NULL, false, false, NULL),
	(205, '锁定条目', 2020, 'movie', 'done', '555', NULL, true, false, NULL),
	(206, '单集不入', 2020, 'episode', 'done', '666', NULL, false, false, NULL),
	(207, '已在队列', 2020, 'movie', 'pending', '777', NULL, false, false, NULL),
	(208, '已合并副本', 2020, 'movie', 'done', '888', NULL, false, false, NULL),
	(209, '已软删', 2020, 'movie', 'done', '999', NULL, false, false, now());
UPDATE emby_items SET merged_into_id = 201 WHERE id = 208;`

func studiosBackfillEnv(t *testing.T, pool *pgxpool.Pool) *Env {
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

func itemStatus(t *testing.T, pool *pgxpool.Pool, id int64) (string, int64) {
	t.Helper()
	var status string
	var prio int64
	err := pool.QueryRow(context.Background(),
		`SELECT enrich_status, enrich_priority FROM emby_items WHERE id = $1`, id).
		Scan(&status, &prio)
	if err != nil {
		t.Fatalf("read item %d: %v", id, err)
	}
	return status, prio
}

func TestStudiosBackfillRecovery(t *testing.T) {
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
	if _, err := pool.Exec(ctx, studiosBackfillDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// 开关关（缺省）：纹丝不动，水位不建。
	env := studiosBackfillEnv(t, pool)
	if n := env.StudiosBackfillRecovery(ctx); n != 0 {
		t.Fatalf("开关关时翻了 %d 条, want 0", n)
	}
	if st, _ := itemStatus(t, pool, 201); st != "done" {
		t.Fatalf("开关关时 201 状态 = %s, want done", st)
	}

	// 开关开：只翻 201/202，水位推到 202。
	if _, err := pool.Exec(ctx, `
		INSERT INTO system_configs (key, value) VALUES ('enrich_studios_backfill', '1')`); err != nil {
		t.Fatalf("open flag: %v", err)
	}
	env = studiosBackfillEnv(t, pool)
	if n := env.StudiosBackfillRecovery(ctx); n != 2 {
		t.Fatalf("首轮翻 %d 条, want 2（201/202）", n)
	}
	for _, id := range []int64{201, 202} {
		st, prio := itemStatus(t, pool, id)
		if st != "pending" || prio != -10 {
			t.Errorf("条目 %d = %s/%d, want pending/-10", id, st, prio)
		}
	}
	for _, id := range []int64{203, 204, 205, 206, 207, 208, 209} {
		want := "done"
		if id == 207 {
			want = "pending"
		}
		if st, _ := itemStatus(t, pool, id); st != want {
			t.Errorf("条目 %d 状态 = %s, want %s（非候选不许动）", id, st, want)
		}
	}
	sys := workers.NewSysConfig(pool)
	wm, err := sys.Get(ctx, studiosBackfillKey, "")
	if err != nil || wm != "202" {
		t.Fatalf("水位 = %q, %v；want 202", wm, err)
	}

	// 再跑一轮：水位之下不重翻、无新候选时归零。
	env = studiosBackfillEnv(t, pool)
	if n := env.StudiosBackfillRecovery(ctx); n != 0 {
		t.Fatalf("第二轮翻 %d 条, want 0（不许重复翻烧配额）", n)
	}

	// 水位之后新增候选：下一轮接上，水位继续前进。
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, name, production_year, item_type, enrich_status, tmdb_id, studios)
		VALUES (210, '新增候选', 2022, 'movie', 'done', '1010', NULL)`); err != nil {
		t.Fatalf("insert 210: %v", err)
	}
	env = studiosBackfillEnv(t, pool)
	if n := env.StudiosBackfillRecovery(ctx); n != 1 {
		t.Fatalf("第三轮翻 %d 条, want 1（210）", n)
	}
	if st, _ := itemStatus(t, pool, 210); st != "pending" {
		t.Fatalf("210 状态 = %s, want pending", st)
	}
	if wm, _ := sys.Get(ctx, studiosBackfillKey, ""); wm != "210" {
		t.Fatalf("水位 = %q, want 210", wm)
	}
}
