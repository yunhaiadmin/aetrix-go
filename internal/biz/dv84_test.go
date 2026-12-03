package biz

// DV-84 回归：已是他人团队成员的用户购买团队套餐。
//
// 旧行为（Python 与 Go 对拍同形）：买家没有自有团队 → 购买流程
// 一路走到建团、插入 team_members 的 owner 行，撞
// uq_team_member_user 唯一约束未捕获 → 500「服务器内部错误」。
// 定版口径：购买前先查成员行——已是他人团队成员 → 业务报错
// 400 already_team_member；插入点再兜一层同样的映射（防竞态）。
// 续费（自有团队 owner 再购买）与全新用户购买不受影响。
//
// 真库部分走 MB_TEST_DATABASE_URL 门控（未设自动 skip，与
// dv87/mb1318 同口径），经 New＋Handler＋真 JWT 全链打购买端点。
// 测试 schema 的 team_members 带 uq_team_member_user 约束——
// 没有它就复现不了旧 500。teams.plan_streams 同理照生产设为
// NOT NULL 无默认（models.py:2356 ORM default=0）：Go 建团
// INSERT 漏写该列时全新购买会在这里先红（生产实测 500 的
// 同款复现），补列后转绿。

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

func dv84Setup(t *testing.T) (*pgxpool.Pool, func(uid int64) string, func(uid int64, key string, streams int64) (int, string)) {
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
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS team_orders;
		DROP TABLE IF EXISTS team_members;
		DROP TABLE IF EXISTS teams;
		DROP TABLE IF EXISTS wallet_ledger;
		DROP TABLE IF EXISTS user_wallet_balances;
		DROP TABLE IF EXISTS user_subscriptions;
		DROP TABLE IF EXISTS system_configs;
		DROP TABLE IF EXISTS revoked_jwt;
		DROP TABLE IF EXISTS web_users;
		CREATE TABLE web_users (
			id bigint PRIMARY KEY, username varchar(50) NOT NULL,
			is_active boolean NOT NULL DEFAULT true,
			is_staff boolean NOT NULL DEFAULT false,
			admin_role varchar(20), token_version bigint NOT NULL DEFAULT 0,
			telegram_id bigint, tg_notify_seek boolean NOT NULL DEFAULT true,
			email text, password_hash text, public_id text,
			parent_user_id bigint, emby_username text, register_channel text,
			created_at timestamp, last_login_at timestamp, updated_at timestamp);
		CREATE TABLE revoked_jwt (jti varchar(64) PRIMARY KEY);
		CREATE TABLE system_configs (key text PRIMARY KEY, value text);
		CREATE TABLE user_wallet_balances (
			user_id bigint PRIMARY KEY,
			balance numeric NOT NULL DEFAULT 0, updated_at timestamp);
		CREATE TABLE wallet_ledger (
			id bigserial PRIMARY KEY, user_id bigint NOT NULL,
			kind text NOT NULL, amount numeric NOT NULL,
			balance_after numeric NOT NULL, ref_id text, note text,
			operator_id bigint, idempotency_key text,
			prev_hash text, record_hash text, created_at timestamp);
		CREATE TABLE teams (
			id bigserial PRIMARY KEY, name text, owner_id bigint NOT NULL,
			status text NOT NULL DEFAULT 'pending_activation',
			plan_line text, plan_traffic_gb bigint, plan_traffic_bytes bigint,
			plan_member_limit bigint, plan_streams integer NOT NULL, plan_price_fen bigint,
			plan_started_at timestamp, plan_expires_at timestamp,
			plan_period_anchor_day bigint,
			created_at timestamp, updated_at timestamp);
		CREATE TABLE team_members (
			id bigserial PRIMARY KEY, team_id bigint NOT NULL,
			user_id bigint NOT NULL, role text NOT NULL, joined_at timestamp,
			CONSTRAINT uq_team_member_user UNIQUE (user_id));
		CREATE TABLE team_orders (
			id bigserial PRIMARY KEY, order_id text NOT NULL,
			user_id bigint NOT NULL, team_id bigint,
			line text, traffic_gb bigint, months bigint, streams bigint,
			list_price_fen bigint, credit_fen bigint, amount_fen bigint,
			status text, idempotency_key text, created_at timestamp);
		CREATE TABLE user_subscriptions (
			id bigserial PRIMARY KEY, user_id bigint NOT NULL,
			plan_id bigint, realm_id bigint,
			start_date timestamp, end_date timestamp, status text,
			auto_renew boolean DEFAULT false,
			created_at timestamp, updated_at timestamp);
		INSERT INTO web_users (id, username) VALUES
			(1, 'owner1'), (2, 'member2'), (3, 'fresh3');
		INSERT INTO teams (id, name, owner_id, status, plan_line,
			plan_traffic_gb, plan_traffic_bytes, plan_member_limit,
			plan_streams, plan_price_fen, plan_started_at, plan_expires_at,
			plan_period_anchor_day, created_at, updated_at) VALUES
			(10, 'A团队', 1, 'active', 'global', 10000, 10737418240000,
			 100, 0, 1000, '2026-11-01 00:00:00', '2027-06-01 00:00:00',
			 1, '2026-11-01 00:00:00', '2026-11-01 00:00:00');
		INSERT INTO team_members (team_id, user_id, role, joined_at) VALUES
			(10, 1, 'owner', '2026-11-01 00:00:00'),
			(10, 2, 'member', '2026-11-02 00:00:00');
		INSERT INTO user_wallet_balances (user_id, balance) VALUES
			(1, 100.00), (2, 100.00), (3, 100.00);`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	secret := "dv84-test-secret"
	s := New(pool, slog.Default(), secret)
	h := s.Handler()
	tok := func(uid int64) string {
		return "Bearer " + webauth.CreateAccessToken([]byte(secret), uid, nil, 0, "", 120)
	}
	buy := func(uid int64, key string, streams int64) (int, string) {
		body := `{"line":"global","traffic_gb":10000,"months":1,"streams":` +
			strconv.FormatInt(streams, 10) +
			`,"idempotency_key":"` + key + `"}`
		req := httptest.NewRequest("POST", "/api/user/teams/purchase",
			strings.NewReader(body))
		req.Header.Set("Authorization", tok(uid))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	return pool, tok, buy
}

func dv84Count(t *testing.T, pool *pgxpool.Pool, q string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", q, err)
	}
	return n
}

// DV-84 主用例：他人团队成员购买 → 业务报错，且不落任何新行、
// 不扣款（旧行为是 500）。
func TestDV84MemberOfOtherTeamPurchaseRejected(t *testing.T) {
	pool, _, buy := dv84Setup(t)

	code, body := buy(2, "dv84-member", 0)
	if code == 500 {
		t.Fatalf("DV-84 未修：成员购买回 500（%s）", body)
	}
	if code != 400 {
		t.Fatalf("成员购买：got %d %s, want 400 业务报错", code, body)
	}
	var env struct {
		Detail struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"detail"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("响应解析: %v (%s)", err, body)
	}
	if env.Detail.Code != "already_team_member" ||
		!strings.Contains(env.Detail.Message, "其他团队") {
		t.Fatalf("业务报错口径不对：%+v（%s）", env.Detail, body)
	}
	// 不落新团队/订单/成员行，钱包不动。
	if n := dv84Count(t, pool,
		`SELECT count(*) FROM teams WHERE owner_id = 2`); n != 0 {
		t.Errorf("成员购买后多出 %d 个自有团队", n)
	}
	if n := dv84Count(t, pool,
		`SELECT count(*) FROM team_orders WHERE user_id = 2`); n != 0 {
		t.Errorf("成员购买后多出 %d 条订单", n)
	}
	if n := dv84Count(t, pool,
		`SELECT count(*) FROM team_members WHERE user_id = 2`); n != 1 {
		t.Errorf("成员行数 = %d, want 1（原成员行不变）", n)
	}
	var bal string
	if err := pool.QueryRow(context.Background(),
		`SELECT balance::text FROM user_wallet_balances WHERE user_id = 2`,
	).Scan(&bal); err != nil {
		t.Fatal(err)
	}
	if bal != "100.00" && bal != "100" {
		t.Errorf("成员余额 = %s, want 100.00（未扣款）", bal)
	}
	if n := dv84Count(t, pool,
		`SELECT count(*) FROM wallet_ledger WHERE user_id = 2`); n != 0 {
		t.Errorf("成员购买后多出 %d 条钱包流水", n)
	}
}

// 对照：全新用户购买照常成功（建团＋owner 行＋扣款 $10），且
// 建团行 plan_streams 落购买的 streams 值（生产 NOT NULL 无
// 默认，INSERT 漏列即在此红）。
func TestDV84FreshUserPurchaseUnaffected(t *testing.T) {
	pool, _, buy := dv84Setup(t)

	code, body := buy(3, "dv84-fresh", 3)
	if code != 200 {
		t.Fatalf("全新用户购买：got %d %s, want 200", code, body)
	}
	if n := dv84Count(t, pool,
		`SELECT count(*) FROM teams WHERE owner_id = 3`); n != 1 {
		t.Errorf("全新用户团队数 = %d, want 1", n)
	}
	var planStreams int64
	if err := pool.QueryRow(context.Background(),
		`SELECT plan_streams FROM teams WHERE owner_id = 3`,
	).Scan(&planStreams); err != nil {
		t.Fatal(err)
	}
	if planStreams != 3 {
		t.Errorf("新建团队 plan_streams = %d, want 3（购买的 streams）", planStreams)
	}
	if n := dv84Count(t, pool,
		`SELECT count(*) FROM team_members WHERE user_id = 3 AND role = 'owner'`); n != 1 {
		t.Errorf("全新用户 owner 成员行 = %d, want 1", n)
	}
	var bal string
	if err := pool.QueryRow(context.Background(),
		`SELECT balance::text FROM user_wallet_balances WHERE user_id = 3`,
	).Scan(&bal); err != nil {
		t.Fatal(err)
	}
	if bal != "90.00" && bal != "90" {
		t.Errorf("全新用户余额 = %s, want 90.00（扣 $10）", bal)
	}
}

// 对照：自有团队 owner 续费照常成功（不新建团队、成员行不变、
// 到期日顺延）——防前置拦截误伤 owner 路径。
func TestDV84OwnerRenewalUnaffected(t *testing.T) {
	pool, _, buy := dv84Setup(t)

	code, body := buy(1, "dv84-renew", 0)
	if code != 200 {
		t.Fatalf("owner 续费：got %d %s, want 200", code, body)
	}
	if n := dv84Count(t, pool,
		`SELECT count(*) FROM teams WHERE owner_id = 1`); n != 1 {
		t.Errorf("owner 团队数 = %d, want 1", n)
	}
	if n := dv84Count(t, pool,
		`SELECT count(*) FROM team_members WHERE user_id = 1`); n != 1 {
		t.Errorf("owner 成员行 = %d, want 1", n)
	}
	var exp string
	if err := pool.QueryRow(context.Background(),
		`SELECT plan_expires_at::text FROM teams WHERE id = 10`,
	).Scan(&exp); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(exp, "2027-07-01") {
		t.Errorf("续费后到期日 = %s, want 2027-07-01（顺延 30 天）", exp)
	}
}
