package biz

// 跨年年卡季（2026-12-25～2027-01-03）回归：
// 年卡 +60、回归 +15、不叠加取高、期外不送、总开关关不送。

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func promoTestCfg() promoCfg {
	return promoCfg{
		Enabled: true,
		Start:   "2026-12-25 00:00:00",
		End:     "2027-01-04 00:00:00",
		Annual:  60, Return: 15, Invite: 7,
	}
}

func TestPromoBonusDecision(t *testing.T) {
	cfg := promoTestCfg()
	in := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		now        time.Time
		grantDays  int64
		retElig    bool
		retUsed    bool
		wantDays   int64
		wantSource string
	}{
		{"annual", in, 365, false, false, 60, "annual"},
		{"return", in, 30, true, false, 15, "return"},
		{"annual+return takes max", in, 365, true, false, 60, "annual"},
		{"return already used", in, 30, true, true, 0, ""},
		{"plain monthly", in, 30, false, false, 0, ""},
		{"before window", time.Date(2026, 12, 24, 23, 59, 59, 0, time.UTC), 365, true, false, 0, ""},
		{"at start inclusive", time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC), 365, false, false, 60, "annual"},
		{"last second", time.Date(2027, 1, 3, 23, 59, 59, 0, time.UTC), 30, true, false, 15, "return"},
		{"after window", time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC), 365, true, false, 0, ""},
	}
	for _, c := range cases {
		days, src := promoBonusDecision(cfg, c.now, c.grantDays, c.retElig, c.retUsed)
		if days != c.wantDays || src != c.wantSource {
			t.Fatalf("%s: got (%d,%q) want (%d,%q)", c.name, days, src, c.wantDays, c.wantSource)
		}
	}
	off := cfg
	off.Enabled = false
	if days, src := promoBonusDecision(off, in, 365, true, false); days != 0 || src != "" {
		t.Fatalf("disabled: got (%d,%q) want (0,\"\")", days, src)
	}
	bad := cfg
	bad.Start = "not-a-time"
	if days, _ := promoBonusDecision(bad, in, 365, false, false); days != 0 {
		t.Fatalf("bad window must fail closed, got %d", days)
	}
}

// TestPromoFulfillRealPG 真库履约：年卡 +60、回归 +15 且只一次、
// 邀请双方 +7（邀请人无订阅发码 / 有订阅直延）、期外不送。
func TestPromoFulfillRealPG(t *testing.T) {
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
	schema := []string{
		`DROP TABLE IF EXISTS promo_grants`,
		`DROP TABLE IF EXISTS subscription_orders`,
		`DROP TABLE IF EXISTS user_subscriptions`,
		`DROP TABLE IF EXISTS subscription_plans`,
		`DROP TABLE IF EXISTS subscription_reminders`,
		`DROP TABLE IF EXISTS invitation_records`,
		`DROP TABLE IF EXISTS registration_codes`,
		`DROP TABLE IF EXISTS system_configs`,
		`DROP TABLE IF EXISTS web_users`,
		`DROP TABLE IF EXISTS server_realms`,
		`CREATE TABLE server_realms (id bigint PRIMARY KEY, name text, slug text, allow_download boolean DEFAULT true, is_active boolean DEFAULT true, sort_order bigint, created_at timestamp, updated_at timestamp)`,
		`INSERT INTO server_realms (id, name, slug, sort_order) VALUES (1, 'main', 'main', 0)`,
		`CREATE TABLE web_users (id bigint PRIMARY KEY, username text NOT NULL)`,
		`CREATE TABLE system_configs (key text PRIMARY KEY, value text)`,
		`CREATE TABLE subscription_plans (id bigint PRIMARY KEY, name text NOT NULL,
			description text, price numeric NOT NULL DEFAULT 0, duration_days bigint,
			features text, entitlements text, realm_id bigint,
			is_active boolean NOT NULL DEFAULT true,
			is_popular boolean NOT NULL DEFAULT false, sort_order bigint)`,
		`CREATE TABLE user_subscriptions (id bigserial PRIMARY KEY, user_id bigint NOT NULL,
			plan_id bigint, realm_id bigint, start_date timestamp, end_date timestamp,
			status text NOT NULL DEFAULT 'active',
			auto_renew boolean NOT NULL DEFAULT false,
			created_at timestamp, updated_at timestamp)`,
		`CREATE TABLE subscription_orders (id bigserial PRIMARY KEY, order_id text NOT NULL,
			user_id bigint NOT NULL, plan_id bigint, subscription_id bigint,
			item_name text, amount numeric, list_price numeric, discount_amount numeric,
			payment_method text, status text NOT NULL DEFAULT 'pending',
			payment_url text, paid_at timestamp, days_granted bigint,
			closed_at timestamp, refunded_at timestamp, refund_reason text,
			coupon_usage_id bigint, created_at timestamp)`,
		`CREATE TABLE subscription_reminders (id bigserial PRIMARY KEY, subscription_id bigint)`,
		`CREATE TABLE invitation_records (inviter_id bigint, invitee_id bigint)`,
		`CREATE TABLE registration_codes (id bigserial PRIMARY KEY, code text UNIQUE,
			max_uses bigint, use_count bigint DEFAULT 0, is_active boolean DEFAULT true,
			note text, expires_at timestamp, created_by bigint, created_at timestamp,
			realm_id bigint, code_type bigint, days bigint, target_username text,
			source text, reward_type text, points_value bigint, balance_value numeric,
			discount_pct bigint, batch_id text, batch_name text,
			starts_at timestamp, per_user_limit bigint)`,
	}
	for _, q := range schema {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("schema: %v", err)
		}
	}
	// 清理自建表，避免污染同包后续靠「表不存在」断言的用例。
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DROP TABLE IF EXISTS promo_grants, subscription_orders,
				user_subscriptions, subscription_plans, subscription_reminders,
				invitation_records, registration_codes, system_configs,
				web_users, server_realms CASCADE`)
	})
	now := shanghaiNowNaive()
	seed := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO web_users (id, username) VALUES
			(1,'annual'),(2,'returner'),(3,'invitee'),(4,'inviter'),
			(5,'invitee2'),(6,'late'),(7,'switcher'),(8,'preorder')`, nil},
		{`INSERT INTO subscription_plans (id, name, price, duration_days) VALUES (1,'Global',1.2,30)`, nil},
		{`INSERT INTO system_configs (key, value) VALUES
			('promo_newyear_start', $1), ('promo_newyear_end', $2)`,
			[]any{now.Add(-time.Hour).Format("2006-01-02 15:04:05"),
				now.Add(24 * time.Hour).Format("2006-01-02 15:04:05")}},
		{`INSERT INTO user_subscriptions (user_id, plan_id, start_date, end_date, status, created_at, updated_at)
			VALUES (2, 1, $1, $2, 'active', $1, $1)`,
			[]any{now.AddDate(0, 0, -35), now.AddDate(0, 0, -5)}},
		{`INSERT INTO invitation_records (inviter_id, invitee_id) VALUES (4,3),(1,5)`, nil},
		// switcher：有效期内（还剩 20 天）持有另一套餐（plan 2），活动期换购 plan 1。
		{`INSERT INTO user_subscriptions (user_id, plan_id, start_date, end_date, status, created_at, updated_at)
			VALUES (7, 2, $1, $2, 'active', $1, $1)`,
			[]any{now.AddDate(0, 0, -10), now.AddDate(0, 0, 20)}},
		// preorder：到期 5 天，回归资格成立；订单在活动开始前创建、活动期内付款。
		{`INSERT INTO user_subscriptions (user_id, plan_id, start_date, end_date, status, created_at, updated_at)
			VALUES (8, 1, $1, $2, 'active', $1, $1)`,
			[]any{now.AddDate(0, 0, -35), now.AddDate(0, 0, -5)}},
	}
	for _, st := range seed {
		if _, err := pool.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	s := New(pool, nil, "promo-test-secret")
	if err := s.ensurePromoColumns(ctx); err != nil {
		t.Fatalf("ensure: %v", err)
	}
	fulfillCreated := func(orderID string, userID, days int64, createdAt time.Time) {
		t.Helper()
		var oid int64
		if err := pool.QueryRow(ctx,
			`INSERT INTO subscription_orders (order_id, user_id, plan_id, item_name,
				amount, status, days_granted, created_at)
			 VALUES ($1,$2,1,'Global',1.2,'pending',$3,$4) RETURNING id`,
			orderID, userID, days, createdAt).Scan(&oid); err != nil {
			t.Fatalf("order insert: %v", err)
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		order, err := s.subOrderByID(ctx, tx, oid)
		if err != nil {
			t.Fatalf("order load: %v", err)
		}
		if _, err := s.fulfillOrder(ctx, tx, order); err != nil {
			tx.Rollback(ctx)
			t.Fatalf("fulfill %s: %v", orderID, err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}
	fulfill := func(orderID string, userID, days int64) {
		t.Helper()
		fulfillCreated(orderID, userID, days, now)
	}
	endDays := func(userID int64) int64 {
		t.Helper()
		var end time.Time
		if err := pool.QueryRow(ctx,
			`SELECT max(end_date) FROM user_subscriptions WHERE user_id=$1`,
			userID).Scan(&end); err != nil {
			t.Fatalf("end lookup: %v", err)
		}
		return int64(end.Sub(now).Hours() / 24)
	}
	promoOf := func(orderID string) (int64, string) {
		t.Helper()
		var days int64
		var src *string
		if err := pool.QueryRow(ctx,
			`SELECT promo_bonus_days, promo_source FROM subscription_orders WHERE order_id=$1`,
			orderID).Scan(&days, &src); err != nil {
			t.Fatalf("promo lookup: %v", err)
		}
		if src == nil {
			return days, ""
		}
		return days, *src
	}

	// 年卡 +60
	fulfill("P1", 1, 365)
	if d, src := promoOf("P1"); d != 60 || src != "annual" {
		t.Fatalf("annual promo = (%d,%q)", d, src)
	}
	if got := endDays(1); got != 425 {
		t.Fatalf("annual end days = %d, want 425", got)
	}
	// 回归 +15，只一次
	fulfill("P2", 2, 30)
	if d, src := promoOf("P2"); d != 15 || src != "return" {
		t.Fatalf("return promo = (%d,%q)", d, src)
	}
	if got := endDays(2); got != 45 {
		t.Fatalf("return end days = %d, want 45", got)
	}
	fulfill("P3", 2, 30)
	if d, src := promoOf("P3"); d != 0 || src != "" {
		t.Fatalf("return second promo = (%d,%q), want none", d, src)
	}
	// 邀请：邀请人无订阅 → 发码；被邀请人 +7
	fulfill("P4", 3, 30)
	if got := endDays(3); got != 37 {
		t.Fatalf("invitee end days = %d, want 37", got)
	}
	var codeDays int64
	var codeTarget string
	if err := pool.QueryRow(ctx,
		`SELECT days, target_username FROM registration_codes WHERE source='promo'`,
	).Scan(&codeDays, &codeTarget); err != nil {
		t.Fatalf("invite code: %v", err)
	}
	if codeDays != 7 || codeTarget != "inviter" {
		t.Fatalf("invite code = (%d,%q)", codeDays, codeTarget)
	}
	// 邀请：邀请人有订阅 → 直延 +7；被邀请人 +7
	before := endDays(1)
	fulfill("P5", 5, 30)
	if got := endDays(5); got != 37 {
		t.Fatalf("invitee2 end days = %d, want 37", got)
	}
	if got := endDays(1); got != before+7 {
		t.Fatalf("inviter end days = %d, want %d", got, before+7)
	}
	// 同一被邀请人再买不重复触发
	fulfill("P6", 3, 30)
	var grants int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM promo_grants`).Scan(&grants); err != nil {
		t.Fatalf("grants: %v", err)
	}
	if grants != 2 {
		t.Fatalf("promo_grants = %d, want 2", grants)
	}
	// 有效期内换套餐不是「回归」：当前订阅还剩 20 天时换购另一档，
	// 不得因为履约先把旧订阅关到 now 就误判刚到期、白送回归 15 天。
	fulfill("P8", 7, 30)
	if d, src := promoOf("P8"); d != 0 || src != "" {
		t.Fatalf("plan-switch promo = (%d,%q), want none (still subscribed)", d, src)
	}
	if got := endDays(7); got != 30 {
		t.Fatalf("plan-switch end days = %d, want 30", got)
	}
	// 活动开始前创建、活动期内付款的订单同样消耗回归资格：
	// 第一单拿回归 +15 后订阅再次到期，第二单不得再拿一次。
	fulfillCreated("P9A", 8, 30, now.Add(-2*time.Hour))
	if d, src := promoOf("P9A"); d != 15 || src != "return" {
		t.Fatalf("preorder return promo = (%d,%q)", d, src)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE user_subscriptions SET end_date = $2 WHERE user_id = $1`,
		8, now.AddDate(0, 0, -1)); err != nil {
		t.Fatalf("expire preorder sub: %v", err)
	}
	fulfill("P9B", 8, 30)
	if d, src := promoOf("P9B"); d != 0 || src != "" {
		t.Fatalf("preorder second return promo = (%d,%q), want none (already used)", d, src)
	}
	// 期外不送
	if _, err := pool.Exec(ctx,
		`UPDATE system_configs SET value=$1 WHERE key='promo_newyear_end'`,
		now.Add(-time.Minute).Format("2006-01-02 15:04:05")); err != nil {
		t.Fatalf("close window: %v", err)
	}
	fulfill("P7", 6, 365)
	if d, src := promoOf("P7"); d != 0 || src != "" {
		t.Fatalf("outside window promo = (%d,%q), want none", d, src)
	}
	if got := endDays(6); got != 365 {
		t.Fatalf("outside end days = %d, want 365", got)
	}
}
