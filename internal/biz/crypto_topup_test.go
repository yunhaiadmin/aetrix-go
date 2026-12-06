package biz

// 数字货币充值（配置驱动通用能力）回归：
//   - 收款选项来自 crypto_pay_options 配置（「资产.网络」列表，
//     即网关 EPay 的 type 值），代码不写死币种/网络；
//   - 下单 money 恒为美元额：USDT 1:1、其余资产由网关按实时价
//     折算；免手续费（fee 快照 0、rate 快照 "1"）；
//   - notify 走 /notify/crypto 入口、网关 key 验签、按美元快照
//     逐分验额、复用既有入账与幂等；跨通道回调串单必须 fail；
//   - 法币三路口径零改动（对照用例钉死 3% 手续费 + 缓冲汇率）。
//
// 真库部分走 MB_TEST_DATABASE_URL 门控（未设自动 skip，与
// dv84/l066 同口径），经 New＋Handler＋真 JWT 全链打端点。

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

const cryptoTopupSchema = `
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
	INSERT INTO web_users (id, username) VALUES (1, 'cryptouser');
	INSERT INTO system_configs (key, value) VALUES
		('payment_gateway_url', 'https://pay.example'),
		('payment_partner_id', 'testpid'),
		('payment_partner_key', 'testkey'),
		('site_url', 'https://example.com'),
		('wallet_topup_fee_pct', '3'),
		('wallet_topup_rate_manual_override', 'true'),
		('wallet_topup_cny_rate', '7.2');`

// cryptoTopupSetup 建 schema 并按参数决定数字货币网关三键与
// crypto_pay_options 是否落配置，返回真库连接与 Handler。
func cryptoTopupSetup(t *testing.T, gatewayKeys bool, options string) (*pgxpool.Pool, http.Handler) {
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
	if _, err := pool.Exec(ctx, cryptoTopupSchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	if gatewayKeys {
		_, err = pool.Exec(ctx, `INSERT INTO system_configs (key, value) VALUES
			('usdt_gateway_url', 'https://usdt.example/payments/epay/v1/order/create-transaction'),
			('usdt_gateway_pid', '1000'),
			('usdt_gateway_key', 'usdtsecret')`)
		if err != nil {
			t.Fatalf("setup gateway keys: %v", err)
		}
	}
	if options != "" {
		if _, err := pool.Exec(ctx,
			`INSERT INTO system_configs (key, value) VALUES ('crypto_pay_options', $1)`,
			options); err != nil {
			t.Fatalf("setup options: %v", err)
		}
	}
	s := New(pool, slog.Default(), "crypto-test-secret")
	return pool, s.Handler()
}

func cryptoTopupToken() string {
	return "Bearer " + webauth.CreateAccessToken(
		[]byte("crypto-test-secret"), 1, nil, 0, "", 120)
}

func cryptoTopupCreate(t *testing.T, h http.Handler, method string) (int, map[string]any) {
	t.Helper()
	body := fmt.Sprintf(`{"amount_usd":"10","payment_method":%q}`, method)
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

// cryptoNotify 向指定回调入口发一笔带签名的 GET 回调，返回响应体。
func cryptoNotify(t *testing.T, h http.Handler, path, key string,
	params map[string]string) string {
	t.Helper()
	signed := map[string]string{}
	for k, v := range params {
		signed[k] = v
	}
	signed["sign"] = yipaySign(signed, key)
	signed["sign_type"] = "MD5"
	q := url.Values{}
	for k, v := range signed {
		q.Set(k, v)
	}
	req := httptest.NewRequest("GET", path+"?"+q.Encode(), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return strings.TrimSpace(rec.Body.String())
}

func cryptoOrderRow(t *testing.T, pool *pgxpool.Pool, orderNo string) (
	method string, cnyFen, creditFen, fee int64, rate, status string) {
	t.Helper()
	err := pool.QueryRow(context.Background(),
		`SELECT payment_method, amount_cny_fen, credit_usd_fen,
		 fee_pct_snapshot, rate_snapshot::text, status
		 FROM wallet_topup_orders WHERE order_no = $1`, orderNo).
		Scan(&method, &cnyFen, &creditFen, &fee, &rate, &status)
	if err != nil {
		t.Fatalf("order row: %v", err)
	}
	return
}

func cryptoBalance(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var bal string
	err := pool.QueryRow(context.Background(),
		`SELECT COALESCE((SELECT balance::text FROM user_wallet_balances
		 WHERE user_id = 1), '0')`).Scan(&bal)
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	return bal
}

// TestCryptoSignVectors 签名向量：期望 MD5 由独立实现（Python
// hashlib）按易支付经典口径算好钉死——参数集含 EPUSDT 的
// create-transaction 口径与 ton.ton 推导 type，防签名实现漂移。
func TestCryptoSignVectors(t *testing.T) {
	create := map[string]string{
		"pid": "1000", "type": "usdt.tron", "out_trade_no": "WT-TEST-0001",
		"notify_url": "https://example.com/api/user/wallet/topup/notify/crypto",
		"return_url": "https://example.com/wallet?topup=1",
		"name":       "钱包充值", "money": "10.00",
	}
	if got := yipaySign(create, "usdtsecret"); got != "1c2a7158fe2ee61f90b234a123978b1a" {
		t.Fatalf("create sign = %s", got)
	}
	notifyParams := map[string]string{
		"pid": "1000", "trade_no": "202612061200001234",
		"out_trade_no": "WT-TEST-0001", "type": "ton.ton",
		"name": "钱包充值", "money": "10.00",
		"trade_status": "TRADE_SUCCESS",
	}
	if got := yipaySign(notifyParams, "usdtsecret"); got != "7b7c4735152f8ba750230b95db92aa80" {
		t.Fatalf("notify sign = %s", got)
	}
	signed := map[string]string{}
	for k, v := range notifyParams {
		signed[k] = v
	}
	signed["sign"] = "7b7c4735152f8ba750230b95db92aa80"
	signed["sign_type"] = "MD5"
	if !yipayVerify(signed, "usdtsecret") {
		t.Fatal("verify should accept the pinned vector")
	}
	signed["money"] = "9.99"
	if yipayVerify(signed, "usdtsecret") {
		t.Fatal("verify should reject a tampered amount")
	}
	if yipayVerify(signed, "wrongkey") {
		t.Fatal("verify should reject a wrong key")
	}
}

// TestParseCryptoPayOptions 配置解析：保序、去重、跳过非法词元。
func TestParseCryptoPayOptions(t *testing.T) {
	got := parseCryptoPayOptions("usdt.tron, ton.ton ,usdt.tron,bad token,USDT.TRON,usdt.ton")
	if len(got) != 3 {
		t.Fatalf("options = %+v", got)
	}
	if got[0].Type != "usdt.tron" || got[0].Asset != "usdt" || got[0].Network != "tron" {
		t.Fatalf("opt0 = %+v", got[0])
	}
	if got[1].Type != "ton.ton" || got[2].Type != "usdt.ton" {
		t.Fatalf("opts = %+v", got)
	}
	if len(parseCryptoPayOptions("")) != 0 {
		t.Fatal("empty config must yield no options")
	}
}

func TestCryptoTopupCreateUSDT(t *testing.T) {
	pool, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	code, out := cryptoTopupCreate(t, h, "usdt.tron")
	if code != 200 {
		t.Fatalf("create code = %d (%v)", code, out)
	}
	payURL, _ := out["pay_url"].(string)
	for _, want := range []string{
		"https://usdt.example/payments/epay/v1/order/create-transaction/submit.php?",
		"type=usdt.tron", "money=10.00",
		"notify_url=https%3A%2F%2Fexample.com%2Fapi%2Fuser%2Fwallet%2Ftopup%2Fnotify%2Fcrypto",
	} {
		if !strings.Contains(payURL, want) {
			t.Fatalf("pay_url missing %q: %s", want, payURL)
		}
	}
	if out["fee_pct"] != float64(0) {
		t.Fatalf("fee_pct = %v, want 0 (USDT 免手续费)", out["fee_pct"])
	}
	if out["amount_cny"] != "10.00" {
		t.Fatalf("amount_cny = %v, want 10.00 (美元额 1:1)", out["amount_cny"])
	}
	orderNo, _ := out["order_no"].(string)
	method, cnyFen, creditFen, fee, rate, status := cryptoOrderRow(t, pool, orderNo)
	if method != "usdt.tron" || cnyFen != 1000 || creditFen != 1000 ||
		fee != 0 || rate != "1" || status != "pending" {
		t.Fatalf("row = %s %d %d fee=%d rate=%s %s", method, cnyFen, creditFen, fee, rate, status)
	}
}

func TestCryptoTopupCreateGRAM(t *testing.T) {
	pool, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	code, out := cryptoTopupCreate(t, h, "ton.ton")
	if code != 200 {
		t.Fatalf("create code = %d (%v)", code, out)
	}
	payURL, _ := out["pay_url"].(string)
	// GRAM：type 按「资产.网络」规则即 ton.ton；money 仍是美元额
	// （币额由网关按实时价折算，我方不自算 GRAM 价）。
	for _, want := range []string{"type=ton.ton", "money=10.00"} {
		if !strings.Contains(payURL, want) {
			t.Fatalf("pay_url missing %q: %s", want, payURL)
		}
	}
	orderNo, _ := out["order_no"].(string)
	method, cnyFen, _, fee, rate, _ := cryptoOrderRow(t, pool, orderNo)
	if method != "ton.ton" || cnyFen != 1000 || fee != 0 || rate != "1" {
		t.Fatalf("row = %s %d fee=%d rate=%s", method, cnyFen, fee, rate)
	}
}

func TestCryptoTopupCreateNotEnabled(t *testing.T) {
	_, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	// usdt.ton 形态合法但未在配置里启用 → 422；完全非法方式同理。
	if code, out := cryptoTopupCreate(t, h, "usdt.ton"); code != 422 {
		t.Fatalf("usdt.ton code = %d (%v), want 422", code, out)
	}
	if code, out := cryptoTopupCreate(t, h, "bitcoin"); code != 422 {
		t.Fatalf("bitcoin code = %d (%v), want 422", code, out)
	}
}

func TestCryptoTopupCreateNoOptions(t *testing.T) {
	// 网关三键齐备但未启用任何收款选项 → 数字货币方式不存在。
	_, h := cryptoTopupSetup(t, true, "")
	if code, out := cryptoTopupCreate(t, h, "usdt.tron"); code != 422 {
		t.Fatalf("code = %d (%v), want 422", code, out)
	}
}

func TestCryptoTopupGatewayMissing(t *testing.T) {
	// 启用了选项但网关三键缺失 → 503 未配置（不硬编码任何兜底）。
	_, h := cryptoTopupSetup(t, false, "usdt.tron,ton.ton")
	code, out := cryptoTopupCreate(t, h, "usdt.tron")
	if code != 503 {
		t.Fatalf("code = %d (%v), want 503", code, out)
	}
}

func TestCryptoTopupInfoOptions(t *testing.T) {
	_, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	req := httptest.NewRequest("GET", "/api/user/wallet", nil)
	req.Header.Set("Authorization", cryptoTopupToken())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("wallet code = %d (%s)", rec.Code, rec.Body.String())
	}
	var wallet struct {
		Topup struct {
			Enabled       bool `json:"enabled"`
			CryptoOptions []struct {
				Type    string `json:"type"`
				Asset   string `json:"asset"`
				Network string `json:"network"`
			} `json:"crypto_options"`
		} `json:"topup"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &wallet); err != nil {
		t.Fatalf("wallet resp: %v", err)
	}
	if !wallet.Topup.Enabled || len(wallet.Topup.CryptoOptions) != 2 {
		t.Fatalf("topup = %+v", wallet.Topup)
	}
	if wallet.Topup.CryptoOptions[1].Type != "ton.ton" ||
		wallet.Topup.CryptoOptions[1].Asset != "ton" ||
		wallet.Topup.CryptoOptions[1].Network != "ton" {
		t.Fatalf("opt1 = %+v", wallet.Topup.CryptoOptions[1])
	}
}

func TestCryptoNotifySuccessIdempotent(t *testing.T) {
	pool, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	_, out := cryptoTopupCreate(t, h, "usdt.tron")
	orderNo, _ := out["order_no"].(string)
	params := map[string]string{
		"pid": "1000", "trade_no": "T20261206001", "out_trade_no": orderNo,
		"type": "usdt.tron", "name": "钱包充值", "money": "10.00",
		"trade_status": "TRADE_SUCCESS",
	}
	if got := cryptoNotify(t, h, "/api/user/wallet/topup/notify/crypto",
		"usdtsecret", params); got != "success" {
		t.Fatalf("notify = %q, want success", got)
	}
	if bal := cryptoBalance(t, pool); bal != "10.00" {
		t.Fatalf("balance = %s, want 10.00", bal)
	}
	_, _, _, _, _, status := cryptoOrderRow(t, pool, orderNo)
	if status != "paid" {
		t.Fatalf("status = %s, want paid", status)
	}
	// 重复回调：仍回 success，但只入账一次。
	if got := cryptoNotify(t, h, "/api/user/wallet/topup/notify/crypto",
		"usdtsecret", params); got != "success" {
		t.Fatalf("repeat notify = %q, want success", got)
	}
	if bal := cryptoBalance(t, pool); bal != "10.00" {
		t.Fatalf("balance after repeat = %s, want 10.00", bal)
	}
	var ledgerRows int64
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM wallet_ledger WHERE ref_id = $1`, orderNo).
		Scan(&ledgerRows); err != nil {
		t.Fatalf("ledger count: %v", err)
	}
	if ledgerRows != 1 {
		t.Fatalf("ledger rows = %d, want 1", ledgerRows)
	}
}

func TestCryptoNotifyBadSignAndAmount(t *testing.T) {
	pool, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	_, out := cryptoTopupCreate(t, h, "usdt.tron")
	orderNo, _ := out["order_no"].(string)
	base := map[string]string{
		"pid": "1000", "trade_no": "T20261206002", "out_trade_no": orderNo,
		"type": "usdt.tron", "name": "钱包充值", "money": "10.00",
		"trade_status": "TRADE_SUCCESS",
	}
	// 坏签名（用错 key 签）→ fail，余额不动。
	if got := cryptoNotify(t, h, "/api/user/wallet/topup/notify/crypto",
		"wrongkey", base); got != "fail" {
		t.Fatalf("bad sign notify = %q, want fail", got)
	}
	// 签名正确但金额与订单美元快照不符 → fail。
	wrong := map[string]string{}
	for k, v := range base {
		wrong[k] = v
	}
	wrong["money"] = "9.99"
	if got := cryptoNotify(t, h, "/api/user/wallet/topup/notify/crypto",
		"usdtsecret", wrong); got != "fail" {
		t.Fatalf("wrong amount notify = %q, want fail", got)
	}
	if bal := cryptoBalance(t, pool); bal != "0" {
		t.Fatalf("balance = %s, want 0", bal)
	}
	_, _, _, _, _, status := cryptoOrderRow(t, pool, orderNo)
	if status != "pending" {
		t.Fatalf("status = %s, want pending", status)
	}
}

func TestCryptoNotifyCrossChannel(t *testing.T) {
	pool, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	_, out := cryptoTopupCreate(t, h, "usdt.tron")
	usdtOrder, _ := out["order_no"].(string)
	// 数字货币单走法币入口（法币 key 验签通过）→ 通道不符 fail。
	params := map[string]string{
		"pid": "testpid", "trade_no": "T20261206003", "out_trade_no": usdtOrder,
		"type": "usdt.tron", "name": "钱包充值", "money": "10.00",
		"trade_status": "TRADE_SUCCESS",
	}
	if got := cryptoNotify(t, h, "/api/user/wallet/topup/notify",
		"testkey", params); got != "fail" {
		t.Fatalf("crypto order via fiat notify = %q, want fail", got)
	}
	// 法币单走数字货币入口（网关 key 验签通过）→ 通道不符 fail。
	_, fout := cryptoTopupCreate(t, h, "alipay")
	fiatOrder, _ := fout["order_no"].(string)
	fparams := map[string]string{
		"pid": "1000", "trade_no": "T20261206004", "out_trade_no": fiatOrder,
		"type": "alipay", "name": "钱包充值", "money": "75.64",
		"trade_status": "TRADE_SUCCESS",
	}
	if got := cryptoNotify(t, h, "/api/user/wallet/topup/notify/crypto",
		"usdtsecret", fparams); got != "fail" {
		t.Fatalf("fiat order via crypto notify = %q, want fail", got)
	}
	if bal := cryptoBalance(t, pool); bal != "0" {
		t.Fatalf("balance = %s, want 0", bal)
	}
}

// TestFiatTopupControl 法币对照：$10 在手填汇率 7.2 + 缓冲 2%
// （生效 7.344）+ 手续费 3% 下应付 ¥75.64——钉死法币口径零改动。
func TestFiatTopupControl(t *testing.T) {
	pool, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	code, out := cryptoTopupCreate(t, h, "alipay")
	if code != 200 {
		t.Fatalf("create code = %d (%v)", code, out)
	}
	if out["fee_pct"] != float64(3) {
		t.Fatalf("fee_pct = %v, want 3", out["fee_pct"])
	}
	if out["amount_cny"] != "75.64" {
		t.Fatalf("amount_cny = %v, want 75.64", out["amount_cny"])
	}
	orderNo, _ := out["order_no"].(string)
	method, cnyFen, creditFen, fee, _, _ := cryptoOrderRow(t, pool, orderNo)
	if method != "alipay" || cnyFen != 7564 || creditFen != 1000 || fee != 3 {
		t.Fatalf("row = %s %d %d fee=%d", method, cnyFen, creditFen, fee)
	}
}
