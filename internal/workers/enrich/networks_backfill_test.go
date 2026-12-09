package enrich

// 播出平台 PR-2（2026-12-09）存量回填通道回归：
// NetworksBackfillRecovery 把「有 tmdb_id、networks 为空」的
// done 剧按 id 水位分批翻回 pending。水位语义与 studios 通道
// 同口径：
//   - 开关 enrich_networks_backfill 关（缺省）时纹丝不动；
//   - 开后只翻候选（series、done、未删未合并、未锁定
//     未解绑、有 tmdb_id、networks 空），优先级 -10；
//   - 电影永不翻（电影详情天生无 networks，翻了也白跑）；
//   - 水位只前进：已翻/不合条件/水位之下的条目不重复翻，
//     TMDB 无网络的条目也只会被翻一次；
//   - 水位之后新出现的候选下一轮能接上。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// studios_backfill_test.go 同口径。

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

const networksBackfillDDL = `
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, name text, production_year bigint,
	item_type text, enrich_status text, enrich_attempts bigint DEFAULT 0,
	enrich_next_retry_at timestamptz, enrich_priority bigint DEFAULT 0,
	deleted_at timestamptz, merged_into_id bigint,
	metadata_locked boolean, manual_unbound boolean,
	tmdb_id text, studios text, networks text);
INSERT INTO emby_items
	(id, name, production_year, item_type, enrich_status, tmdb_id, studios, networks, metadata_locked, manual_unbound, deleted_at)
VALUES
	(301, '候选剧集', 2021, 'series', 'done', '111', 'Paramount', NULL, false, false, NULL),
	(302, '候选剧集空串', 2021, 'series', 'done', '222', 'Paramount', '', false, false, NULL),
	(303, '电影不入', 2020, 'movie', 'done', '333', 'Paramount', NULL, false, false, NULL),
	(304, '已有网络', 2020, 'series', 'done', '444', 'Paramount', 'HBO', false, false, NULL),
	(305, '无tmdb', 2020, 'series', 'done', NULL, 'Paramount', NULL, false, false, NULL),
	(306, '锁定条目', 2020, 'series', 'done', '666', 'Paramount', NULL, true, false, NULL),
	(307, '单集不入', 2020, 'episode', 'done', '777', 'Paramount', NULL, false, false, NULL),
	(308, '已在队列', 2020, 'series', 'pending', '888', 'Paramount', NULL, false, false, NULL),
	(309, '已合并副本', 2020, 'series', 'done', '999', 'Paramount', NULL, false, false, NULL),
	(310, '已软删', 2020, 'series', 'done', '1000', 'Paramount', NULL, false, false, now());
UPDATE emby_items SET merged_into_id = 301 WHERE id = 309;`

func networksBackfillEnv(t *testing.T, pool *pgxpool.Pool) *Env {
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

func TestNetworksBackfillRecovery(t *testing.T) {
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
	if _, err := pool.Exec(ctx, networksBackfillDDL); err != nil {
		t.Fatalf("setup: %v", err)
	}

	// 开关关（缺省）：纹丝不动，水位不建。
	env := networksBackfillEnv(t, pool)
	if n := env.NetworksBackfillRecovery(ctx); n != 0 {
		t.Fatalf("开关关时翻了 %d 条, want 0", n)
	}
	if st, _ := itemStatus(t, pool, 301); st != "done" {
		t.Fatalf("开关关时 301 状态 = %s, want done", st)
	}

	// 开关开：只翻 301/302（仅剧），水位推到 302。
	if _, err := pool.Exec(ctx, `
		INSERT INTO system_configs (key, value) VALUES ('enrich_networks_backfill', '1')`); err != nil {
		t.Fatalf("open flag: %v", err)
	}
	env = networksBackfillEnv(t, pool)
	if n := env.NetworksBackfillRecovery(ctx); n != 2 {
		t.Fatalf("首轮翻 %d 条, want 2（301/302）", n)
	}
	for _, id := range []int64{301, 302} {
		st, prio := itemStatus(t, pool, id)
		if st != "pending" || prio != -10 {
			t.Errorf("条目 %d = %s/%d, want pending/-10", id, st, prio)
		}
	}
	for _, id := range []int64{303, 304, 305, 306, 307, 308, 309, 310} {
		want := "done"
		if id == 308 {
			want = "pending"
		}
		if st, _ := itemStatus(t, pool, id); st != want {
			t.Errorf("条目 %d 状态 = %s, want %s（非候选不许动）", id, st, want)
		}
	}
	sys := workers.NewSysConfig(pool)
	wm, err := sys.Get(ctx, networksBackfillKey, "")
	if err != nil || wm != "302" {
		t.Fatalf("水位 = %q, %v；want 302", wm, err)
	}

	// 再跑一轮：水位之下不重翻、无新候选时归零。
	env = networksBackfillEnv(t, pool)
	if n := env.NetworksBackfillRecovery(ctx); n != 0 {
		t.Fatalf("第二轮翻 %d 条, want 0（不许重复翻烧配额）", n)
	}

	// 水位之后新增候选：下一轮接上，水位继续前进。
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_items (id, name, production_year, item_type, enrich_status, tmdb_id, studios, networks)
		VALUES (311, '新增候选剧', 2022, 'series', 'done', '1011', 'Paramount', NULL)`); err != nil {
		t.Fatalf("insert 311: %v", err)
	}
	env = networksBackfillEnv(t, pool)
	if n := env.NetworksBackfillRecovery(ctx); n != 1 {
		t.Fatalf("第三轮翻 %d 条, want 1（311）", n)
	}
	if st, _ := itemStatus(t, pool, 311); st != "pending" {
		t.Fatalf("311 状态 = %s, want pending", st)
	}
	if wm, _ := sys.Get(ctx, networksBackfillKey, ""); wm != "311" {
		t.Fatalf("水位 = %q, want 311", wm)
	}
}
