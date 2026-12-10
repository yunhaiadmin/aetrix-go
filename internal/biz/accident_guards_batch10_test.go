package biz

// 批 10 拦事故用例：钱/流量最容易偷偷算错的 5 个角落 + 幂等双击 +
// DB 抖动注入。红先行：在基线（未修代码）上标 RED 的用例必须失败；
// 批 8/9 的修复合进来后变绿。只加测试，不改生产代码。
//
// 用例分组（与 PLAN.md §2 第 9 条、§3 混沌形态对应）：
//  1 充值汇率链：25 小时旧缓存 + 上游全挂不许用旧价成交；手动价
//    0/负数/非法串不许落到 7.2；缓冲% 为负不许反向打折。
//  3 折扣 pct 是"付费比"：pct=90 → 优惠 10%、实付 90%；pct=1 →
//    优惠 99%；pct=0/100/负数必须拒绝；发码/报价/下单/回调四处
//    口径一致（本文件钉发码校验 + 两处报价函数的一致性）。
//  4 邀请返利分层阈值：prior=$49.99 付 $10 拆段；prior 已超 $50
//    整笔 1%；阈值配置非法串不许静默按默认 $50 算。
//  5 订阅天数换算：月/年按天数授予会在闰月/闰年悄悄丢天；59 天
//    套餐的 planBaseMonths 与续费价。
//  6 并发同一幂等键双击：两次并发请求只产生一笔订单/一次扣款。
//  7 DB 抖动注入：续费路径 DB 报错时失败必须留痕、不得静默归
//    为 skipped（流量刷盘/门禁判定见 proto 包同名文件）。
//  8 容器 TZ=UTC 边界：周期边界用例在 TZ=UTC 下跑（biz 侧的
//    periodBounds 是 UTC 实现，此处钉它与上海墙钟期望的一致性）。
//
// 真库用例走 MB_TEST_DATABASE_URL 门控（未设自动 skip）；纯函数
// 用例不触库。

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

const batch10Secret = "batch10-accident-guard-test-secret"

const batch10Schema = `
	DROP TABLE IF EXISTS exchange_discount_credits;
	DROP TABLE IF EXISTS invite_promoter_profiles;
	DROP TABLE IF EXISTS invite_rebate_accruals;
	DROP TABLE IF EXISTS invitation_records;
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
		operator_id bigint, idempotency_key text UNIQUE,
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
		reversed_at timestamp,
		UNIQUE (source, source_ref));
	CREATE TABLE invite_promoter_profiles (
		user_id bigint PRIMARY KEY, is_disabled boolean,
		rebate_percent_override bigint);
	CREATE TABLE exchange_discount_credits (
		id bigserial PRIMARY KEY, user_id bigint NOT NULL,
		discount_pct bigint NOT NULL, status text NOT NULL DEFAULT 'unused',
		expires_at timestamp, used_order_id text);
	INSERT INTO web_users (id, username) VALUES (1, 'batch10invitee'), (2, 'batch10inviter');
	INSERT INTO user_wallet_balances (user_id, balance) VALUES (1, 100), (2, 0);
	INSERT INTO system_configs (key, value) VALUES
		('payment_gateway_url', 'https://pay.example'),
		('payment_partner_id', 'testpid'),
		('payment_partner_key', 'testkey'),
		('site_url', 'https://example.com'),
		('wallet_topup_fee_pct', '3');`

func batch10Pool(t *testing.T) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, batch10Schema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

func batch10Server(t *testing.T, pool *pgxpool.Pool) *Server {
	t.Helper()
	return &Server{pool: pool, cfg: bizcfg.New(pool), log: slog.Default()}
}

func batch10SetConfig(t *testing.T, pool *pgxpool.Pool, kv map[string]string) {
	t.Helper()
	for k, v := range kv {
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO system_configs (key, value) VALUES ($1, $2)
			 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, k, v); err != nil {
			t.Fatalf("set config %s: %v", k, err)
		}
	}
}

func batch10Token() string {
	return "Bearer " + webauth.CreateAccessToken([]byte(batch10Secret), 1, nil, 0, "", 120)
}

// ---------- 第 1 组：充值汇率链 ----------

// 25 小时旧缓存 + 上游全挂 → 下单必须失败，不许用旧价成交。
func TestBatch10StaleRate25hUpstreamDown(t *testing.T) {
	pool := batch10Pool(t)
	s := batch10Server(t, pool)
	batch10SetConfig(t, pool, map[string]string{
		"wallet_topup_rate_manual_override": "false",
		"wallet_topup_rate_auto":            "7.15",
		"wallet_topup_rate_fetched_at":      shanghaiNowNaive().Add(-25 * time.Hour).Format("2006-01-02T15:04:05"),
		"wallet_topup_rate_buffer_pct":      "2",
	})
	oldSources := topupRateSources
	topupRateSources = []string{"http://127.0.0.1:1/unreachable"}
	t.Cleanup(func() { topupRateSources = oldSources })
	rate, err := s.topupEffectiveRate(context.Background(), pool)
	if err == nil {
		t.Fatalf("RED: 25 小时旧缓存 + 上游全挂仍成交，effective rate = %s（不许用旧价成交，应报错）", rate)
	}
}

// 手动价为 0/负数/非法串 → 必须报错，不许落到 7.2。
func TestBatch10ManualRateInvalid(t *testing.T) {
	pool := batch10Pool(t)
	s := batch10Server(t, pool)
	for _, bad := range []string{"0", "-5", "abc", ""} {
		batch10SetConfig(t, pool, map[string]string{
			"wallet_topup_rate_manual_override": "true",
			"wallet_topup_cny_rate":             bad,
		})
		rate, err := s.topupEffectiveRate(context.Background(), pool)
		if err == nil {
			t.Fatalf("RED: 手动价 %q 仍成交，effective rate = %s（不许静默落到 7.2，应报错）", bad, rate)
		}
	}
}

// 缓冲% 为负数 → 不许反向打折（有效汇率不得低于市场价）。
func TestBatch10NegativeBufferPct(t *testing.T) {
	pool := batch10Pool(t)
	s := batch10Server(t, pool)
	batch10SetConfig(t, pool, map[string]string{
		"wallet_topup_rate_manual_override": "true",
		"wallet_topup_cny_rate":             "7.2",
		"wallet_topup_rate_buffer_pct":      "-50",
	})
	rate, err := s.topupEffectiveRate(context.Background(), pool)
	if err != nil {
		t.Fatalf("negative buffer: unexpected err: %v", err)
	}
	if rate != "7.200000" {
		t.Fatalf("RED: 缓冲 -50%% 时 effective rate = %s，want 7.200000（缓冲为负不许反向打折，须钳到 0）", rate)
	}
}

// 对照组：正常缓冲 2% → 7.2 * 1.02 = 7.344000。
func TestBatch10PositiveBufferPct(t *testing.T) {
	pool := batch10Pool(t)
	s := batch10Server(t, pool)
	batch10SetConfig(t, pool, map[string]string{
		"wallet_topup_rate_manual_override": "true",
		"wallet_topup_cny_rate":             "7.2",
		"wallet_topup_rate_buffer_pct":      "2",
	})
	rate, err := s.topupEffectiveRate(context.Background(), pool)
	if err != nil {
		t.Fatalf("positive buffer: %v", err)
	}
	if rate != "7.344000" {
		t.Fatalf("effective rate = %s, want 7.344000", rate)
	}
}

// ---------- 第 3 组：折扣 pct 是"付费比" ----------

// pct=90 → 优惠 10%、实付 90%；pct=1 → 优惠 99%、实付 1%。
// 两处报价函数口径必须一致。
func TestBatch10DiscountPctSemantics(t *testing.T) {
	for _, tc := range []struct {
		pct          int64
		wantDiscount string
		wantPaid     string
	}{
		{90, "10.00", "90.00"},
		{1, "99.00", "1.00"},
	} {
		d, p := exchangeDiscountAmount("100.00", tc.pct)
		if d != tc.wantDiscount || p != tc.wantPaid {
			t.Fatalf("exchangeDiscountAmount(100.00, %d) = (%s, %s), want (%s, %s)",
				tc.pct, d, p, tc.wantDiscount, tc.wantPaid)
		}
		c := &couponRow{DiscountType: "percent", Value: fmt.Sprintf("%d", tc.pct)}
		d2, p2 := couponCompute("100.00", c)
		if d2 != tc.wantDiscount || p2 != tc.wantPaid {
			t.Fatalf("couponCompute(100.00, pct=%d) = (%s, %s), want (%s, %s)",
				tc.pct, d2, p2, tc.wantDiscount, tc.wantPaid)
		}
	}
}

// pct=0/100/负数：两处报价函数不得各行其是（基线：exchange 钳
// [1,99]、coupon 钳 [0,100]，同一 pct 算出不同优惠）。
func TestBatch10DiscountPctOutOfRangeAgrees(t *testing.T) {
	for _, pct := range []int64{0, 100, -5} {
		d1, p1 := exchangeDiscountAmount("100.00", pct)
		c := &couponRow{DiscountType: "percent", Value: fmt.Sprintf("%d", pct)}
		d2, p2 := couponCompute("100.00", c)
		if d1 != d2 || p1 != p2 {
			t.Fatalf("RED: pct=%d 时两处口径不一致：exchange=(%s,%s) coupon=(%s,%s)（越界 pct 必须同一口径拒绝或同一口径处理）",
				pct, d1, p1, d2, p2)
		}
	}
}

// 发码校验：百分比 value 必须在 1~99（100 = 实付 100%、优惠 0，
// 是无意义的券，必须拒绝；0/负数/101 已拒绝，对照）。
func TestBatch10CouponPercentValidation(t *testing.T) {
	if msg := validateCouponDiscount("percent", 100); msg == "" {
		t.Fatal("RED: percent value=100 应被拒绝（实付 100%、优惠为 0 的券无意义），实际放行")
	}
	for _, bad := range []float64{0, -5, 101, 90.5} {
		if msg := validateCouponDiscount("percent", bad); msg == "" {
			t.Fatalf("percent value=%v 应被拒绝，实际放行", bad)
		}
	}
	if msg := validateCouponDiscount("percent", 90); msg != "" {
		t.Fatalf("percent value=90 应放行，实际拒绝：%s", msg)
	}
}

// bestDiscountCredit 取 discount_pct 最小者 = 优惠最大者（ORDER BY
// ASC 与直觉相反，钉死该口径）。
func TestBatch10BestDiscountCreditPicksLowestPct(t *testing.T) {
	pool := batch10Pool(t)
	s := batch10Server(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`INSERT INTO exchange_discount_credits (user_id, discount_pct, status)
		 VALUES (1, 90, 'unused'), (1, 50, 'unused')`); err != nil {
		t.Fatalf("seed credits: %v", err)
	}
	row, err := s.bestDiscountCredit(ctx, 1)
	if err != nil {
		t.Fatalf("bestDiscountCredit: %v", err)
	}
	if row == nil || row.DiscountPct == nil || *row.DiscountPct != 50 {
		t.Fatalf("bestDiscountCredit pct = %v, want 50（最小 pct = 最大优惠）", row)
	}
}

// ---------- 第 4 组：邀请返利分层阈值 ----------

// prior=$49.99 付 $10 → $0.01×5% + $9.99×1% = $0.10。
func TestBatch10RebateTieredSplit(t *testing.T) {
	if got := computeRebateTiered("10.00", 5, 1, "49.99", "50.00"); got != "0.10" {
		t.Fatalf("computeRebateTiered(10.00, prior 49.99) = %s, want 0.10", got)
	}
}

// prior 已超 $50 → 整笔 1%。
func TestBatch10RebateTieredOverThreshold(t *testing.T) {
	if got := computeRebateTiered("10.00", 5, 1, "60.00", "50.00"); got != "0.10" {
		t.Fatalf("computeRebateTiered(10.00, prior 60.00) = %s, want 0.10", got)
	}
	if got := computeRebateTiered("10.00", 5, 1, "50.00", "50.00"); got != "0.10" {
		t.Fatalf("computeRebateTiered(10.00, prior 50.00) = %s, want 0.10", got)
	}
}

// 全链路：prior 跨订阅/充值两源累计 $49.99，再付 $10 → 拆段 $0.10。
func TestBatch10RebateTieredEndToEnd(t *testing.T) {
	pool := batch10Pool(t)
	s := batch10Server(t, pool)
	ctx := context.Background()
	batch10SetConfig(t, pool, map[string]string{
		"wallet_invite_rebate_percent":        "5",
		"wallet_invite_rebate_mode":           "tiered",
		"wallet_invite_rebate_tier_threshold": "5000",
		"wallet_invite_rebate_tier_percent":   "1",
		"wallet_invite_rebate_cap":            "0",
	})
	if _, err := pool.Exec(ctx,
		`INSERT INTO invitation_records (inviter_id, invitee_id) VALUES (2, 1);
		 INSERT INTO invite_rebate_accruals
		   (inviter_id, invitee_id, source, source_ref, paid_amount, rebate_amount, percent, status, created_at, reversal_owed)
		 VALUES (2, 1, 'subscription_order', 'SUB-1', 40.00, 2.00, 5, 'credited', now(), false),
		        (2, 1, 'wallet_topup', 'WT-1', 9.99, 0.50, 5, 'credited', now(), false)`); err != nil {
		t.Fatalf("seed prior: %v", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	accrual, err := s.recordPaymentRebate(ctx, tx, 1, rebateSourceTopup, "WT-2", "10.00")
	if err != nil {
		t.Fatalf("recordPaymentRebate: %v", err)
	}
	if accrual == nil {
		t.Fatal("recordPaymentRebate 回 nil：$10 付费应计提返利")
	}
	if accrual.RebateAmount != "0.10" {
		t.Fatalf("rebate = %s, want 0.10（$0.01×5%% + $9.99×1%%）", accrual.RebateAmount)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

// 阈值配置为非法串 → 不许静默按默认 $50 计提，必须报错。
// （口径判断点：若批 8/9 把校验改到管理端写时，本用例需随 rebase 调整，见回传。）
func TestBatch10RebateIllegalThreshold(t *testing.T) {
	pool := batch10Pool(t)
	s := batch10Server(t, pool)
	ctx := context.Background()
	batch10SetConfig(t, pool, map[string]string{
		"wallet_invite_rebate_percent":        "5",
		"wallet_invite_rebate_mode":           "tiered",
		"wallet_invite_rebate_tier_threshold": "abc",
		"wallet_invite_rebate_tier_percent":   "1",
		"wallet_invite_rebate_cap":            "0",
	})
	if _, err := pool.Exec(ctx,
		`INSERT INTO invitation_records (inviter_id, invitee_id) VALUES (2, 1)`); err != nil {
		t.Fatalf("seed invite: %v", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	accrual, err := s.recordPaymentRebate(ctx, tx, 1, rebateSourceTopup, "WT-3", "10.00")
	if err == nil {
		t.Fatalf("RED: 阈值配置为非法串 'abc' 仍静默计提（rebate=%v），应报错、不得按默认 $50 算",
			accrualRebate(accrual))
	}
}

func accrualRebate(a *accrualRow) string {
	if a == nil {
		return "<nil>"
	}
	return a.RebateAmount
}

// ---------- 第 5 组：订阅天数换算 ----------

// 按天授予 + 日历月/年错位：1 月 31 日买 1 个月（30 天）→
// 基线到期 3 月 2 日；按自然月应为 2 月 28 日。
// 2027-03-01 买年付（365 天）→ 基线到期 2028-02-29；
// 按自然年应为 2028-03-01（闰年丢 1 天）。
func TestBatch10GrantDaysCalendarDrift(t *testing.T) {
	cases := []struct {
		start  time.Time
		months int64
		want   string
	}{
		{time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC), 1, "2026-02-28"},
		{time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC), 12, "2028-03-01"},
		{time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC), 1, "2028-03-29"},
	}
	for _, tc := range cases {
		end := tc.start.AddDate(0, 0, int(monthsGrantDays(tc.start, tc.months)))
		if got := end.Format("2006-01-02"); got != tc.want {
			t.Fatalf("RED: %s 买 %d 个月，到期 %s，want %s（按天授予跨月/闰年漂移）",
				tc.start.Format("2006-01-02"), tc.months, got, tc.want)
		}
	}
}

// 对照组：闰年 2 月 29 日买年付，按天 365 天与自然年同日。
func TestBatch10GrantDaysLeapYearSameDay(t *testing.T) {
	end := time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC).AddDate(0, 0, int(monthsGrantDays(time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC), 12)))
	if got := end.Format("2006-01-02"); got != "2029-02-28" {
		t.Fatalf("2028-02-29 买年付到期 %s, want 2029-02-28", got)
	}
}

// 59 天套餐：planBaseMonths 与续费价。
func TestBatch10PlanBaseMonths59Days(t *testing.T) {
	days := int64(59)
	p := &planRow{Price: "59.00", DurationDays: &days}
	if got := planBaseMonths(p); got != 2 {
		t.Fatalf("planBaseMonths(59 天) = %d, want 2", got)
	}
	if got := planMonthlyPrice(p); got != "29.50" {
		t.Fatalf("planMonthlyPrice(59 天/$59) = %s, want 29.50", got)
	}
	if got := monthsListPrice(p, 2); got != "59.00" {
		t.Fatalf("monthsListPrice(59 天套餐, 2 个月) = %s, want 59.00", got)
	}
}

// 12 个月续费按 11 个月计价（年付优惠口径）。
func TestBatch10MonthsListPriceAnnual(t *testing.T) {
	days := int64(365)
	p := &planRow{Price: "120.00", DurationDays: &days}
	if got := planBaseMonths(p); got != 12 {
		t.Fatalf("planBaseMonths(365 天) = %d, want 12", got)
	}
	if got := monthsListPrice(p, 12); got != "110.00" {
		t.Fatalf("monthsListPrice(年付, 12 个月) = %s, want 110.00", got)
	}
}

// ---------- 第 6 组：并发同一幂等键双击 ----------

// 充值下单两次并发带同一 idempotency_key → 只产生一笔订单。
// 基线：hTopupCreate 无幂等键口径，两次请求各建一单。
func TestBatch10TopupDoubleClickSameIdemKey(t *testing.T) {
	pool := batch10Pool(t)
	s := New(pool, slog.Default(), batch10Secret)
	h := s.Handler()
	batch10SetConfig(t, pool, map[string]string{
		"wallet_topup_rate_manual_override": "true",
		"wallet_topup_cny_rate":             "7.2",
	})
	body := `{"amount_usd":"10","payment_method":"alipay","idempotency_key":"batch10-dup-001"}`
	post := func() (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/api/user/wallet/topup/orders", strings.NewReader(body))
		req.Header.Set("Authorization", batch10Token())
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([][2]any, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			code, resp := post()
			results[i] = [2]any{code, resp}
		}(i)
	}
	close(start)
	wg.Wait()
	for i, r := range results {
		if r[0].(int) != 200 {
			t.Fatalf("第 %d 次请求 code = %d (%v)，want 200", i, r[0].(int), r[1])
		}
	}
	var n int64
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM wallet_topup_orders WHERE user_id = 1`).Scan(&n); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if n != 1 {
		t.Fatalf("RED: 同一幂等键并发双击产生 %d 笔订单，want 1", n)
	}
}

// 对照组：钱包扣款的幂等回放已正确——同一键第二次扣款不重复落账。
func TestBatch10WalletDebitIdemReplay(t *testing.T) {
	pool := batch10Pool(t)
	s := batch10Server(t, pool)
	ctx := context.Background()
	note := "batch10 扣款对照"
	ref := "batch10-ref"
	tx1, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin1: %v", err)
	}
	e1, replayed1, err := s.walletDebitFull(ctx, tx1, 1, "10.00", "subscription_purchase", &ref, &note, nil, "batch10-debit-001", false)
	if err != nil {
		tx1.Rollback(ctx)
		t.Fatalf("第一次扣款: %v", err)
	}
	if replayed1 || e1 == nil {
		tx1.Rollback(ctx)
		t.Fatalf("第一次扣款 replayed=%v entry=%v，want 正常落账", replayed1, e1)
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatalf("commit1: %v", err)
	}
	tx2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin2: %v", err)
	}
	defer tx2.Rollback(ctx)
	e2, replayed2, err := s.walletDebitFull(ctx, tx2, 1, "10.00", "subscription_purchase", &ref, &note, nil, "batch10-debit-001", false)
	if err != nil {
		t.Fatalf("第二次同键扣款应回放、不得报错：%v", err)
	}
	if !replayed2 || e2 == nil || e2.ID != e1.ID {
		t.Fatalf("第二次同键扣款 replayed=%v entry=%v，want 回放首笔（id=%d）", replayed2, e2, e1.ID)
	}
	var bal string
	if err := pool.QueryRow(ctx,
		`SELECT balance::text FROM user_wallet_balances WHERE user_id = 1`).Scan(&bal); err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal != "90" && bal != "90.00" {
		t.Fatalf("余额 = %s，want 90（只扣一次）", bal)
	}
}

// ---------- 第 7 组：DB 抖动注入（biz 侧：续费） ----------

// 续费路径 DB 报错（Begin 即失败）→ 失败必须留痕，不得静默归为
// skipped。批 9a 落地形态：系统错误仍记 outcome "skipped"，但带
// 分级 reason "tx_begin_failed"（Error 级日志 + 轮次汇总 reasons
// 计数），与用户侧跳过可区分。本用例钉该落地形态：reason 必须是
// 系统级 tx_begin_failed；裸 skipped（reason 为空）或 reason 非
// 系统级即失败。outcome 为 "failed" 的更严格形态亦接受。
func TestBatch10RenewOneDeadDBSystemReason(t *testing.T) {
	ctx := context.Background()
	dead, err := pgxpool.New(ctx, "postgres://postgres@127.0.0.1:1/batch10?connect_timeout=2")
	if err != nil {
		t.Fatalf("dead pool: %v", err)
	}
	defer dead.Close()
	s := &Server{pool: dead, cfg: bizcfg.New(dead), log: slog.Default()}
	end := time.Now().Add(24 * time.Hour)
	planID := int64(1)
	sub := &subRow{ID: 1, UserID: 1, PlanID: &planID, EndDate: &end}
	outcome, reason, _ := s.renewOne(ctx, sub, time.Now())
	if outcome == "failed" {
		return
	}
	if outcome != "skipped" || reason != renewReasonTxBeginFailed {
		t.Fatalf("续费 DB 报错（Begin 失败）outcome = %q reason = %q，want failed，或 skipped + 系统 reason tx_begin_failed（失败须留痕、不得静默跳过）", outcome, reason)
	}
}

// ---------- 第 8 组：容器 TZ=UTC 边界（biz 侧） ----------

// biz periodBounds 是 UTC 实现：锚点 31、北京时间 2026-03-31
// 00:30（= UTC 03-30 16:30）播放，上海墙钟周期应为 [03-31, 04-30)。
// 基线 UTC 口径算出 [02-28, 03-31)——播放虽在"某个"周期内，
// 但周期身份错了（新周期第一天的播放被算进旧周期）。
func TestBatch10BizPeriodBoundsUTCContainer(t *testing.T) {
	oldLocal := time.Local
	time.Local = time.UTC
	defer func() { time.Local = oldLocal }()
	cst := time.FixedZone("CST", 8*3600)
	play := time.Date(2026, 3, 31, 0, 30, 0, 0, cst)
	start, end := periodBounds(31, play)
	if got := start.In(cst).Format("2006-01-02"); got != "2026-03-31" {
		t.Fatalf("RED: TZ=UTC 下 periodBounds(31, 北京时间 03-31 00:30) 周期起点 = %s（上海墙钟），want 2026-03-31（基线 UTC 口径把新周期首日算进旧周期 [02-28, 03-31)）", got)
	}
	if got := end.In(cst).Format("2006-01-02"); got != "2026-04-30" {
		t.Fatalf("RED: TZ=UTC 下 periodBounds(31, 北京时间 03-31 00:30) 周期终点 = %s（上海墙钟），want 2026-04-30", got)
	}
	play2 := time.Date(2026, 3, 1, 0, 30, 0, 0, cst)
	start2, end2 := periodBounds(31, play2)
	if got := start2.In(cst).Format("2006-01-02"); got != "2026-02-28" {
		t.Fatalf("RED: TZ=UTC 下 periodBounds(31, 北京时间 03-01 00:30) 周期起点 = %s（上海墙钟），want 2026-02-28（2 月锚点钳制）", got)
	}
	if got := end2.In(cst).Format("2006-01-02"); got != "2026-03-31" {
		t.Fatalf("RED: TZ=UTC 下 periodBounds(31, 北京时间 03-01 00:30) 周期终点 = %s（上海墙钟），want 2026-03-31", got)
	}
}
