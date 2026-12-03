package biz

// 迁移后审计 R1 第一轮（2026-12-04）读侧 NULL 扫描硬化回归：
//   - R2：user_subscriptions.auto_renew 可空，scanSubscription
//     （accounts.go）与 scanSub（econ_ledger.go）曾扫进普通
//     bool——NULL 行整单 500（生产已实爆：账号卡读
//     auto_renew=NULL 回 500）。
//   - R4：emby_libraries.is_enabled/is_scanning/is_virtual/
//     cover_auto_regen 可空，scanLibRowFull 曾四列全普通 bool。
//   - R6：admin_auth.lockedLoginableSuperCount 把 is_active
//     扫进普通 bool，staff 行 is_active=NULL 时整个计数报错。
//
// 修法统一按 #99 模式：指针中转扫，NULL 按 Python falsy
// 语义落 false。不改查询列单、不动写侧。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）；测试
// schema 的目标列照生产设为可空、无默认。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func auditNullScanPool(t *testing.T, schema string) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, schema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

const auditSubSchema = `
	DROP TABLE IF EXISTS user_subscriptions;
	CREATE TABLE user_subscriptions (
		id bigint PRIMARY KEY, user_id bigint NOT NULL,
		plan_id bigint NOT NULL, realm_id bigint,
		start_date timestamp, end_date timestamp, status text,
		auto_renew boolean, created_at timestamp, updated_at timestamp);
	INSERT INTO user_subscriptions
		(id, user_id, plan_id, realm_id, start_date, end_date,
		 status, auto_renew, created_at, updated_at)
	VALUES (1, 1, 1, NULL, now(), now() + interval '30 days',
		'active', NULL, NULL, NULL);`

func TestScanSubscriptionNullAutoRenew(t *testing.T) {
	pool := auditNullScanPool(t, auditSubSchema)
	ctx := context.Background()
	row := pool.QueryRow(ctx,
		`SELECT `+subscriptionCols+` FROM user_subscriptions WHERE id = 1`)
	sub, err := scanSubscription(row)
	if err != nil {
		t.Fatalf("scanSubscription: %v（旧代码在此复现 can't scan NULL into *bool）", err)
	}
	if sub.AutoRenew {
		t.Errorf("AutoRenew = true, want false（NULL 按 Python falsy 落 false）")
	}
	if sub.Status != "active" {
		t.Errorf("Status = %q, want active", sub.Status)
	}
}

func TestScanSubNullAutoRenew(t *testing.T) {
	pool := auditNullScanPool(t, auditSubSchema)
	ctx := context.Background()
	row := pool.QueryRow(ctx,
		`SELECT `+subCols+` FROM user_subscriptions WHERE id = 1`)
	sub, err := scanSub(row)
	if err != nil {
		t.Fatalf("scanSub: %v（旧代码在此复现 can't scan NULL into *bool）", err)
	}
	if sub.AutoRenew {
		t.Errorf("AutoRenew = true, want false（NULL 按 Python falsy 落 false）")
	}
}

const auditLibSchema = `
	DROP TABLE IF EXISTS emby_libraries;
	CREATE TABLE emby_libraries (
		id bigint PRIMARY KEY, guid text, name text,
		collection_type text, kind text, paths text,
		storage_backends text, mount_ids text,
		is_enabled boolean, is_scanning boolean, scrape_policy text,
		is_virtual boolean, platform text, cover_path text,
		cover_template text, cover_title text, cover_subtitle text,
		cover_auto_regen boolean, cover_source text,
		cover_refresh_mode text, incremental_scan boolean,
		fs_watch boolean, merge_same boolean, enable_merge boolean,
		direct_play boolean, metadata_language text,
		poster_language text, poster_textless_first boolean,
		account_115_id bigint, last_scan_at timestamp,
		scan_status text, scan_error text, scan_stats text,
		scan_progress text, item_count bigint, realm_id bigint,
		node_id bigint, dynamic_rule text, refresh_stats text,
		last_refresh_at timestamp, last_refresh_status text,
		last_refresh_error text, next_refresh_at timestamp);
	INSERT INTO emby_libraries
		(id, guid, name, collection_type, kind,
		 is_enabled, is_scanning, is_virtual, cover_auto_regen,
		 item_count)
	VALUES (1, 'guid-1', '库一', 'movies', 'local',
		NULL, NULL, NULL, NULL, 5);`

func TestLoadLibFullNullFlags(t *testing.T) {
	pool := auditNullScanPool(t, auditLibSchema)
	ctx := context.Background()
	s := &Server{pool: pool}
	l, err := s.loadLibFull(ctx, pool, 1)
	if err != nil {
		t.Fatalf("loadLibFull: %v（旧代码在此复现 can't scan NULL into *bool）", err)
	}
	if l == nil {
		t.Fatal("loadLibFull: nil row")
	}
	if l.IsEnabled || l.IsScanning {
		t.Errorf("IsEnabled=%v IsScanning=%v, want both false（NULL falsy）",
			l.IsEnabled, l.IsScanning)
	}
}

// scanLibRowFull 直测（绕开 libColsFull 对 is_virtual /
// cover_auto_regen 的 COALESCE，直喂 NULL）：扫描器本体不许
// 依赖调用方列单兜底。
func TestScanLibRowFullNullFlagsRaw(t *testing.T) {
	pool := auditNullScanPool(t, auditLibSchema)
	ctx := context.Background()
	rows, err := pool.Query(ctx,
		`SELECT id, guid, name, collection_type, COALESCE(kind,'local'), paths,
			storage_backends, mount_ids, is_enabled, is_scanning, scrape_policy,
			is_virtual, platform, cover_path, cover_template,
			cover_title, cover_subtitle, cover_auto_regen,
			cover_source, cover_refresh_mode, incremental_scan, fs_watch, merge_same,
			enable_merge, direct_play, metadata_language, poster_language,
			poster_textless_first, account_115_id, last_scan_at, scan_status,
			scan_error, scan_stats, scan_progress, COALESCE(item_count,0), realm_id,
			node_id, dynamic_rule, refresh_stats, last_refresh_at,
			last_refresh_status, last_refresh_error, next_refresh_at
		 FROM emby_libraries WHERE id = 1`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("no row: %v", rows.Err())
	}
	l, err := scanLibRowFull(rows)
	if err != nil {
		t.Fatalf("scanLibRowFull: %v（旧代码在此复现 can't scan NULL into *bool）", err)
	}
	if l.IsEnabled || l.IsScanning || l.IsVirtual || l.CoverAutoRegen {
		t.Errorf("flags = %v/%v/%v/%v, want all false（NULL falsy）",
			l.IsEnabled, l.IsScanning, l.IsVirtual, l.CoverAutoRegen)
	}
}

const auditWebUsersSchema = `
	DROP TABLE IF EXISTS web_users;
	CREATE TABLE web_users (
		id bigint PRIMARY KEY, username text, is_active boolean,
		is_staff boolean, admin_role text);
	INSERT INTO web_users (id, username, is_active, is_staff, admin_role) VALUES
		(1, 'nullsuper', NULL, true, 'super'),
		(2, 'goodsuper', true, true, 'super'),
		(3, 'offsuper',  false, true, 'super'),
		(4, 'notstaff',  true, false, 'super');`

func TestLockedLoginableSuperCountNullActive(t *testing.T) {
	pool := auditNullScanPool(t, auditWebUsersSchema)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	n, err := lockedLoginableSuperCount(ctx, tx)
	if err != nil {
		t.Fatalf("lockedLoginableSuperCount: %v（旧代码在此复现 can't scan NULL into *bool）", err)
	}
	if n != 1 {
		t.Errorf("count = %d, want 1（仅 goodsuper；NULL 按 falsy 不计）", n)
	}
}
