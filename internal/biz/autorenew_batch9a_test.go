package biz

// 批 9a（§4 H3）自动续费静默失败回归：
//   - 窗口外错过订阅必须能被 listMissedAutoRenewals 检出；
//   - renewOne 失败必须分级记日志（reason 区分用户侧/系统侧），
//     不得再归一成裸 "skipped"；
//   - 全 skipped 的轮次也必须打汇总日志；
//   - 候选扫描出错必须记 Error 日志，不得静默归零。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip，与 dv84 同口径）。

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const autorenewBatch9aSchema = `
	DROP TABLE IF EXISTS subscription_orders;
	DROP TABLE IF EXISTS user_subscriptions;
	DROP TABLE IF EXISTS subscription_plans;
	DROP TABLE IF EXISTS user_wallet_balances;
	DROP TABLE IF EXISTS wallet_ledger;
	DROP TABLE IF EXISTS system_configs;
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
	CREATE TABLE system_configs (key text PRIMARY KEY, value text);
	CREATE TABLE subscription_plans (
		id bigint PRIMARY KEY, name text NOT NULL, description text,
		price numeric NOT NULL DEFAULT 0, duration_days bigint,
		features text, entitlements text, realm_id bigint,
		is_active boolean NOT NULL DEFAULT true,
		is_popular boolean NOT NULL DEFAULT false, sort_order bigint);
	CREATE TABLE user_subscriptions (
		id bigint PRIMARY KEY, user_id bigint NOT NULL, plan_id bigint,
		realm_id bigint, start_date timestamp, end_date timestamp,
		status text NOT NULL DEFAULT 'active',
		auto_renew boolean NOT NULL DEFAULT false,
		created_at timestamp, updated_at timestamp);
	CREATE TABLE subscription_orders (
		id bigserial PRIMARY KEY, order_id text NOT NULL,
		user_id bigint NOT NULL, plan_id bigint, subscription_id bigint,
		item_name text, amount numeric, list_price numeric,
		discount_amount numeric, payment_method text,
		status text NOT NULL DEFAULT 'pending', payment_url text,
		paid_at timestamp, days_granted bigint, closed_at timestamp,
		refunded_at timestamp, refund_reason text,
		coupon_usage_id bigint, created_at timestamp);
	CREATE TABLE user_wallet_balances (
		user_id bigint PRIMARY KEY,
		balance numeric NOT NULL DEFAULT 0, updated_at timestamp);
	CREATE TABLE wallet_ledger (
		id bigserial PRIMARY KEY, user_id bigint NOT NULL,
		kind text NOT NULL, amount numeric NOT NULL,
		balance_after numeric NOT NULL, ref_id text, note text,
		operator_id bigint, idempotency_key text,
		prev_hash text, record_hash text, created_at timestamp);`

// autorenewBatch9aSetup 建 schema，返回带日志捕获缓冲的 Server。
func autorenewBatch9aSetup(t *testing.T) (*pgxpool.Pool, *Server, *bytes.Buffer) {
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
	if _, err := pool.Exec(ctx, autorenewBatch9aSchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	s := New(pool, log, "autorenew-9a-secret")
	return pool, s, &buf
}

func autorenewBatch9aSeed(t *testing.T, pool *pgxpool.Pool, now time.Time) {
	t.Helper()
	ctx := context.Background()
	// 注意：pgx 带参 Exec 不接受多语句，一句一 Exec。
	stmts := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO web_users (id, username, is_active) VALUES
			(1, 'renewuser', true),
			(2, 'inactiveuser', false)`, nil},
		{`INSERT INTO subscription_plans (id, name, price, duration_days, is_active)
			VALUES (1, 'Global', 10.00, 30, true)`, nil},
		{`INSERT INTO user_subscriptions (id, user_id, plan_id, end_date, status, auto_renew) VALUES
			(11, 1, 1, $1, 'active', true)`, []any{now.Add(-5 * 24 * time.Hour)}},
		{`INSERT INTO user_subscriptions (id, user_id, plan_id, end_date, status, auto_renew) VALUES
			(12, 1, 1, $1, 'active', true)`, []any{now.Add(-24 * time.Hour)}},
		{`INSERT INTO user_subscriptions (id, user_id, plan_id, end_date, status, auto_renew) VALUES
			(13, 1, 1, $1, 'active', false)`, []any{now.Add(-10 * 24 * time.Hour)}},
		{`INSERT INTO user_subscriptions (id, user_id, plan_id, end_date, status, auto_renew) VALUES
			(14, 2, 1, $1, 'active', true)`, []any{now.Add(-24 * time.Hour)}},
	}
	for _, st := range stmts {
		if _, err := pool.Exec(ctx, st.sql, st.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
}

// 窗口外清单：只有 11 号订阅（过期 5 天、auto_renew 开、active）
// 属于"错过窗口、本应续费但未续"；12 号在窗口内、13 号未开续费、
// 14 号虽过期 1 天但在窗口内，均不得进清单。
func TestAutoRenewBatch9aMissedList(t *testing.T) {
	pool, s, _ := autorenewBatch9aSetup(t)
	now := time.Now().UTC().Truncate(time.Second)
	autorenewBatch9aSeed(t, pool, now)
	missed, err := s.listMissedAutoRenewals(context.Background(), now, 100)
	if err != nil {
		t.Fatalf("listMissedAutoRenewals: %v", err)
	}
	if len(missed) != 1 || missed[0].ID != 11 {
		t.Fatalf("missed 清单 = %v，想只要订阅 11", idsOfSubs(missed))
	}
}

func idsOfSubs(subs []*subRow) []int64 {
	ids := make([]int64, 0, len(subs))
	for _, sb := range subs {
		ids = append(ids, sb.ID)
	}
	return ids
}

// 失败分级：套餐缺失 / 用户停用 / 余额不足 / 订单查询系统错，
// 各自的 reason 必须出现在日志里，不得归一成裸 "skipped"。
func TestAutoRenewBatch9aGradedFailureLogs(t *testing.T) {
	pool, s, buf := autorenewBatch9aSetup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := pool.Exec(ctx,
		`INSERT INTO web_users (id, username, is_active) VALUES
			(1, 'renewuser', true), (2, 'inactiveuser', false)`); err != nil {
		t.Fatalf("seed users: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO subscription_plans (id, name, price, duration_days, is_active)
			VALUES (1, 'Global', 10.00, 30, true)`); err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO user_subscriptions (id, user_id, plan_id, end_date, status, auto_renew) VALUES
			(21, 1, 999, $1, 'active', true),
			(22, 2, 1, $1, 'active', true),
			(23, 1, 1, $1, 'active', true)`,
		now.Add(-24*time.Hour)); err != nil {
		t.Fatalf("seed subs: %v", err)
	}
	// 21：套餐行缺失 → plan_missing；22：用户停用 →
	// user_missing_or_inactive；23：余额 0 < 价 10 → failed /
	// insufficient_balance。
	for _, id := range []int64{21, 22, 23} {
		sub, err := s.subByIDQ(ctx, pool, id)
		if err != nil || sub == nil {
			t.Fatalf("sub %d 取行失败: %v", id, err)
		}
		outcome, reason, _ := s.renewOne(ctx, sub, now)
		switch id {
		case 21:
			if outcome != "skipped" || reason != "plan_missing" {
				t.Fatalf("21: outcome=%q reason=%q，想 skipped/plan_missing",
					outcome, reason)
			}
		case 22:
			if outcome != "skipped" || reason != "user_missing_or_inactive" {
				t.Fatalf("22: outcome=%q reason=%q，想 skipped/user_missing_or_inactive",
					outcome, reason)
			}
		case 23:
			if outcome != "failed" || reason != "insufficient_balance" {
				t.Fatalf("23: outcome=%q reason=%q，想 failed/insufficient_balance",
					outcome, reason)
			}
		}
	}
	logged := buf.String()
	for _, want := range []string{"plan_missing", "user_missing_or_inactive", "insufficient_balance"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("日志里没有 %q，实得日志：\n%s", want, logged)
		}
	}
	// 余额不足应落一条 closed 订单（与旧行为一致）。
	var closed int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM subscription_orders
		 WHERE user_id = 1 AND status = 'closed'`).Scan(&closed); err != nil {
		t.Fatalf("closed 订单计数: %v", err)
	}
	if closed != 1 {
		t.Fatalf("closed 订单 = %d，想 1", closed)
	}
}

// 系统错误分级：subscription_orders 表缺失时订单查询报错，
// renewOne 必须以系统错误 reason + Error 日志返回，不得静默 skipped。
func TestAutoRenewBatch9aSystemErrorGraded(t *testing.T) {
	pool, s, buf := autorenewBatch9aSetup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := pool.Exec(ctx,
		`INSERT INTO web_users (id, username, is_active) VALUES (1, 'renewuser', true)`); err != nil {
		t.Fatalf("seed users: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO subscription_plans (id, name, price, duration_days, is_active)
			VALUES (1, 'Global', 10.00, 30, true)`); err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO user_subscriptions (id, user_id, plan_id, end_date, status, auto_renew)
			VALUES (31, 1, 1, $1, 'active', true)`,
		now.Add(-24*time.Hour)); err != nil {
		t.Fatalf("seed subs: %v", err)
	}
	if _, err := pool.Exec(ctx, `DROP TABLE subscription_orders`); err != nil {
		t.Fatalf("drop orders: %v", err)
	}
	sub, err := s.subByIDQ(ctx, pool, 31)
	if err != nil || sub == nil {
		t.Fatalf("sub 31 取行失败: %v", err)
	}
	outcome, reason, _ := s.renewOne(ctx, sub, now)
	if outcome != "skipped" || reason != "order_lookup_failed" {
		t.Fatalf("31: outcome=%q reason=%q，想 skipped/order_lookup_failed",
			outcome, reason)
	}
	if !strings.Contains(buf.String(), "order_lookup_failed") {
		t.Fatalf("日志里没有 order_lookup_failed，实得日志：\n%s", buf.String())
	}
}

// 全 skipped 的轮次也必须打汇总日志（零成功也不许零日志），
// 且汇总里要带窗口外错过数：只放停用用户在窗口内的订阅（跳过）
// 与一条窗口外错过订阅（不进本轮、只进清单）。
func TestAutoRenewBatch9aAllSkippedSummary(t *testing.T) {
	pool, s, buf := autorenewBatch9aSetup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := pool.Exec(ctx,
		`INSERT INTO web_users (id, username, is_active) VALUES
			(1, 'renewuser', true), (2, 'inactiveuser', false)`); err != nil {
		t.Fatalf("seed users: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO subscription_plans (id, name, price, duration_days, is_active)
			VALUES (1, 'Global', 10.00, 30, true)`); err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO user_subscriptions (id, user_id, plan_id, end_date, status, auto_renew) VALUES
			(51, 2, 1, $1, 'active', true)`,
		now.Add(-24*time.Hour)); err != nil {
		t.Fatalf("seed sub 51: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO user_subscriptions (id, user_id, plan_id, end_date, status, auto_renew) VALUES
			(52, 1, 1, $1, 'active', true)`,
		now.Add(-5*24*time.Hour)); err != nil {
		t.Fatalf("seed sub 52: %v", err)
	}
	renewed, failed, skipped, _ := s.processAutoRenewals(ctx, now)
	if renewed != 0 || failed != 0 || skipped != 1 {
		t.Fatalf("renewed=%d failed=%d skipped=%d，想 0/0/1", renewed, failed, skipped)
	}
	logged := buf.String()
	if !strings.Contains(logged, "自动续费轮次汇总") {
		t.Fatalf("全 skipped 轮次没有汇总日志，实得日志：\n%s", logged)
	}
	if !strings.Contains(logged, "missed=1") {
		t.Fatalf("汇总日志没有窗口外错过数 missed=1，实得日志：\n%s", logged)
	}
	if !strings.Contains(logged, "user_missing_or_inactive") {
		t.Fatalf("汇总日志没有跳过原因计数，实得日志：\n%s", logged)
	}
}

// 候选扫描出错（id 列改 text、落非法值，scanSub 解码失败）
// 必须记 Error 日志，不得静默返回 0,0,0,nil。
func TestAutoRenewBatch9aScanErrorLogged(t *testing.T) {
	pool, s, buf := autorenewBatch9aSetup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := pool.Exec(ctx,
		`ALTER TABLE user_subscriptions ALTER COLUMN id TYPE text`); err != nil {
		t.Fatalf("alter id type: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO web_users (id, username, is_active) VALUES (1, 'renewuser', true)`); err != nil {
		t.Fatalf("seed users: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO subscription_plans (id, name, price, duration_days, is_active)
			VALUES (1, 'Global', 10.00, 30, true)`); err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO user_subscriptions (id, user_id, plan_id, end_date, status, auto_renew)
			VALUES ('not-an-id', 1, 1, $1, 'active', true)`,
		now.Add(-24*time.Hour)); err != nil {
		t.Fatalf("seed sub: %v", err)
	}
	renewed, failed, skipped, _ := s.processAutoRenewals(ctx, now)
	if renewed != 0 || failed != 0 || skipped != 0 {
		t.Fatalf("扫描失败轮次应全 0，实得 %d/%d/%d", renewed, failed, skipped)
	}
	if !strings.Contains(buf.String(), "ERROR") ||
		!strings.Contains(buf.String(), "自动续费候选扫描失败") {
		t.Fatalf("扫描失败没有 Error 日志，实得日志：\n%s", buf.String())
	}
}
