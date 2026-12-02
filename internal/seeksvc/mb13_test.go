package seeksvc

// MB-13 回归（深挖报告 go-port-missed-behaviors-20261202）：
// seeksvc 的 ensureDefaultRealm 与 ensureRealmLines 插入
// server_realms / server_realm_lines 时漏写 created_at /
// updated_at（Python ORM default/onupdate；biz 建服路径已写全）。
// 真库自证：MB_TEST_DATABASE_URL 未设时跳过。

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMB13SeeksvcRealmAndLineTimestamps(t *testing.T) {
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
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS server_realm_lines;
		DROP TABLE IF EXISTS server_realms;
		DROP TABLE IF EXISTS system_configs;
		CREATE TABLE system_configs (
			key text PRIMARY KEY, value text, description text,
			updated_at timestamp DEFAULT now());
		CREATE TABLE server_realms (
			id bigserial PRIMARY KEY, name text, slug text, url text,
			description text, allow_download boolean, is_active boolean,
			sort_order bigint, created_at timestamp, updated_at timestamp);
		CREATE TABLE server_realm_lines (
			id bigserial PRIMARY KEY, realm_id bigint, name text,
			url text, category text, quota_bytes bigint,
			usage_offset_bytes bigint, period_started_at timestamp,
			sort_order bigint, is_active boolean,
			created_at timestamp, updated_at timestamp);`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	svc := New(Deps{Pool: pool, Log: slog.Default()})
	realm, err := svc.ensureDefaultRealm(ctx, pool)
	if err != nil {
		t.Fatalf("ensureDefaultRealm: %v", err)
	}
	var ca, ua *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT created_at, updated_at FROM server_realms WHERE id = $1`,
		realm.ID).Scan(&ca, &ua); err != nil {
		t.Fatal(err)
	}
	if ca == nil || ua == nil {
		t.Fatalf("默认服 created_at/updated_at 应非 NULL（MB-13），实得 %v / %v", ca, ua)
	}
	// 线路：另建一个带 URL 的服，走 ensureRealmLines 生成主线路。
	var rid int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO server_realms (name, slug, url, is_active, sort_order, created_at, updated_at)
		VALUES ('二服', 'second', 'https://media.aetrix.love', true, 1, now(), now())
		RETURNING id`).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	lines, err := svc.ensureRealmLines(ctx, &RealmRow{ID: rid, URL: "https://media.aetrix.love"})
	if err != nil {
		t.Fatalf("ensureRealmLines: %v", err)
	}
	if len(lines) != 1 {
		t.Fatalf("应生成 1 条主线路，实得 %d", len(lines))
	}
	var lca, lua *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT created_at, updated_at FROM server_realm_lines WHERE realm_id = $1`,
		rid).Scan(&lca, &lua); err != nil {
		t.Fatal(err)
	}
	if lca == nil || lua == nil {
		t.Fatalf("主线路 created_at/updated_at 应非 NULL（MB-13），实得 %v / %v", lca, lua)
	}
}
