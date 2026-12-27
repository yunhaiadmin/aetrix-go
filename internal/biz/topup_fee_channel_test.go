package biz

// 充值手续费分渠道 + 小数费率回归（2026-12-27）：
//   - 百分比文本严格解析为整数基点（5 → 500bp、5.5 → 550bp、5.75 →
//     575bp），全程无浮点；非法输入明确失败，不静默变 0%。
//   - computeTopupBp 与旧 computeTopup 整数口径逐分等价，5.5%/5.75%
//     金额按 ROUND_HALF_UP 取整到分。
//   - 渠道配置（alipay/wxpay/qqpay）各自生效，未配置或非法时回退全局
//     wallet_topup_fee_pct；显式 0 不触发回退；数字货币恒 0%。
//   - 订单快照：新订单写 fee_bp_snapshot（精确基点）+ fee_pct_snapshot
//     （兼容近似）；历史订单 fee_bp_snapshot NULL 时按 fee_pct_snapshot*100
//     回退、不回写。
//   - GET /api/user/wallet 的 topup 下发 fee_rate（全局默认兼容）+ 按
//     渠道的 fee_rates（数字百分比）+ fee_bps（整数基点）。
//
// 真库部分走 MB_TEST_DATABASE_URL 门控，复用 crypto_topup_test 的 schema。

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseFeePctBp(t *testing.T) {
	good := []struct {
		raw  string
		want int64
	}{
		{"0", 0}, {"0.0", 0}, {"0.00", 0}, {"0.01", 1}, {"0.1", 10},
		{"5", 500}, {"5.5", 550}, {"5.50", 550}, {"5.75", 575},
		{" 5.5 ", 550}, {"05.50", 550}, {"99.99", 9999},
		{"100", 10000}, {"100.0", 10000}, {"100.00", 10000},
	}
	for _, c := range good {
		got, ok := parseFeePctBp(c.raw)
		if !ok || got != c.want {
			t.Fatalf("parseFeePctBp(%q) = %d,%v want %d,true", c.raw, got, ok, c.want)
		}
	}
	bad := []string{
		"", "   ", "abc", "-1", "-0.5", "+5", "5.", ".5", "5.555",
		"5.5.5", "101", "100.01", "1e2", "5,5", "NaN", "Inf", "5%",
		"５", "5 5", "000100",
	}
	for _, raw := range bad {
		if got, ok := parseFeePctBp(raw); ok {
			t.Fatalf("parseFeePctBp(%q) = %d,true want invalid", raw, got)
		}
	}
}

func TestFormatFeeBpPct(t *testing.T) {
	cases := []struct {
		bp   int64
		want string
	}{
		{0, "0"}, {1, "0.01"}, {10, "0.1"}, {99, "0.99"},
		{100, "1"}, {500, "5"}, {550, "5.5"}, {575, "5.75"},
		{5500, "55"}, {5550, "55.5"}, {9999, "99.99"}, {10000, "100"},
	}
	for _, c := range cases {
		if got := formatFeeBpPct(c.bp); got != c.want {
			t.Fatalf("formatFeeBpPct(%d) = %q, want %q", c.bp, got, c.want)
		}
	}
	if raw := feeBpJSON(550).Raw; raw != "5.5" {
		t.Fatalf("feeBpJSON(550) = %q, want 5.5", raw)
	}
	if raw := feeBpJSON(300).Raw; raw != "3" {
		t.Fatalf("feeBpJSON(300) = %q, want 3 (整数不留 .0)", raw)
	}
}

func TestLegacyFeePctSnapshot(t *testing.T) {
	cases := []struct{ bp, want int64 }{
		{0, 0}, {100, 1}, {300, 3}, {500, 5}, {549, 5}, {550, 6},
		{575, 6}, {10000, 100},
	}
	for _, c := range cases {
		if got := legacyFeePctSnapshot(c.bp); got != c.want {
			t.Fatalf("legacyFeePctSnapshot(%d) = %d, want %d", c.bp, got, c.want)
		}
	}
}

// computeTopupBp 与旧 computeTopup 整数百分比逐分等价（覆盖取整边界）。
func TestComputeTopupBpMatchesLegacy(t *testing.T) {
	rates := []string{"7.2", "7.344", "6.804012", "1", "0.73"}
	amounts := []int64{100, 105, 1000, 115, 7000, 3333}
	for _, rate := range rates {
		for _, amt := range amounts {
			for _, pct := range []int64{0, 1, 3, 5, 10, 100} {
				oldCny, oldFee, oldCredit, err1 := computeTopup(amt, rate, pct)
				newCny, newFee, newCredit, err2 := computeTopupBp(amt, rate, pct*100)
				if err1 != nil || err2 != nil {
					t.Fatalf("err old=%v new=%v", err1, err2)
				}
				if oldCny != newCny || oldFee != newFee || oldCredit != newCredit {
					t.Fatalf("rate=%s amt=%d pct=%d legacy=(%d,%d,%d) bp=(%d,%d,%d)",
						rate, amt, pct, oldCny, oldFee, oldCredit, newCny, newFee, newCredit)
				}
			}
		}
	}
}

// 小数费率金额：$10 × 7.2 汇率 = ¥72 基数，按各费率 ROUND_HALF_UP。
func TestComputeTopupBpDecimalRates(t *testing.T) {
	cases := []struct {
		amtFen, bp, wantCny, wantFee int64
		rate                         string
	}{
		{1000, 500, 7560, 360, "7.2"}, // 5%: 72 × 1.05 = 75.60
		{1000, 550, 7596, 396, "7.2"}, // 5.5%: 72 × 1.055 = 75.96
		{1000, 575, 7614, 414, "7.2"}, // 5.75%: 72 × 1.0575 = 76.14
		{1000, 0, 7200, 0, "7.2"},     // 0%
		{10, 500, 11, 1, "1"},         // 10 × 1.05 = 10.5 → half up 11
		{10, 499, 10, 0, "1"},         // 10 × 1.0499 = 10.499 → 10
		{1000, 555, 7600, 400, "7.2"}, // 5.55%: 72 × 1.0555 = 75.996 → 76.00
		{105, 550, 798, 42, "7.2"},    // 7.56 × 1.055 = 7.9758 → 7.98
	}
	for _, c := range cases {
		cny, fee, credit, err := computeTopupBp(c.amtFen, c.rate, c.bp)
		if err != nil {
			t.Fatalf("computeTopupBp(%d,%s,%d) err=%v", c.amtFen, c.rate, c.bp, err)
		}
		if cny != c.wantCny || fee != c.wantFee || credit != c.amtFen {
			t.Fatalf("computeTopupBp(%d,%s,%d) = (%d,%d,%d), want (%d,%d,%d)",
				c.amtFen, c.rate, c.bp, cny, fee, credit, c.wantCny, c.wantFee, c.amtFen)
		}
	}
	if _, _, _, err := computeTopupBp(1000, "bad", 500); err == nil {
		t.Fatal("bad rate should error")
	}
}

// 渠道取费率与全局回退（纯结构体，不依赖 DB）。
func TestWalletCfgFeeResolution(t *testing.T) {
	cfg := walletCfg{
		TopupFeeBp: 300,
		TopupFeeBpByMethod: map[string]int64{
			"alipay": 500, "wxpay": 550, "qqpay": 0,
		},
	}
	if got := cfg.topupFeeBpFor("alipay", false); got != 500 {
		t.Fatalf("alipay = %d, want 500", got)
	}
	if got := cfg.topupFeeBpFor("wxpay", false); got != 550 {
		t.Fatalf("wxpay = %d, want 550", got)
	}
	// 显式 0 是配置值，不得回退全局。
	if got := cfg.topupFeeBpFor("qqpay", false); got != 0 {
		t.Fatalf("qqpay = %d, want 0 (显式 0 不回退)", got)
	}
	// 未配置渠道回退全局默认。
	if got := cfg.topupFeeBpFor("unknown-pay", false); got != 300 {
		t.Fatalf("fallback = %d, want 300", got)
	}
	// 数字货币恒 0，即使渠道表或全局非零。
	if got := cfg.topupFeeBpFor("usdt.tron", true); got != 0 {
		t.Fatalf("crypto = %d, want 0", got)
	}
	// 空结构体（无渠道配置）回退全局。
	empty := walletCfg{TopupFeeBp: 0}
	if got := empty.topupFeeBpFor("alipay", false); got != 0 {
		t.Fatalf("empty = %d, want 0", got)
	}
}

func TestTopupFeeChannelPricing(t *testing.T) {
	pool, h := cryptoTopupSetup(t, true, "usdt.tron")
	ctx := context.Background()
	setCfg := func(key, value string) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`INSERT INTO system_configs (key, value) VALUES ($1, $2)
			 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
			key, value); err != nil {
			t.Fatalf("set config %s=%s: %v", key, value, err)
		}
	}
	setCfg("payment_qqpay_enabled", "true")
	setCfg("max_pending_orders_per_user", "100")
	setCfg("wallet_topup_fee_pct", "3")
	setCfg("wallet_topup_fee_pct_alipay", "5")
	setCfg("wallet_topup_fee_pct_wxpay", "5.5")
	// qqpay 故意不配置 → 回退全局 3%。

	// 生效汇率 7.344（手填 7.2 × 缓冲 1.02）：$10 → 73.44 元基数。
	checks := []struct {
		method        string
		wantCny       string
		wantCnyFen    int64
		wantFeePct    float64
		wantBp        int64
		wantLegacyFee int64
	}{
		{"alipay", "77.11", 7711, 5, 500, 5},  // 73.44 × 1.05 = 77.112
		{"wxpay", "77.48", 7748, 5.5, 550, 6}, // 73.44 × 1.055 = 77.4792
		{"qqpay", "75.64", 7564, 3, 300, 3},   // 回退全局 3% → 75.6432
		{"usdt.tron", "10.00", 1000, 0, 0, 0}, // 数字货币免手续费
	}
	for _, c := range checks {
		code, out := cryptoTopupCreate(t, h, c.method)
		if code != http.StatusOK {
			t.Fatalf("%s create code = %d (%v)", c.method, code, out)
		}
		if out["amount_cny"] != c.wantCny || out["amount_cny_fen"] != float64(c.wantCnyFen) {
			t.Fatalf("%s amount_cny = %v/%v, want %s/%d", c.method,
				out["amount_cny"], out["amount_cny_fen"], c.wantCny, c.wantCnyFen)
		}
		if out["fee_pct"] != c.wantFeePct {
			t.Fatalf("%s fee_pct = %v, want %v", c.method, out["fee_pct"], c.wantFeePct)
		}
		if out["fee_bp"] != float64(c.wantBp) {
			t.Fatalf("%s fee_bp = %v, want %d", c.method, out["fee_bp"], c.wantBp)
		}
		orderNo, _ := out["order_no"].(string)
		var legacyFee int64
		var bp *int64
		if err := pool.QueryRow(ctx,
			`SELECT fee_pct_snapshot, fee_bp_snapshot FROM wallet_topup_orders
			 WHERE order_no = $1`, orderNo).Scan(&legacyFee, &bp); err != nil {
			t.Fatalf("%s snapshot query: %v", c.method, err)
		}
		if legacyFee != c.wantLegacyFee || bp == nil || *bp != c.wantBp {
			t.Fatalf("%s snapshot = fee_pct:%d fee_bp:%v, want %d/%d",
				c.method, legacyFee, bp, c.wantLegacyFee, c.wantBp)
		}
	}

	// 非法渠道配置不得静默变 0%：回退全局 3%。
	setCfg("wallet_topup_fee_pct_alipay", "abc")
	code, out := cryptoTopupCreate(t, h, "alipay")
	if code != http.StatusOK {
		t.Fatalf("invalid channel value create code = %d (%v)", code, out)
	}
	if out["fee_pct"] != float64(3) || out["fee_bp"] != float64(300) ||
		out["amount_cny"] != "75.64" {
		t.Fatalf("invalid channel value should fallback to global 3%%: %v", out)
	}

	// 显式 0 覆盖全局，不得回退。
	setCfg("wallet_topup_fee_pct_alipay", "0")
	code, out = cryptoTopupCreate(t, h, "alipay")
	if code != http.StatusOK {
		t.Fatalf("zero channel value create code = %d (%v)", code, out)
	}
	if out["fee_pct"] != float64(0) || out["fee_bp"] != float64(0) ||
		out["amount_cny"] != "73.44" {
		t.Fatalf("explicit 0 channel fee should not fallback: %v", out)
	}

	// 小数全局默认 + 小数渠道：5.75% → 73.44 × 1.0575 = 77.6628 → 77.66。
	setCfg("wallet_topup_fee_pct_wxpay", "5.75")
	code, out = cryptoTopupCreate(t, h, "wxpay")
	if code != http.StatusOK {
		t.Fatalf("wxpay 5.75 create code = %d (%v)", code, out)
	}
	if out["fee_pct"] != float64(5.75) || out["fee_bp"] != float64(575) ||
		out["amount_cny"] != "77.66" {
		t.Fatalf("wxpay 5.75%% = %v", out)
	}
}

func walletGetTopup(t *testing.T, h http.Handler) map[string]any {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/user/wallet", nil)
	req.Header.Set("Authorization", cryptoTopupToken())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET wallet code = %d (%s)", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("wallet resp not json: %v", err)
	}
	topup, _ := out["topup"].(map[string]any)
	if topup == nil {
		t.Fatalf("wallet resp missing topup: %v", out)
	}
	return topup
}

func TestTopupInfoFeeRates(t *testing.T) {
	pool, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	ctx := context.Background()
	setCfg := func(key, value string) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`INSERT INTO system_configs (key, value) VALUES ($1, $2)
			 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
			key, value); err != nil {
			t.Fatalf("set config %s=%s: %v", key, value, err)
		}
	}
	setCfg("payment_qqpay_enabled", "true")
	setCfg("wallet_topup_fee_pct", "3")
	setCfg("wallet_topup_fee_pct_alipay", "5")
	setCfg("wallet_topup_fee_pct_wxpay", "5.5")

	topup := walletGetTopup(t, h)
	if topup["fee_rate"] != float64(3) {
		t.Fatalf("fee_rate = %v, want 3 (全局默认兼容字段)", topup["fee_rate"])
	}
	rates, _ := topup["fee_rates"].(map[string]any)
	bps, _ := topup["fee_bps"].(map[string]any)
	if rates == nil || bps == nil {
		t.Fatalf("missing fee_rates/fee_bps: %v", topup)
	}
	wantRates := map[string]float64{
		"alipay": 5, "wxpay": 5.5, "qqpay": 3,
		"usdt.tron": 0, "ton.ton": 0,
	}
	for m, want := range wantRates {
		if rates[m] != want {
			t.Fatalf("fee_rates[%s] = %v, want %v", m, rates[m], want)
		}
	}
	wantBps := map[string]float64{
		"alipay": 500, "wxpay": 550, "qqpay": 300,
		"usdt.tron": 0, "ton.ton": 0,
	}
	for m, want := range wantBps {
		if bps[m] != want {
			t.Fatalf("fee_bps[%s] = %v, want %v", m, bps[m], want)
		}
	}

	// 全局小数 + 渠道显式 0 + 渠道非法值回退全局。
	setCfg("wallet_topup_fee_pct", "4.25")
	setCfg("wallet_topup_fee_pct_alipay", "0")
	setCfg("wallet_topup_fee_pct_wxpay", "7.777") // 非法（3 位小数）→ 回退全局
	topup = walletGetTopup(t, h)
	if topup["fee_rate"] != float64(4.25) {
		t.Fatalf("fee_rate = %v, want 4.25", topup["fee_rate"])
	}
	rates, _ = topup["fee_rates"].(map[string]any)
	bps, _ = topup["fee_bps"].(map[string]any)
	if rates["alipay"] != float64(0) || bps["alipay"] != float64(0) {
		t.Fatalf("alipay explicit 0 = %v/%v", rates["alipay"], bps["alipay"])
	}
	if rates["wxpay"] != float64(4.25) || bps["wxpay"] != float64(425) {
		t.Fatalf("wxpay invalid channel should fallback global 4.25: %v/%v", rates["wxpay"], bps["wxpay"])
	}
	if rates["qqpay"] != float64(4.25) || bps["qqpay"] != float64(425) {
		t.Fatalf("qqpay unset should fallback global 4.25: %v/%v", rates["qqpay"], bps["qqpay"])
	}

	// 管理端钱包设置回显：全局 "4.25"，alipay "0"，wxpay 保留非法原值供纠正。
	s := New(pool, slog.Default(), "crypto-test-secret")
	payload := s.walletSettingsPayload(ctx, pool)
	get := func(k string) string {
		v, _ := payload.Get(k)
		sv, _ := v.(string)
		return sv
	}
	if get("wallet_topup_fee_pct") != "4.25" {
		t.Fatalf("settings wallet_topup_fee_pct = %q, want 4.25", get("wallet_topup_fee_pct"))
	}
	if get("wallet_topup_fee_pct_alipay") != "0" {
		t.Fatalf("settings alipay = %q, want 0", get("wallet_topup_fee_pct_alipay"))
	}
	if get("wallet_topup_fee_pct_qqpay") != "" {
		t.Fatalf("settings qqpay = %q, want empty (未配置)", get("wallet_topup_fee_pct_qqpay"))
	}
	if get("wallet_topup_fee_pct_wxpay") != "7.777" {
		t.Fatalf("settings wxpay = %q, want raw invalid 7.777", get("wallet_topup_fee_pct_wxpay"))
	}
}

// 订单快照兼容：历史订单 fee_bp_snapshot IS NULL → 按 fee_pct_snapshot*100
// 回退且不回写；新订单幂等回放保持 5.5% 小数快照。
func TestTopupFeeSnapshotCompat(t *testing.T) {
	pool, h := cryptoTopupSetup(t, true, "")
	ctx := context.Background()
	s := New(pool, slog.Default(), "crypto-test-secret")
	if err := s.ensureTopupBonusColumns(ctx); err != nil {
		t.Fatalf("ensure columns: %v", err)
	}
	// 历史订单：只写旧整数列（fee_bp_snapshot 缺省 NULL）。
	if _, err := pool.Exec(ctx,
		`INSERT INTO wallet_topup_orders
		 (order_no, user_id, amount_usd_fen, amount_cny_fen,
		  credit_usd_fen, rate_snapshot, fee_pct_snapshot,
		  payment_method, status, created_at)
		 VALUES ('WTLEGACY1', 1, 1000, 7564, 1000, 7.344, 3,
		  'alipay', 'pending', now())`); err != nil {
		t.Fatalf("insert legacy order: %v", err)
	}
	row, err := s.topupOrderByNo(ctx, pool, "WTLEGACY1")
	if err != nil || row == nil {
		t.Fatalf("topupOrderByNo legacy: %v %v", row, err)
	}
	if row.FeePctSnapshot != 3 || row.FeeBpSnapshot != 300 {
		t.Fatalf("legacy row snapshot = pct:%d bp:%d, want 3/300", row.FeePctSnapshot, row.FeeBpSnapshot)
	}
	resp := topupOrderResponse(row)
	if v, _ := resp.Get("fee_pct"); v != (PyNum{Raw: "3"}) {
		t.Fatalf("legacy resp fee_pct = %#v, want PyNum 3", v)
	}
	if v, _ := resp.Get("fee_bp"); v != int64(300) {
		t.Fatalf("legacy resp fee_bp = %#v, want 300", v)
	}
	// 读路径不回写历史行。
	var bp *int64
	if err := pool.QueryRow(ctx,
		`SELECT fee_bp_snapshot FROM wallet_topup_orders WHERE order_no = 'WTLEGACY1'`).Scan(&bp); err != nil {
		t.Fatalf("legacy column check: %v", err)
	}
	if bp != nil {
		t.Fatalf("legacy fee_bp_snapshot must stay NULL, got %d", *bp)
	}

	// 新订单 5.5% + 幂等回放。
	if _, err := pool.Exec(ctx,
		`INSERT INTO system_configs (key, value) VALUES ('wallet_topup_fee_pct_wxpay', '5.5')
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`); err != nil {
		t.Fatalf("set wxpay fee: %v", err)
	}
	create := func() (int, map[string]any) {
		body := `{"amount_usd":"10","payment_method":"wxpay","idempotency_key":"fee-5-5-idem"}`
		req := httptest.NewRequest("POST", "/api/user/wallet/topup/orders", strings.NewReader(body))
		req.Header.Set("Authorization", cryptoTopupToken())
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		out := map[string]any{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("resp not json: %v (%s)", err, rec.Body.String())
		}
		return rec.Code, out
	}
	code, out := create()
	if code != http.StatusOK {
		t.Fatalf("create 5.5 code = %d (%v)", code, out)
	}
	if out["fee_pct"] != float64(5.5) || out["fee_bp"] != float64(550) ||
		out["amount_cny"] != "77.48" {
		t.Fatalf("5.5%% create = %v", out)
	}
	orderNo, _ := out["order_no"].(string)
	// 幂等回放（同键重试）必须回放同一笔 5.5% 小数快照。
	code2, out2 := create()
	if code2 != http.StatusOK || out2["order_no"] != orderNo ||
		out2["fee_pct"] != float64(5.5) || out2["fee_bp"] != float64(550) {
		t.Fatalf("idempotent replay = %d %v", code2, out2)
	}
	var legacyFee int64
	var newBp *int64
	if err := pool.QueryRow(ctx,
		`SELECT fee_pct_snapshot, fee_bp_snapshot FROM wallet_topup_orders
		 WHERE order_no = $1`, orderNo).Scan(&legacyFee, &newBp); err != nil {
		t.Fatalf("new order snapshot: %v", err)
	}
	if legacyFee != 6 || newBp == nil || *newBp != 550 {
		t.Fatalf("new order snapshot = pct:%d bp:%v, want 6/550", legacyFee, newBp)
	}

	// GET 订单状态也返回小数费率（fee_pct=5.5、fee_bp=550）。
	req := httptest.NewRequest("GET", "/api/user/wallet/topup/orders/"+orderNo, nil)
	req.Header.Set("Authorization", cryptoTopupToken())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET order code = %d (%s)", rec.Code, rec.Body.String())
	}
	var ostatus map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &ostatus); err != nil {
		t.Fatalf("order status json: %v", err)
	}
	if ostatus["fee_pct"] != float64(5.5) || ostatus["fee_bp"] != float64(550) {
		t.Fatalf("order status fee = %v/%v, want 5.5/550", ostatus["fee_pct"], ostatus["fee_bp"])
	}
}
