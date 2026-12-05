package biz

// single_realm_test.go 单服收口契约（2026-12）：
//   - 建服 / 改名 / 删服 / 切换当前服四个写接口恒 410 下线；
//   - 「当前服」解析恒回默认服（DefaultRealmID），哪怕库里还留着
//     多服时代的 active_realm_id 配置指向另一个服——订阅等主链
//     的作用域口径因此恒落在默认服上，行为与单服生产一致。
//
// 真库以 MB_TEST_DATABASE_URL 门控（未设 skip），schema 在
// censusPool 基座上按 handler 实际查询的列补齐。

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// singleRealmPool 在 censusPool 基座上补齐服面要碰的表与列，并
// 种入默认服一行（id=1）。
func singleRealmPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := censusPool(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `
		ALTER TABLE server_realms ADD COLUMN IF NOT EXISTS slug text;
		ALTER TABLE server_realms ADD COLUMN IF NOT EXISTS url text;
		ALTER TABLE server_realms ADD COLUMN IF NOT EXISTS description text;
		ALTER TABLE server_realms ADD COLUMN IF NOT EXISTS allow_download boolean;
		ALTER TABLE server_realms ADD COLUMN IF NOT EXISTS is_active boolean;
		ALTER TABLE server_realms ADD COLUMN IF NOT EXISTS sort_order bigint;
		ALTER TABLE server_realms ADD COLUMN IF NOT EXISTS created_at timestamp;
		ALTER TABLE server_realms ADD COLUMN IF NOT EXISTS updated_at timestamp;
		ALTER TABLE subscription_plans ADD COLUMN IF NOT EXISTS realm_id bigint;
		DROP TABLE IF EXISTS emby_libraries, emby_items, storage_mounts,
			remote_servers, server_realm_lines, line_traffic_usage_daily CASCADE;
		CREATE TABLE emby_libraries (id bigint PRIMARY KEY,
			realm_id bigint, is_enabled boolean);
		CREATE TABLE emby_items (id bigint PRIMARY KEY,
			library_id bigint, merged_into_id bigint, deleted_at timestamp);
		CREATE TABLE storage_mounts (id bigint PRIMARY KEY, realm_id bigint);
		CREATE TABLE remote_servers (id bigint PRIMARY KEY,
			realm_id bigint, kind text, name text, url text, node_key text,
			config text, remark text, is_enabled boolean, is_active boolean,
			last_check_ok boolean, last_checked_at timestamp,
			last_check_message text, created_at timestamp, updated_at timestamp);
		CREATE TABLE server_realm_lines (id bigserial PRIMARY KEY,
			realm_id bigint, name text, url text, category text,
			quota_bytes bigint, usage_offset_bytes bigint,
			period_started_at timestamp, sort_order bigint, is_active boolean);
		CREATE TABLE line_traffic_usage_daily (line_id bigint,
			relay_bytes bigint, local_bytes bigint);
		INSERT INTO server_realms (id, name, slug, url, description,
			allow_download, is_active, sort_order, created_at, updated_at)
		VALUES (1, '默认服', 'main', '', '', NULL, true, 0, now(), now())
		ON CONFLICT (id) DO UPDATE SET is_active = true, slug = 'main';
		SELECT setval('server_realms_id_seq',
			(SELECT max(id) FROM server_realms));`)
	if err != nil {
		t.Fatalf("single realm setup: %v", err)
	}
	return pool
}

// TestSingleRealmWriteEndpointsGone 建服类写接口下线契约：四个
// 写口恒 410（基线上它们分别走真实建服/改名/切换/删服流程，
// 返回 200/400 等非 410 状态，先红后绿）。
func TestSingleRealmWriteEndpointsGone(t *testing.T) {
	pool := singleRealmPool(t)
	s, token := censusServer(t, pool)
	h := s.Handler()
	cases := []struct{ method, path, body string }{
		{"POST", "/api/admin/realms", `{"name":"第二服"}`},
		{"PUT", "/api/admin/realms/1", `{"name":"改个名"}`},
		{"POST", "/api/admin/realms/1/activate", ""},
		{"DELETE", "/api/admin/realms/1", ""},
	}
	for _, c := range cases {
		rec := doUserReq(h, c.method, c.path, token, c.body)
		if rec.Code != 410 {
			t.Fatalf("%s %s = %d, want 410 (body: %s)",
				c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	// 下线后服清单仍只有默认服一个（建服没真建、删服没真删）。
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM server_realms`).Scan(&n); err != nil {
		t.Fatalf("count realms: %v", err)
	}
	if n != 1 {
		t.Fatalf("realms = %d, want 1", n)
	}
}

// TestSingleRealmResolutionPinned 当前服解析恒默认服：库里存在
// 第二个服且 active_realm_id 配置指向它时，各解析口径仍恒回
// DefaultRealmID（基线回配置指向的 2，先红后绿）。
func TestSingleRealmResolutionPinned(t *testing.T) {
	pool := singleRealmPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO server_realms (id, name, slug, is_active, sort_order)
		VALUES (2, '历史第二服', 'second', true, 1)
		ON CONFLICT (id) DO NOTHING;
		INSERT INTO system_configs (key, value)
		VALUES ('active_realm_id', '2')
		ON CONFLICT (key) DO UPDATE SET value = '2';`); err != nil {
		t.Fatalf("seed second realm: %v", err)
	}
	s, _ := censusServer(t, pool)
	if got := s.activeRealmIDBiz(ctx); got != DefaultRealmID {
		t.Fatalf("activeRealmIDBiz = %d, want %d", got, DefaultRealmID)
	}
	if got, err := s.activeRealmID(ctx, pool); err != nil || got != DefaultRealmID {
		t.Fatalf("activeRealmID = %d, %v; want %d", got, err, DefaultRealmID)
	}
	if got := s.scopedRealmID(ctx, pool); got != DefaultRealmID {
		t.Fatalf("scopedRealmID = %d, want %d", got, DefaultRealmID)
	}
	if got, err := s.grantRealmForKey(ctx, pool, nil); err != nil || got != DefaultRealmID {
		t.Fatalf("grantRealmForKey = %d, %v; want %d", got, err, DefaultRealmID)
	}
}
