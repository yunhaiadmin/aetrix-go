package biz

// 设备 locked NULL 回归（L-056，2026-12-03 生产实测）：
// Go 设备登记 INSERT 漏写 locked 列，生产 user_devices.locked
// 可空无默认 → 新设备行落 NULL；scanDevice 把 locked 扫进
// 普通 bool，NULL 即整行扫失败 → 设备列表端点对受影响用户
// 500（`can't scan into dest[6] (col: locked): cannot scan NULL
// into *bool`）。
//
// 修法：
//   - 写入侧：registerDevice INSERT 显式写 locked=false；
//   - 读侧硬化：scanDevice 与 listActiveSessions 的 web 会话
//     扫描指针中转，NULL 按 Python falsy 语义落 false。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。
// 测试 schema 的 user_devices.locked / user_web_sessions.locked
// 照生产设为可空、无默认——带默认值就种不出存量 NULL 行。

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/acctsec"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

const deviceLockedNullSchema = `
	DROP TABLE IF EXISTS user_web_sessions;
	DROP TABLE IF EXISTS user_devices;
	DROP TABLE IF EXISTS web_users;
	CREATE TABLE web_users (
		id bigint PRIMARY KEY, username text NOT NULL);
	CREATE TABLE user_devices (
		id bigserial PRIMARY KEY, user_id bigint NOT NULL,
		device_id text NOT NULL, name text, client text,
		app_version text, ip text,
		is_blocked boolean, locked boolean,
		first_seen_at timestamp, last_seen_at timestamp);
	CREATE TABLE user_web_sessions (
		id bigserial PRIMARY KEY, user_id bigint NOT NULL,
		fid text, display_name text, user_agent text, ip text,
		created_at timestamp, last_seen_at timestamp,
		expires_at timestamp, token_version bigint, locked boolean);`

func deviceLockedNullSetup(t *testing.T) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, deviceLockedNullSchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	// 生产同款存量脏行：locked NULL（登记 INSERT 漏列落下），
	// is_blocked 显式 false。
	if _, err := pool.Exec(ctx, `
		INSERT INTO web_users (id, username) VALUES (1, 'u1');
		INSERT INTO user_devices (user_id, device_id, name, client,
			app_version, ip, is_blocked, locked)
			VALUES (1, 'dev-null-locked', 'Rex', 'Rex', '1.0.2',
				'1.2.3.4', false, NULL);
		INSERT INTO user_web_sessions (user_id, fid, display_name,
			user_agent, ip, locked)
			VALUES (1, 'sess1', 'Chrome', 'Mozilla', '1.2.3.4', NULL);`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return pool
}

func TestListDevicesNullLocked(t *testing.T) {
	pool := deviceLockedNullSetup(t)
	ctx := context.Background()
	s := &Server{pool: pool}
	devs, err := s.listDevices(ctx, pool, 1)
	if err != nil {
		t.Fatalf("listDevices: %v（旧代码在此复现生产 500 同款 scan 错误）", err)
	}
	if len(devs) != 1 {
		t.Fatalf("listDevices: got %d devices, want 1", len(devs))
	}
	if devs[0].Locked {
		t.Errorf("Locked = true, want false（NULL 按 Python falsy 落 false）")
	}
	if devs[0].IsBlocked {
		t.Errorf("IsBlocked = true, want false")
	}
	if devs[0].DeviceID != "dev-null-locked" {
		t.Errorf("DeviceID = %q, want dev-null-locked", devs[0].DeviceID)
	}
}

func TestListActiveSessionsNullLocked(t *testing.T) {
	pool := deviceLockedNullSetup(t)
	ctx := context.Background()
	// listActiveSessions 经 pruneStaleWebSessions 查家族吊销：
	// validator 须就绪（缺表时 IsFamilyRevoked 回错、会话按
	// 未吊销处理，不影响 locked 断言）。
	s := &Server{pool: pool,
		acctsec: acctsec.New(acctsec.Deps{Pool: pool, Secret: []byte("test-secret")}),
		validator: &webauth.Validator{Secret: []byte("test-secret"), Pool: pool,
			Log: slog.Default(), RevokedJTI: webauth.NewRevokedSet(),
			RevokedFam: webauth.NewRevokedSet()}}
	out := s.listActiveSessions(ctx, &fullUser{webUser: webUser{ID: 1}})
	if out == nil {
		t.Fatal("listActiveSessions: nil")
	}
	raw, ok := out.Get("items")
	if !ok {
		t.Fatal("listActiveSessions: 无 items 键")
	}
	items, ok := raw.([]any)
	if !ok {
		t.Fatalf("listActiveSessions: items 类型 %T, want []any", raw)
	}
	// web 会话 1 条（locked NULL）＋ 设备 1 条（locked NULL）。
	if len(items) != 2 {
		t.Fatalf("listActiveSessions: got %d items, want 2", len(items))
	}
	for _, it := range items {
		obj, ok := it.(*PyObj)
		if !ok {
			t.Fatalf("item 类型 %T, want *PyObj", it)
		}
		locked, _ := obj.Vals["locked"].(bool)
		if locked {
			t.Errorf("item %v: locked = true, want false（NULL 按 Python falsy 落 false）",
				obj.Vals["id"])
		}
	}
}
