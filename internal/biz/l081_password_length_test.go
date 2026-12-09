package biz

// L-081：密码 8–64 字节收敛到全部设密口。先红后绿回归测试。
//
// 背景：账号安全批 1（#198）只把改密与找回确认两处收敛为
// 8–64 字节，其余设密口仍按码点计、允许 6 位密码。本单新增
// 集中校验 checkPasswordBytes（8–64 UTF-8 字节），全部
// 设密口改走同一 helper（含已正确的改密/找回确认两处，
// 防再次漂移）。
//
// 设密口（7 处，全链 HTTP 覆盖；改密/找回确认的既有
// 用例在 acctsec_batch1_test.go，另补 6 汉字/22 汉字行）：
//   1. 注册 POST /api/user/auth/register
//   2. 管理员改密 POST /api/admin/auth/change-password
//   3. 管理员重置用户密码 POST /api/admin/users/{id}/reset-password
//   4. 建子账号 POST /api/user/sub-accounts
//   5. 建团队成员 POST /api/user/teams/members
//   6. 初始管理员设置 POST /api/admin/setup（含
//      checkPasswordStrengthBiz 报错文案同步改掉
//      「与门户注册一致」说法）
//   7. 改密 / 找回确认（已正确，改走 helper，行为不变）
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// acctsec_batch1_test.go 同一 harness（New＋Handler 全链）。

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// l081Setup 复用 acctsecBatch1Setup，再补本单各口需要的表
// （团队/订阅/审计）。每测一调即全量重建，互不串扰。
func l081Setup(t *testing.T) (*pgxpool.Pool, http.Handler, func(uid int64) string) {
	t.Helper()
	pool, h, tok := acctsecBatch1Setup(t)
	_, err := pool.Exec(context.Background(), `
		DROP TABLE IF EXISTS teams, team_members, team_orders,
			user_subscriptions, subscription_plans,
			user_traffic_usage_daily, admin_logs;
		CREATE TABLE teams (
			id bigserial PRIMARY KEY, name text, owner_id bigint NOT NULL,
			status text NOT NULL DEFAULT 'pending_activation',
			plan_line text, plan_traffic_gb bigint, plan_traffic_bytes bigint,
			plan_member_limit bigint, plan_streams integer NOT NULL, plan_price_fen bigint,
			plan_started_at timestamp, plan_expires_at timestamp,
			plan_period_anchor_day bigint,
			created_at timestamp, updated_at timestamp);
		CREATE TABLE IF NOT EXISTS team_members (
			id bigserial PRIMARY KEY, team_id bigint NOT NULL,
			user_id bigint NOT NULL, role text NOT NULL, joined_at timestamp,
			CONSTRAINT uq_team_member_user UNIQUE (user_id));
		CREATE TABLE IF NOT EXISTS team_orders (
			id bigserial PRIMARY KEY, order_id text NOT NULL,
			user_id bigint NOT NULL, team_id bigint,
			line text, traffic_gb bigint, months bigint, streams bigint,
			list_price_fen bigint, credit_fen bigint, amount_fen bigint,
			status text, idempotency_key text, created_at timestamp);
		CREATE TABLE IF NOT EXISTS user_subscriptions (
			id bigserial PRIMARY KEY, user_id bigint NOT NULL,
			plan_id bigint, realm_id bigint,
			start_date timestamp, end_date timestamp, status text,
			auto_renew boolean DEFAULT false,
			created_at timestamp, updated_at timestamp);
		CREATE TABLE IF NOT EXISTS subscription_plans (
			id bigint PRIMARY KEY, name text, entitlements text);
		CREATE TABLE IF NOT EXISTS user_traffic_usage_daily (
			user_id bigint NOT NULL, day date NOT NULL,
			relay_bytes bigint NOT NULL DEFAULT 0,
			local_bytes bigint NOT NULL DEFAULT 0);
		CREATE TABLE IF NOT EXISTS admin_logs (
			id bigserial PRIMARY KEY, admin_user_id bigint, action text,
			target_type text, target_id bigint, details text,
			ip_address text, created_at timestamp);`)
	if err != nil {
		t.Fatalf("l081 setup extra tables: %v", err)
	}
	return pool, h, tok
}

// l081SeedAdmin 种一个超级管理员（旧密码 old-password-1）。
func l081SeedAdmin(t *testing.T, pool *pgxpool.Pool, username string) int64 {
	t.Helper()
	hash, err := webauth.HashPassword("old-password-1")
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	var id int64
	err = pool.QueryRow(context.Background(),
		`INSERT INTO web_users (username, email, password_hash, is_active, is_staff, admin_role, token_version)
		 VALUES ($1, '', $2, true, true, 'super', 0) RETURNING id`,
		username, hash).Scan(&id)
	if err != nil {
		t.Fatalf("seed admin %s: %v", username, err)
	}
	return id
}

// l081Cases 是各口共用的边界表：6–7 字节拒、8 字节放行、
// 65 字节拒，多字节按 UTF-8 字节计（6 个汉字＝18 字节放行、
// 22 个汉字＝66 字节拒）。
var l081Cases = []struct {
	name string
	pw   string
	code int
	sub  string
}{
	{"6bytes", "123456", 400, "密码至少 8 字节"},
	{"7bytes", "1234567", 400, "密码至少 8 字节"},
	{"8bytes", "12345678", 200, ""},
	{"6runes-18bytes", "密码密码密码", 200, ""},
	{"22runes-66bytes", strings.Repeat("密", 22), 400, "密码最多 64 字节"},
	{"64bytes", strings.Repeat("a", 64), 200, ""},
	{"65bytes", strings.Repeat("a", 65), 400, "密码最多 64 字节"},
}

// checkPasswordBytes 集中校验：新密码 8–64 UTF-8 字节
// （Go len 即字节数，不按码点计）。
func TestCheckPasswordBytes(t *testing.T) {
	for _, tc := range l081Cases {
		err := checkPasswordBytes(tc.pw)
		if tc.code == 200 && err != nil {
			t.Errorf("%s: want accept, got error %v", tc.name, err)
		}
		if tc.code != 200 {
			if err == nil {
				t.Errorf("%s: want reject, got nil", tc.name)
			} else if !strings.Contains(err.Error(), tc.sub) {
				t.Errorf("%s: error %q should contain %q", tc.name, err.Error(), tc.sub)
			}
		}
	}
}

// 注册：6–7 字节改前可注册（strField 6–64 码点），65 字节
// 与 22 汉字改前也放行（22 码点 ≤64）。
func TestRegisterPasswordByteLength(t *testing.T) {
	pool, h, _ := l081Setup(t)
	// 注册限流（默认 5 次/小时/IP）会挡住 7 条用例：本测
	// 只测长度口径，关掉尝试限流（成功限流随之关闭）。
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO system_configs (key, value)
		 VALUES ('register_ratelimit_enabled', 'false')`); err != nil {
		t.Fatalf("disable register ratelimit: %v", err)
	}
	for i, tc := range l081Cases {
		body := fmt.Sprintf(`{"username":"l081reg%d","password":%q}`,
			i, tc.pw)
		// 注册成功回 201（其余口成功回 200）。
		want := tc.code
		if want == 200 {
			want = 201
		}
		got, resp := acctsecDo(h, "POST", "/api/user/auth/register", body, "")
		if got != want {
			t.Errorf("%s: got %d %s, want %d", tc.name, got, resp, want)
			continue
		}
		if tc.sub != "" && !strings.Contains(resp, tc.sub) {
			t.Errorf("%s: resp %s should contain %q", tc.name, resp, tc.sub)
		}
	}
}

// 管理员改密：改前 strField(8, 64) 按码点计，22 汉字
// （22 码点）会放行改密成功。
func TestAdminChangePasswordByteLength(t *testing.T) {
	pool, h, tok := l081Setup(t)
	for i, tc := range l081Cases {
		uid := l081SeedAdmin(t, pool, fmt.Sprintf("l081adm%d", i))
		body := fmt.Sprintf(`{"old_password":"old-password-1","new_password":%q}`, tc.pw)
		got, resp := acctsecDo(h, "POST", "/api/admin/auth/change-password", body, tok(uid))
		if got != tc.code {
			t.Errorf("%s: got %d %s, want %d", tc.name, got, resp, tc.code)
			continue
		}
		if tc.sub != "" && !strings.Contains(resp, tc.sub) {
			t.Errorf("%s: resp %s should contain %q", tc.name, resp, tc.sub)
		}
	}
}

// 管理员重置用户密码：改前 strField(6, -1) 下限 6 码点、
// 无上限，6–7 字节与超长密码全部放行。
func TestAdminUserResetPasswordByteLength(t *testing.T) {
	pool, h, tok := l081Setup(t)
	adminID := l081SeedAdmin(t, pool, "l081resetadmin")
	targetID := acctsecSeedUser(t, pool, "l081target", "", "old-password-1")
	for _, tc := range l081Cases {
		body := fmt.Sprintf(`{"new_password":%q}`, tc.pw)
		path := fmt.Sprintf("/api/admin/users/%d/reset-password", targetID)
		got, resp := acctsecDo(h, "POST", path, body, tok(adminID))
		if got != tc.code {
			t.Errorf("%s: got %d %s, want %d", tc.name, got, resp, tc.code)
			continue
		}
		if tc.sub != "" && !strings.Contains(resp, tc.sub) {
			t.Errorf("%s: resp %s should contain %q", tc.name, resp, tc.sub)
		}
	}
}

// 建子账号：改前 handler strField(6, 128) 码点＋
// createSubAccount 内 len([]rune) < 6 两道 6 位门，
// 6–7 字节与超长密码全部放行。
func TestCreateSubAccountPasswordByteLength(t *testing.T) {
	pool, h, tok := l081Setup(t)
	ctx := context.Background()
	parentID := acctsecSeedUser(t, pool, "l081parent", "", "old-password-1")
	// 主账号需生效订阅＋套餐子账号额度，否则到不了密码校验。
	if _, err := pool.Exec(ctx,
		`INSERT INTO subscription_plans (id, name, entitlements)
		 VALUES (6, 'l081-plan', '{"sub_account_limit": 5}')`); err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO user_subscriptions (user_id, plan_id, status, start_date, end_date)
		 VALUES ($1, 6, 'active', now() - interval '1 day', now() + interval '1 year')`,
		parentID); err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	for i, tc := range l081Cases {
		body := fmt.Sprintf(`{"username":"l081sub%d","password":%q}`, i, tc.pw)
		// 建子账号成功回 201（其余口成功回 200）。
		want := tc.code
		if want == 200 {
			want = 201
		}
		got, resp := acctsecDo(h, "POST", "/api/user/sub-accounts", body, tok(parentID))
		if got != want {
			t.Errorf("%s: got %d %s, want %d", tc.name, got, resp, want)
			continue
		}
		if tc.sub != "" && !strings.Contains(resp, tc.sub) {
			t.Errorf("%s: resp %s should contain %q", tc.name, resp, tc.sub)
		}
	}
}

// 建团队成员：改前 len(password) < 6 字节门，6–7 字节与
// 超长密码全部放行。
func TestTeamsCreateMemberPasswordByteLength(t *testing.T) {
	pool, h, tok := l081Setup(t)
	ctx := context.Background()
	ownerID := acctsecSeedUser(t, pool, "l081teamowner", "", "old-password-1")
	if _, err := pool.Exec(ctx,
		`INSERT INTO teams (id, name, owner_id, status, plan_line,
			plan_traffic_gb, plan_traffic_bytes, plan_member_limit,
			plan_streams, plan_price_fen, plan_started_at, plan_expires_at,
			plan_period_anchor_day, created_at, updated_at) VALUES
			(10, 'L081团队', $1, 'active', 'global', 10000, 10737418240000,
			 100, 0, 1000, '2026-11-01 00:00:00', '2027-06-01 00:00:00',
			 1, '2026-11-01 00:00:00', '2026-11-01 00:00:00')`,
		ownerID); err != nil {
		t.Fatalf("seed team: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO team_members (team_id, user_id, role, joined_at)
		 VALUES (10, $1, 'owner', '2026-11-01 00:00:00')`, ownerID); err != nil {
		t.Fatalf("seed team owner member: %v", err)
	}
	for i, tc := range l081Cases {
		body := fmt.Sprintf(`{"username":"l081tm%d","password":%q}`, i, tc.pw)
		got, resp := acctsecDo(h, "POST", "/api/user/teams/members", body, tok(ownerID))
		if got != tc.code {
			t.Errorf("%s: got %d %s, want %d", tc.name, got, resp, tc.code)
			continue
		}
		if tc.sub != "" && !strings.Contains(resp, tc.sub) {
			t.Errorf("%s: resp %s should contain %q", tc.name, resp, tc.sub)
		}
	}
}

// l081SetupCode 把初始化码写进临时文件并指给
// AETRIX_SETUP_CODE_FILE，供初始设置用例使用。
func l081SetupCode(t *testing.T) string {
	t.Helper()
	const code = "l081-setup-code"
	path := filepath.Join(t.TempDir(), "setup_code.txt")
	if err := os.WriteFile(path, []byte(code), 0o600); err != nil {
		t.Fatalf("write setup code file: %v", err)
	}
	t.Setenv("AETRIX_SETUP_CODE_FILE", path)
	return code
}

// 初始管理员设置：改前 checkPasswordStrengthBiz 按码点
// 计「至少 6 位」，6–7 字节与超长密码全部放行，且报错
// 文案写「与门户注册一致」。拒的用例先跑、放行的最后
// 跑——一次成功即永久关闭入口。
func TestAdminSetupPasswordByteLength(t *testing.T) {
	pool, h, _ := l081Setup(t)
	code := l081SetupCode(t)
	// 注意：upsertAdminAccount 把 fullUserByUsername 的
	// pgx.ErrNoRows 当致命错误返回（#59 迁移时引入、与本单
	// 无关的既存缺陷），全新用户名走建号分支会 400
	// "no rows in result set"。此处先种一个普通用户、走
	// 「已存在用户升级为管理员」分支，验证密码长度口径；
	// 建号分支的缺陷另报审计台账，不在本单修。
	acctsecSeedUser(t, pool, "l081setup", "", "old-password-1")
	rejects := []struct {
		name string
		pw   string
		sub  string
	}{
		{"6bytes", "123456", "密码至少 8 字节"},
		{"7bytes", "1234567", "密码至少 8 字节"},
		{"22runes-66bytes", strings.Repeat("密", 22), "密码最多 64 字节"},
		{"65bytes", strings.Repeat("a", 65), "密码最多 64 字节"},
	}
	for _, tc := range rejects {
		body := fmt.Sprintf(`{"username":"l081setup","password":%q,"bootstrap_token":%q}`,
			tc.pw, code)
		got, resp := acctsecDo(h, "POST", "/api/admin/setup", body, "")
		if got != 400 {
			t.Errorf("%s: got %d %s, want 400", tc.name, got, resp)
			continue
		}
		if !strings.Contains(resp, tc.sub) {
			t.Errorf("%s: resp %s should contain %q", tc.name, resp, tc.sub)
		}
	}
	body := fmt.Sprintf(`{"username":"l081setup","password":"12345678","bootstrap_token":%q}`, code)
	got, resp := acctsecDo(h, "POST", "/api/admin/setup", body, "")
	if got != 200 {
		t.Errorf("8bytes: got %d %s, want 200", got, resp)
	}
}

// 初始管理员设置多字节放行：6 个汉字＝18 字节须过。
// 单独一测（每轮 setup 成功即关入口，需全新库）。
func TestAdminSetupPasswordMultibyteAccept(t *testing.T) {
	pool, h, _ := l081Setup(t)
	code := l081SetupCode(t)
	// 同上：先种普通用户走升级分支（建号分支既存缺陷另报）。
	acctsecSeedUser(t, pool, "l081setup", "", "old-password-1")
	body := fmt.Sprintf(`{"username":"l081setup","password":"密码密码密码","bootstrap_token":%q}`, code)
	got, resp := acctsecDo(h, "POST", "/api/admin/setup", body, "")
	if got != 200 {
		t.Errorf("6runes-18bytes: got %d %s, want 200", got, resp)
	}
}
