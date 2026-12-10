package biz

// 批 9b 回归（§4 H4＋H10）：
//   - H4：支付回调缺 money 字段时拒绝履约（不再“照常发货”）；
//   - H10：QueryRow 读数失败不再静默按 0 放行/显示——
//     配额类 fail-closed（trafficExhausted 查不到用量按耗尽
//     处理），展示类记日志并标“未知”（episodeQuotaStatus）。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const qr9bPaySchema = `
	DROP TABLE IF EXISTS invite_rebate_accruals;
	DROP TABLE IF EXISTS invitation_records;
	DROP TABLE IF EXISTS user_subscriptions;
	DROP TABLE IF EXISTS subscription_plans;
	DROP TABLE IF EXISTS subscription_orders;
	DROP TABLE IF EXISTS system_configs;
	DROP TABLE IF EXISTS web_users;
	CREATE TABLE web_users (
		id bigint PRIMARY KEY, username varchar(50) NOT NULL,
		parent_user_id bigint);
	CREATE TABLE system_configs (key text PRIMARY KEY, value text);
	CREATE TABLE subscription_plans (
		id bigint PRIMARY KEY, name text NOT NULL, description text,
		price numeric, duration_days bigint, features text,
		entitlements text, realm_id bigint, is_active boolean NOT NULL DEFAULT true,
		is_popular boolean, sort_order bigint);
	CREATE TABLE subscription_orders (
		id bigserial PRIMARY KEY, order_id text NOT NULL,
		user_id bigint NOT NULL, plan_id bigint NOT NULL,
		item_name text, amount numeric, list_price numeric,
		discount_amount numeric, payment_method text,
		status text NOT NULL DEFAULT 'pending', payment_url text,
		paid_at timestamp, subscription_id bigint, days_granted int,
		closed_at timestamp, refunded_at timestamp, refund_reason text,
		coupon_usage_id bigint, created_at timestamp);
	CREATE TABLE user_subscriptions (
		id bigserial PRIMARY KEY, user_id bigint NOT NULL,
		plan_id bigint, realm_id bigint, start_date timestamp,
		end_date timestamp, status text, auto_renew boolean,
		created_at timestamp, updated_at timestamp);
	CREATE TABLE invitation_records (
		id bigserial PRIMARY KEY, inviter_id bigint, invitee_id bigint);
	CREATE TABLE invite_rebate_accruals (
		id bigserial PRIMARY KEY, inviter_id bigint, invitee_id bigint,
		source text, source_ref text, paid_amount numeric,
		rebate_amount numeric, percent bigint, status text,
		created_at timestamp, credited_at timestamp,
		wallet_ledger_id bigint, reversal_owed boolean,
		reversed_at timestamp);
	INSERT INTO web_users (id, username) VALUES (1, 'qr9buser');
	INSERT INTO system_configs (key, value) VALUES
		('payment_gateway_url', 'https://pay.example'),
		('payment_partner_id', 'testpid'),
		('payment_partner_key', 'testkey'),
		('site_url', 'https://example.com');
	INSERT INTO subscription_plans
		(id, name, price, duration_days, realm_id, is_active)
		VALUES (1, 'Global', 1.20, 30, 1, true);
	INSERT INTO subscription_orders
		(order_id, user_id, plan_id, amount, status)
		VALUES ('RB-9B-0001', 1, 1, 1.20, 'pending');`

// qr9bSetup 建最小回调 schema，返回真库连接与 Handler。
func qr9bSetup(t *testing.T) (*pgxpool.Pool, http.Handler) {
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
	if _, err := pool.Exec(ctx, qr9bPaySchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	s := New(pool, slog.Default(), "qr9b-test-secret")
	return pool, s.Handler()
}

// qr9bNotify 向法币回调入口发一笔带签名的 GET 回调。
func qr9bNotify(t *testing.T, h http.Handler, params map[string]string) string {
	t.Helper()
	signed := map[string]string{}
	for k, v := range params {
		signed[k] = v
	}
	signed["sign"] = yipaySign(signed, "testkey")
	signed["sign_type"] = "MD5"
	q := url.Values{}
	for k, v := range signed {
		q.Set(k, v)
	}
	req := httptest.NewRequest("GET",
		"/api/user/economy/payment/notify?"+q.Encode(), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Body.String()
}

func qr9bOrderStatus(t *testing.T, pool *pgxpool.Pool, orderID string) string {
	t.Helper()
	var st string
	err := pool.QueryRow(context.Background(),
		`SELECT status FROM subscription_orders WHERE order_id = $1`,
		orderID).Scan(&st)
	if err != nil {
		t.Fatalf("order status: %v", err)
	}
	return st
}

// TestAmountMismatchMissingMoney 回调缺 money → 必须判金额
// 不符（非空说明串），不得回 "" 放行。
func TestAmountMismatchMissingMoney(t *testing.T) {
	order := &subOrderRow{Amount: "1.20"}
	if got := amountMismatch(order, map[string]string{}); got == "" {
		t.Fatal("missing money: mismatch = \"\", want non-empty (拒绝履约)")
	}
	if got := amountMismatch(order,
		map[string]string{"money": "abc"}); got == "" {
		t.Fatal("unparsable money: mismatch = \"\", want non-empty")
	}
	if got := amountMismatch(order,
		map[string]string{"money": "9.99"}); got == "" {
		t.Fatal("wrong money: mismatch = \"\", want non-empty")
	}
	if got := amountMismatch(order,
		map[string]string{"money": "1.20"}); got != "" {
		t.Fatalf("matching money: mismatch = %q, want \"\"", got)
	}
}

// TestPaymentNotifyMissingMoneyRefused 签名有效的回调缺 money
// 字段 → 回 fail，订单保持 pending（不履约、不开通）。
// 对照：带正确金额的回调必须 success（证明履约链本身能走通，
// fail 确实是因为缺金额、不是履约缺料）。
func TestPaymentNotifyMissingMoneyRefused(t *testing.T) {
	pool, h := qr9bSetup(t)
	params := map[string]string{
		"pid": "testpid", "trade_no": "T9B0001",
		"out_trade_no": "RB-9B-0001", "type": "alipay",
		"name": "订阅", "trade_status": "TRADE_SUCCESS",
	}
	if got := qr9bNotify(t, h, params); got != "fail" {
		t.Fatalf("notify without money = %q, want fail", got)
	}
	if st := qr9bOrderStatus(t, pool, "RB-9B-0001"); st != "pending" {
		t.Fatalf("order status = %s, want pending", st)
	}
}

func TestPaymentNotifyMatchingMoneyFulfills(t *testing.T) {
	pool, h := qr9bSetup(t)
	params := map[string]string{
		"pid": "testpid", "trade_no": "T9B0002",
		"out_trade_no": "RB-9B-0001", "type": "alipay",
		"name": "订阅", "money": "1.20", "trade_status": "TRADE_SUCCESS",
	}
	if got := qr9bNotify(t, h, params); got != "success" {
		t.Fatalf("notify with money = %q, want success", got)
	}
	if st := qr9bOrderStatus(t, pool, "RB-9B-0001"); st != "paid" {
		t.Fatalf("order status = %s, want paid", st)
	}
	var subs int64
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM user_subscriptions WHERE user_id = 1 AND status = 'active'`).Scan(&subs); err != nil {
		t.Fatalf("subs: %v", err)
	}
	if subs != 1 {
		t.Fatalf("active subs = %d, want 1", subs)
	}
}

// TestEpisodeQuotaStatusQueryErrorMarkedUnknown 读数失败时
// episodeQuotaStatus 必须标 used_unknown，不得静默按 used=0
// 显示“今日已用 0”。闭池模拟 DB 读失败。
func TestEpisodeQuotaStatusQueryErrorMarkedUnknown(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	pool.Close()
	s := New(pool, slog.Default(), "qr9b-test-secret")
	out := s.episodeQuotaStatus(ctx)
	v, ok := out.Get("used_unknown")
	if !ok {
		t.Fatal("used_unknown key missing: 读数失败必须标未知")
	}
	unknown, _ := v.(bool)
	if !unknown {
		t.Fatalf("used_unknown = %v, want true", v)
	}
}

const qr9bTrafficSchema = `
	DROP TABLE IF EXISTS user_traffic_usage_daily;
	DROP TABLE IF EXISTS user_traffic_exchange_logs;
	DROP TABLE IF EXISTS user_subscriptions;
	DROP TABLE IF EXISTS system_configs;
	DROP TABLE IF EXISTS web_users;
	CREATE TABLE web_users (
		id bigint PRIMARY KEY, username varchar(50) NOT NULL,
		parent_user_id bigint);
	CREATE TABLE system_configs (key text PRIMARY KEY, value text);
	CREATE TABLE user_subscriptions (
		id bigserial PRIMARY KEY, user_id bigint NOT NULL,
		plan_id bigint NOT NULL, realm_id bigint,
		start_date timestamp, end_date timestamp,
		status text, auto_renew boolean);
	INSERT INTO web_users (id, username) VALUES (1, 'qr9buser');
	INSERT INTO system_configs (key, value) VALUES
		('traffic_default_monthly_bytes', '1000');`

// TestTrafficExhaustedQueryErrorFailClosed 用量表缺失（读数
// 必然失败）时 trafficExhausted 必须按耗尽处理（true），
// 不得按 used=0 放行超额流量。
func TestTrafficExhaustedQueryErrorFailClosed(t *testing.T) {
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
	if _, err := pool.Exec(ctx, qr9bTrafficSchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	s := New(pool, slog.Default(), "qr9b-test-secret")
	// 注意：本 schema 故意不建 user_traffic_usage_daily——
	// 读数失败是测试条件本身，不是环境缺口。
	if !s.trafficExhausted(ctx, 1) {
		t.Fatal("trafficExhausted = false, want true (读数失败须 fail-closed)")
	}
}
