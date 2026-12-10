package biz

// 批 9a（§4 H8＋H4 钱包侧一半）返利失败持久化回归：
//   - 返利计提失败必须落 rebate_failures 持久化失败表（pending），
//     钱到账、返利不补记的状态不得再只剩一条站内通知；
//   - 失败行可经 retryRebateFailures 重放，重放成功改 resolved；
//   - 充值回调缺 money 字段时必须拒绝入账并记 Error，不得跳过验额。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip，与 dv84 同口径）。
// 注意：rebate_failures 表由被测代码幂等建回（ensureRebateFailureTable），
// 测试 schema 故意不建它，以验证建表兜底本身。

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const rebateFailuresBatch9aSchema = `
	DROP TABLE IF EXISTS rebate_failures;
	DROP TABLE IF EXISTS invite_rebate_accruals;
	DROP TABLE IF EXISTS invitation_records;
	DROP TABLE IF EXISTS invite_promoter_profiles;
	DROP TABLE IF EXISTS wallet_topup_orders;
	DROP TABLE IF EXISTS wallet_ledger;
	DROP TABLE IF EXISTS user_wallet_balances;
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
	CREATE TABLE wallet_topup_orders (
		id bigserial PRIMARY KEY, order_no text NOT NULL,
		user_id bigint NOT NULL, amount_usd_fen bigint,
		amount_cny_fen bigint, credit_usd_fen bigint,
		rate_snapshot numeric, fee_pct_snapshot bigint,
		payment_method text, status text NOT NULL DEFAULT 'pending',
		payment_url text, paid_at timestamp, trade_no text,
		created_at timestamp);
	CREATE TABLE invitation_records (
		id bigserial PRIMARY KEY, inviter_id bigint, invitee_id bigint);
	CREATE TABLE invite_rebate_accruals (
		id bigserial PRIMARY KEY, inviter_id bigint, invitee_id bigint,
		source text, source_ref text,
		paid_amount numeric, rebate_amount numeric, percent bigint,
		status text, created_at timestamp, credited_at timestamp,
		wallet_ledger_id bigint, reversal_owed boolean,
		reversed_at timestamp);
	INSERT INTO web_users (id, username) VALUES (1, 'payer'), (2, 'inviter');
	INSERT INTO invitation_records (inviter_id, invitee_id) VALUES (2, 1);`

// rebateFailuresBatch9aSetup 建 schema；promoterProfiles 为真时补
// invite_promoter_profiles 表（返利链路可走通），为假时缺表，
// recordPaymentRebate 在查推广人状态处报错——确定性返利失败注入。
func rebateFailuresBatch9aSetup(t *testing.T, promoterProfiles bool) (*pgxpool.Pool, *Server, *bytes.Buffer) {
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
	if _, err := pool.Exec(ctx, rebateFailuresBatch9aSchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	if promoterProfiles {
		if _, err := pool.Exec(ctx,
			`CREATE TABLE invite_promoter_profiles (
				user_id bigint PRIMARY KEY, is_disabled boolean,
				rebate_percent_override bigint)`); err != nil {
			t.Fatalf("setup promoter profiles: %v", err)
		}
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	s := New(pool, log, "rebate-9a-secret")
	return pool, s, &buf
}

func rebateFailuresBatch9aTopupOrder(t *testing.T, pool *pgxpool.Pool, orderNo string) {
	t.Helper()
	ctx := context.Background()
	// 法币单：应付 ¥7.20（amount_cny_fen=720），入账 $1.00。
	if _, err := pool.Exec(ctx,
		`INSERT INTO wallet_topup_orders
		 (order_no, user_id, amount_usd_fen, amount_cny_fen,
		  credit_usd_fen, payment_method, status)
		 VALUES ($1, 1, 100, 720, 100, 'alipay', 'pending')`, orderNo); err != nil {
		t.Fatalf("seed topup order: %v", err)
	}
}

// 返利计提失败：充值照常到账（success），但失败必须落持久化表，
// 且记 Error 日志；不得只剩站内通知。
func TestRebateFailureBatch9aTopupRecordsFailure(t *testing.T) {
	pool, s, buf := rebateFailuresBatch9aSetup(t, false)
	ctx := context.Background()
	rebateFailuresBatch9aTopupOrder(t, pool, "WT-9A-FAIL-1")
	out, _ := s.topupNotifyCore(ctx,
		map[string]string{"out_trade_no": "WT-9A-FAIL-1", "money": "7.20", "trade_no": "T1"}, false)
	if out != "success" {
		t.Fatalf("topupNotifyCore = %q，想 success（钱已到账，败的是返利）", out)
	}
	var balance string
	if err := pool.QueryRow(ctx,
		`SELECT balance::text FROM user_wallet_balances WHERE user_id = 1`).Scan(&balance); err != nil {
		t.Fatalf("余额查询: %v", err)
	}
	if balance != "1.00" {
		t.Fatalf("余额 = %s，想 1.00", balance)
	}
	var count int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM rebate_failures
		 WHERE source = 'wallet_topup' AND source_ref = 'WT-9A-FAIL-1'
		   AND status = 'pending'`).Scan(&count); err != nil {
		t.Fatalf("失败表查询: %v", err)
	}
	if count != 1 {
		t.Fatalf("rebate_failures pending 行 = %d，想 1", count)
	}
	var errText string
	if err := pool.QueryRow(ctx,
		`SELECT error FROM rebate_failures WHERE source_ref = 'WT-9A-FAIL-1'`).Scan(&errText); err != nil {
		t.Fatalf("失败原因查询: %v", err)
	}
	if errText == "" {
		t.Fatalf("失败行 error 为空，必须记下失败原因")
	}
	if !strings.Contains(buf.String(), "ERROR") ||
		!strings.Contains(buf.String(), "返利计提失败") {
		t.Fatalf("没有返利失败 Error 日志，实得日志：\n%s", buf.String())
	}
}

// 重试队列：一条 pending 失败行，在返利链路修好后重放应成功——
// 失败行变 resolved，返利计提行落库且已入账（credited）。
func TestRebateFailureBatch9aRetryResolves(t *testing.T) {
	pool, s, _ := rebateFailuresBatch9aSetup(t, true)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, rebateFailuresDDL); err != nil {
		t.Fatalf("建 rebate_failures 表: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO rebate_failures
		 (source, source_ref, payer_id, inviter_id, paid_amount, error, status)
		 VALUES ('wallet_topup', 'WT-9A-RETRY-1', 1, 2, 10.00, 'test failure', 'pending')`); err != nil {
		t.Fatalf("插失败行: %v", err)
	}
	resolved, failed, err := s.retryRebateFailures(ctx, 10)
	if err != nil {
		t.Fatalf("retryRebateFailures: %v", err)
	}
	if resolved != 1 || failed != 0 {
		t.Fatalf("resolved=%d failed=%d，想 1/0", resolved, failed)
	}
	var status string
	if err := pool.QueryRow(ctx,
		`SELECT status FROM rebate_failures WHERE source_ref = 'WT-9A-RETRY-1'`).Scan(&status); err != nil {
		t.Fatalf("失败行状态查询: %v", err)
	}
	if status != "resolved" {
		t.Fatalf("失败行状态 = %q，想 resolved", status)
	}
	var accrualStatus, rebateAmount string
	if err := pool.QueryRow(ctx,
		`SELECT status, rebate_amount::text FROM invite_rebate_accruals
		 WHERE source = 'wallet_topup' AND source_ref = 'WT-9A-RETRY-1'`).Scan(&accrualStatus, &rebateAmount); err != nil {
		t.Fatalf("计提行查询: %v", err)
	}
	if accrualStatus != "credited" || rebateAmount != "0.50" {
		t.Fatalf("计提行 = %s/%s，想 credited/0.50（$10×5%%）", accrualStatus, rebateAmount)
	}
}

// 重试无返利可计提的失败行（付款人无邀请人）也应标记 resolved，
// 不得无限滞留 pending。
func TestRebateFailureBatch9aRetryNoInviterResolves(t *testing.T) {
	pool, s, _ := rebateFailuresBatch9aSetup(t, true)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, rebateFailuresDDL); err != nil {
		t.Fatalf("建 rebate_failures 表: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO web_users (id, username) VALUES (3, 'noinviter');
		 INSERT INTO rebate_failures
		 (source, source_ref, payer_id, paid_amount, error, status)
		 VALUES ('wallet_topup', 'WT-9A-NOINV-1', 3, 10.00, 'test failure', 'pending')`); err != nil {
		t.Fatalf("插失败行: %v", err)
	}
	resolved, failed, err := s.retryRebateFailures(ctx, 10)
	if err != nil {
		t.Fatalf("retryRebateFailures: %v", err)
	}
	if resolved != 1 || failed != 0 {
		t.Fatalf("resolved=%d failed=%d，想 1/0", resolved, failed)
	}
}

// H4 钱包侧一半：回调缺 money 字段必须拒绝入账并记 Error，
// 不得跳过金额校验照常发货。
func TestTopupBatch9aMissingMoneyRejected(t *testing.T) {
	pool, s, buf := rebateFailuresBatch9aSetup(t, true)
	ctx := context.Background()
	rebateFailuresBatch9aTopupOrder(t, pool, "WT-9A-NOMONEY-1")
	out, _ := s.topupNotifyCore(ctx,
		map[string]string{"out_trade_no": "WT-9A-NOMONEY-1", "trade_no": "T1"}, false)
	if out != "fail" {
		t.Fatalf("缺 money 回调 = %q，想 fail", out)
	}
	var status string
	if err := pool.QueryRow(ctx,
		`SELECT status FROM wallet_topup_orders WHERE order_no = 'WT-9A-NOMONEY-1'`).Scan(&status); err != nil {
		t.Fatalf("订单状态查询: %v", err)
	}
	if status != "pending" {
		t.Fatalf("订单状态 = %q，想 pending（未入账）", status)
	}
	var count int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM user_wallet_balances WHERE user_id = 1`).Scan(&count); err != nil {
		t.Fatalf("余额行查询: %v", err)
	}
	if count != 0 {
		t.Fatalf("缺 money 回调入了账，余额行 = %d，想 0", count)
	}
	if !strings.Contains(buf.String(), "ERROR") ||
		!strings.Contains(buf.String(), "缺金额") {
		t.Fatalf("没有缺金额 Error 日志，实得日志：\n%s", buf.String())
	}
}

// 正对照：带正确 money 的回调仍照常入账（H4 改动不得误伤正常回调）。
func TestTopupBatch9aMoneyPresentStillWorks(t *testing.T) {
	pool, s, _ := rebateFailuresBatch9aSetup(t, true)
	ctx := context.Background()
	rebateFailuresBatch9aTopupOrder(t, pool, "WT-9A-OK-1")
	out, _ := s.topupNotifyCore(ctx,
		map[string]string{"out_trade_no": "WT-9A-OK-1", "money": "7.20", "trade_no": "T1"}, false)
	if out != "success" {
		t.Fatalf("带 money 回调 = %q，想 success", out)
	}
	var balance string
	if err := pool.QueryRow(ctx,
		`SELECT balance::text FROM user_wallet_balances WHERE user_id = 1`).Scan(&balance); err != nil {
		t.Fatalf("余额查询: %v", err)
	}
	if balance != "1.00" {
		t.Fatalf("余额 = %s，想 1.00", balance)
	}
}
