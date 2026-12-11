package biz

// 充值赠金（双十二活动）回归：
//   - 配置驱动：wallet_topup_bonus_pct / _start / _end / _label，
//     缺省 0%＝关闭、行为与现在完全一致；
//   - 下单快照：活动期内下单、活动后付款照送；期外下单不送；
//   - 赠金独立列 bonus_usd_fen、独立流水 kind=topup_bonus，
//     不进 credit_usd_fen——福利门槛（sum credit_usd_fen）与
//     邀请返利（paid_amount=amount_usd_fen）只认实际支付本金；
//   - 回调重放不重复发赠金；法币（带手续费）与数字货币同送。
//
// 真库部分走 MB_TEST_DATABASE_URL 门控（未设自动 skip），复用
// crypto_topup_test 的 schema（订单表故意不带赠金列，验证列
// 自愈 ensure）与签名/余额 helper。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestTopupBonusFen 赠金取整：美分四舍五入（half up）。
func TestTopupBonusFen(t *testing.T) {
	cases := []struct{ amount, pct, want int64 }{
		{1000, 10, 100}, // $10 送 $1
		{100, 10, 10},   // $1 送 $0.10
		{105, 10, 11},   // 10.5 美分进位
		{104, 10, 10},   // 10.4 美分舍去
		{115, 10, 12},   // 11.5 美分进位
		{1000, 0, 0},    // 关闭
		{1000, -5, 0},   // 负百分比按关闭
		{0, 10, 0},
		{7000, 10, 700},
	}
	for _, c := range cases {
		if got := topupBonusFen(c.amount, c.pct); got != c.want {
			t.Fatalf("topupBonusFen(%d,%d) = %d, want %d",
				c.amount, c.pct, got, c.want)
		}
	}
}

// TestTopupBonusActivePct 活动窗口 [start, end)：边界、空界、
// 非法时间 fail-closed、0% 关闭。
func TestTopupBonusActivePct(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	base := walletCfg{TopupBonusPct: 10,
		TopupBonusStart: "2026-12-11 00:00:00",
		TopupBonusEnd:   "2026-12-13 00:00:00"}
	if got := topupBonusActivePct(base, now); got != 10 {
		t.Fatalf("in window = %d, want 10", got)
	}
	atStart := base
	if got := topupBonusActivePct(atStart,
		time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)); got != 10 {
		t.Fatalf("at start = %d, want 10 (inclusive)", got)
	}
	if got := topupBonusActivePct(base,
		time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)); got != 0 {
		t.Fatalf("at end = %d, want 0 (exclusive)", got)
	}
	if got := topupBonusActivePct(base,
		time.Date(2026, 12, 10, 23, 59, 59, 0, time.UTC)); got != 0 {
		t.Fatalf("before start = %d, want 0", got)
	}
	open := walletCfg{TopupBonusPct: 10}
	if got := topupBonusActivePct(open, now); got != 10 {
		t.Fatalf("open window = %d, want 10", got)
	}
	off := base
	off.TopupBonusPct = 0
	if got := topupBonusActivePct(off, now); got != 0 {
		t.Fatalf("pct 0 = %d, want 0", got)
	}
	bad := base
	bad.TopupBonusEnd = "not-a-time"
	if got := topupBonusActivePct(bad, now); got != 0 {
		t.Fatalf("invalid end = %d, want 0 (fail-closed)", got)
	}
	dateOnly := walletCfg{TopupBonusPct: 10,
		TopupBonusStart: "2026-12-11", TopupBonusEnd: "2026-12-13"}
	if got := topupBonusActivePct(dateOnly, now); got != 10 {
		t.Fatalf("date-only window = %d, want 10", got)
	}
}

// bonusSetup 在 crypto schema 上补赠金配置（窗口相对当前上海
// 时间）与邀请人（返利口径核查用）。
func bonusSetup(t *testing.T, pct int64, start, end string) (*pgxpool.Pool, http.Handler) {
	t.Helper()
	pool, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	ctx := context.Background()
	_, err := pool.Exec(ctx, `INSERT INTO system_configs (key, value) VALUES
		('wallet_topup_bonus_pct', $1),
		('wallet_topup_bonus_start', $2),
		('wallet_topup_bonus_end', $3),
		('wallet_topup_bonus_label', '双十二 · 充值送 {pct}% 赠金')
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		fmt.Sprint(pct), start, end)
	if err != nil {
		t.Fatalf("bonus config: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO web_users (id, username) VALUES (2, 'inviter')
		 ON CONFLICT (id) DO NOTHING`); err != nil {
		t.Fatalf("inviter: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS invite_promoter_profiles (
		user_id bigint PRIMARY KEY, is_disabled boolean NOT NULL DEFAULT false,
		rebate_percent_override bigint, created_at timestamp, updated_at timestamp)`); err != nil {
		t.Fatalf("promoter profiles: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO invitation_records (inviter_id, invitee_id) VALUES (2, 1)`); err != nil {
		t.Fatalf("invitation: %v", err)
	}
	return pool, h
}

func bonusWindow() (string, string) {
	now := shanghaiNowNaive()
	return now.Add(-time.Hour).Format("2006-01-02 15:04:05"),
		now.Add(time.Hour).Format("2006-01-02 15:04:05")
}

func bonusCreate(t *testing.T, h http.Handler, amount, method string) (int, map[string]any) {
	t.Helper()
	body := fmt.Sprintf(`{"amount_usd":%q,"payment_method":%q}`, amount, method)
	req := httptest.NewRequest("POST", "/api/user/wallet/topup/orders",
		strings.NewReader(body))
	req.Header.Set("Authorization", cryptoTopupToken())
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("create resp not json: %v (%s)", err, rec.Body.String())
	}
	return rec.Code, out
}

func bonusLedgerKinds(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT kind || ':' || amount::text FROM wallet_ledger
		 WHERE user_id = 1 ORDER BY id`)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("ledger scan: %v", err)
		}
		got = append(got, s)
	}
	return got
}

// TestTopupBonusFiatInWindow 法币活动期内：$10 本金 + $1 赠金，
// 手续费口径不变（应付 ¥74.16＝10×7.2×1.03），回调重放不
// 重复发，福利门槛与返利只认本金。
func TestTopupBonusFiatInWindow(t *testing.T) {
	start, end := bonusWindow()
	pool, h := bonusSetup(t, 10, start, end)
	code, out := bonusCreate(t, h, "10", "alipay")
	if code != 200 {
		t.Fatalf("create code = %d (%v)", code, out)
	}
	if out["bonus_usd_fen"] != float64(100) || out["bonus_pct"] != float64(10) {
		t.Fatalf("create bonus snapshot = %v", out)
	}
	// 应付含 3% 手续费与 2% 汇率缓冲：10×7.2×1.02×1.03=75.64，
	// 赠金不抵手续费、手续费不吃赠金（本金入账仍 $10）。
	if out["amount_cny"] != "75.64" || out["credit_usd"] != "10.00" {
		t.Fatalf("fee/principal changed: %v", out)
	}
	orderNo, _ := out["order_no"].(string)
	var bonusFen, bonusPct int64
	if err := pool.QueryRow(context.Background(),
		`SELECT bonus_usd_fen, bonus_pct_snapshot FROM wallet_topup_orders
		 WHERE order_no = $1`, orderNo).Scan(&bonusFen, &bonusPct); err != nil {
		t.Fatalf("order bonus cols: %v", err)
	}
	if bonusFen != 100 || bonusPct != 10 {
		t.Fatalf("order bonus = %d/%d, want 100/10", bonusFen, bonusPct)
	}
	params := map[string]string{
		"pid": "testpid", "trade_no": "T-BONUS-1",
		"out_trade_no": orderNo, "type": "alipay",
		"name": "钱包充值", "money": "75.64",
		"trade_status": "TRADE_SUCCESS",
	}
	if reply := cryptoNotify(t, h, "/api/user/wallet/topup/notify",
		"testkey", params); reply != "success" {
		t.Fatalf("notify = %q", reply)
	}
	if bal := cryptoBalance(t, pool); bal != "11.00" {
		t.Fatalf("balance = %s, want 11.00", bal)
	}
	kinds := bonusLedgerKinds(t, pool)
	if len(kinds) != 2 || kinds[0] != "recharge:10.00" ||
		kinds[1] != "topup_bonus:1.00" {
		t.Fatalf("ledger = %v", kinds)
	}
	// 回调重放：余额与流水不变。
	if reply := cryptoNotify(t, h, "/api/user/wallet/topup/notify",
		"testkey", params); reply != "success" {
		t.Fatalf("replay notify = %q", reply)
	}
	if bal := cryptoBalance(t, pool); bal != "11.00" {
		t.Fatalf("balance after replay = %s, want 11.00", bal)
	}
	if kinds := bonusLedgerKinds(t, pool); len(kinds) != 2 {
		t.Fatalf("ledger after replay = %v", kinds)
	}
	// 福利门槛口径：sum(credit_usd_fen) 只认本金 1000。
	var paidFen int64
	if err := pool.QueryRow(context.Background(),
		`SELECT coalesce(sum(credit_usd_fen),0) FROM wallet_topup_orders
		 WHERE user_id = 1 AND status = 'paid'`).Scan(&paidFen); err != nil {
		t.Fatalf("welfare sum: %v", err)
	}
	if paidFen != 1000 {
		t.Fatalf("welfare paid fen = %d, want 1000 (bonus excluded)", paidFen)
	}
	// 邀请返利口径：paid_amount 只认本金 $10。
	var rebatePaid string
	err := pool.QueryRow(context.Background(),
		`SELECT paid_amount::text FROM invite_rebate_accruals
		 WHERE invitee_id = 1 ORDER BY id DESC LIMIT 1`).Scan(&rebatePaid)
	if err != nil {
		t.Fatalf("rebate accrual: %v", err)
	}
	if rebatePaid != "10.00" {
		t.Fatalf("rebate paid_amount = %s, want 10.00 (bonus excluded)", rebatePaid)
	}
}

// TestTopupBonusCryptoInWindow 数字货币同送（免手续费口径不变）。
func TestTopupBonusCryptoInWindow(t *testing.T) {
	start, end := bonusWindow()
	pool, h := bonusSetup(t, 10, start, end)
	code, out := bonusCreate(t, h, "10", "usdt.tron")
	if code != 200 {
		t.Fatalf("create code = %d (%v)", code, out)
	}
	if out["bonus_usd_fen"] != float64(100) || out["fee_pct"] != float64(0) {
		t.Fatalf("crypto bonus/fee = %v", out)
	}
	orderNo, _ := out["order_no"].(string)
	reply := cryptoNotify(t, h, "/api/user/wallet/topup/notify/crypto",
		"usdtsecret", map[string]string{
			"pid": "1000", "trade_no": "T-BONUS-2",
			"out_trade_no": orderNo, "type": "usdt.tron",
			"name": "钱包充值", "money": "10.00",
			"trade_status": "TRADE_SUCCESS",
		})
	if reply != "success" {
		t.Fatalf("notify = %q", reply)
	}
	if bal := cryptoBalance(t, pool); bal != "11.00" {
		t.Fatalf("balance = %s, want 11.00", bal)
	}
}

// TestTopupBonusSnapshotSurvivesWindowEnd 期内下单、活动关闭
// 后付款：快照照送。
func TestTopupBonusSnapshotSurvivesWindowEnd(t *testing.T) {
	start, end := bonusWindow()
	pool, h := bonusSetup(t, 10, start, end)
	code, out := bonusCreate(t, h, "10", "alipay")
	if code != 200 {
		t.Fatalf("create code = %d (%v)", code, out)
	}
	orderNo, _ := out["order_no"].(string)
	// 活动结束＋百分比清零后才付款。
	if _, err := pool.Exec(context.Background(),
		`UPDATE system_configs SET value = '0'
		 WHERE key = 'wallet_topup_bonus_pct'`); err != nil {
		t.Fatalf("close promo: %v", err)
	}
	reply := cryptoNotify(t, h, "/api/user/wallet/topup/notify",
		"testkey", map[string]string{
			"pid": "testpid", "trade_no": "T-BONUS-3",
			"out_trade_no": orderNo, "type": "alipay",
			"name": "钱包充值", "money": "75.64",
			"trade_status": "TRADE_SUCCESS",
		})
	if reply != "success" {
		t.Fatalf("notify = %q", reply)
	}
	if bal := cryptoBalance(t, pool); bal != "11.00" {
		t.Fatalf("balance = %s, want 11.00 (snapshot honored)", bal)
	}
}

// TestTopupBonusOutsideWindowAndOff 期外下单与 0% 关闭：不送，
// 行为与现在完全一致（单条 recharge 流水）。
func TestTopupBonusOutsideWindowAndOff(t *testing.T) {
	now := shanghaiNowNaive()
	past := now.Add(-2 * time.Hour).Format("2006-01-02 15:04:05")
	pastEnd := now.Add(-time.Hour).Format("2006-01-02 15:04:05")
	start, end := bonusWindow()
	for _, tc := range []struct {
		name       string
		pct        int64
		start, end string
	}{
		{"outside window", 10, past, pastEnd},
		{"pct off", 0, start, end},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, h := bonusSetup(t, tc.pct, tc.start, tc.end)
			code, out := bonusCreate(t, h, "10", "alipay")
			if code != 200 {
				t.Fatalf("create code = %d (%v)", code, out)
			}
			if out["bonus_usd_fen"] != float64(0) {
				t.Fatalf("bonus = %v, want 0", out)
			}
			orderNo, _ := out["order_no"].(string)
			reply := cryptoNotify(t, h, "/api/user/wallet/topup/notify",
				"testkey", map[string]string{
					"pid": "testpid", "trade_no": "T-BONUS-4",
					"out_trade_no": orderNo, "type": "alipay",
					"name": "钱包充值", "money": "75.64",
					"trade_status": "TRADE_SUCCESS",
				})
			if reply != "success" {
				t.Fatalf("notify = %q", reply)
			}
			if bal := cryptoBalance(t, pool); bal != "10.00" {
				t.Fatalf("balance = %s, want 10.00", bal)
			}
			kinds := bonusLedgerKinds(t, pool)
			if len(kinds) != 1 || kinds[0] != "recharge:10.00" {
				t.Fatalf("ledger = %v", kinds)
			}
		})
	}
}
