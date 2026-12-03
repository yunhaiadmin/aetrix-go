package proto

// 设备登记 INSERT 漏 locked 列回归（L-056，2026-12-03 生产实测）：
// registerDevice 的 INSERT 列单无 locked，而生产
// user_devices.locked 可空无默认 → 新设备行落 NULL，读侧
// scanDevice 扫 NULL 即炸、设备列表端点 500。
// 修法：INSERT 列单加 locked、值加 false（与同语句
// is_blocked=false 同口径，对齐 Python ORM default=False）。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。
// 测试 schema 的 user_devices.locked 照生产设为可空、无默认——
// 带默认值会把漏列掩过去（#96 教训）。

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRegisterDeviceInsertLockedFalse(t *testing.T) {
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
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS user_devices;
		CREATE TABLE user_devices (
			id bigserial PRIMARY KEY, user_id bigint NOT NULL,
			device_id text NOT NULL, name text, client text,
			app_version text, ip text,
			is_blocked boolean, locked boolean,
			first_seen_at timestamp, last_seen_at timestamp);`); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	s := &Server{pool: pool}
	if err := s.registerDevice(ctx, 1, false,
		"dev-new", "Rex", "Rex", "1.0.2", "1.2.3.4"); err != nil {
		t.Fatalf("registerDevice: %v", err)
	}
	var locked *bool
	var isBlocked *bool
	if err := pool.QueryRow(ctx,
		`SELECT locked, is_blocked FROM user_devices
		 WHERE user_id = $1 AND device_id = $2`, 1, "dev-new",
	).Scan(&locked, &isBlocked); err != nil {
		t.Fatal(err)
	}
	if locked == nil {
		t.Fatal("locked = NULL, want false（INSERT 漏列未补）")
	}
	if *locked {
		t.Errorf("locked = true, want false")
	}
	if isBlocked == nil || *isBlocked {
		t.Errorf("is_blocked = %v, want false", isBlocked)
	}
}

// 设备存在性检查扫 is_blocked 回归（L-056 同族，#99 追加）：
// registerDevice 开头的存在性检查曾把 is_blocked 扫进普通 bool，
// 存量行 is_blocked 为 NULL 时 pgx 扫描报错、用户重登录登记设备
// 整单失败。修法：指针中转扫，NULL 按 Python falsy 落 false
// （未封禁，照常走更新分支）；is_blocked=true 的拦截语义不变。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）；schema 的
// is_blocked 照生产设为可空、无默认。
func TestRegisterDeviceNullIsBlocked(t *testing.T) {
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
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS user_devices;
		CREATE TABLE user_devices (
			id bigserial PRIMARY KEY, user_id bigint NOT NULL,
			device_id text NOT NULL, name text, client text,
			app_version text, ip text,
			is_blocked boolean, locked boolean,
			first_seen_at timestamp, last_seen_at timestamp);
		INSERT INTO user_devices
			(user_id, device_id, name, client, app_version, ip,
			 is_blocked, locked, first_seen_at, last_seen_at)
		 VALUES (1, 'dev-null-blocked', 'Rex', 'Rex', '1.0.2', '1.2.3.4',
			 NULL, false, now(), now()),
			(1, 'dev-really-blocked', 'Rex', 'Rex', '1.0.2', '1.2.3.4',
			 true, false, now(), now());`); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	s := &Server{pool: pool}
	// NULL 行：不该报错，照常更新登记（走已存在分支）。
	if err := s.registerDevice(ctx, 1, false,
		"dev-null-blocked", "Rex", "Rex", "1.0.3", "1.2.3.4"); err != nil {
		t.Fatalf("registerDevice(is_blocked=NULL): %v", err)
	}
	// true 行：拦截语义不变，仍回 deviceLimitError。
	err = s.registerDevice(ctx, 1, false,
		"dev-really-blocked", "Rex", "Rex", "1.0.3", "1.2.3.4")
	var limitErr *deviceLimitError
	if !errors.As(err, &limitErr) {
		t.Fatalf("registerDevice(is_blocked=true) = %v, want deviceLimitError", err)
	}
}
