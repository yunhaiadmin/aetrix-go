package biz

// L-068 回归（2026-12-11 实际发生）：充值待支付订单永不
// 过期、无取消入口，5 笔 pending 上限只进不出——站长弃单
// 攒满 5 笔后被 429 锁死充值，只能手工改库。修法：建单
// 上限判定前，先把超过有效期（配置键
// topup_order_expire_minutes，缺省 30 分钟，0=永不过期）
// 的 pending 单置 expired，再计数。
//
// 竞态口径：过期只动仍 pending 的行；已过期单的支付回调
// 仍走既有入账路径（topupNotifyCore 的状态门只拦
// paid/refunded/closed，expired 不在名单）——迟付的钱照样
// 入账，过期不误伤资金。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），复用
// cryptoTopupSetup 的 schema 与签名助手。

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// l068InsertOrder 直插一笔充值单，age 为距今时长（created_at
// 与生产同口径：上海墙钟 naive）。
func l068InsertOrder(t *testing.T, pool *pgxpool.Pool, orderNo, status string, age time.Duration) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO wallet_topup_orders
		 (order_no, user_id, amount_usd_fen, amount_cny_fen,
		  credit_usd_fen, rate_snapshot, fee_pct_snapshot,
		  payment_method, status, created_at)
		 VALUES ($1, 1, 1000, 7416, 1000, 7.2, 3, 'alipay', $2, $3)`,
		orderNo, status, shanghaiNowNaive().Add(-age))
	if err != nil {
		t.Fatalf("insert order %s: %v", orderNo, err)
	}
}

func l068Status(t *testing.T, pool *pgxpool.Pool, orderNo string) string {
	t.Helper()
	var st string
	if err := pool.QueryRow(context.Background(),
		`SELECT status FROM wallet_topup_orders WHERE order_no = $1`,
		orderNo).Scan(&st); err != nil {
		t.Fatalf("status %s: %v", orderNo, err)
	}
	return st
}

// 5 笔全部超期 pending 堵满上限 → 建单应先过期旧单再放行
// （200），旧单状态变 expired。旧代码在此回 429——红。
func TestL068StalePendingExpiredBeforeGate(t *testing.T) {
	pool, h := cryptoTopupSetup(t, false, "")
	for i := 0; i < 5; i++ {
		l068InsertOrder(t, pool, fmt.Sprintf("WTSTALE%d", i), "pending", 2*time.Hour)
	}
	code, out := cryptoTopupCreate(t, h, "alipay")
	if code != http.StatusOK {
		t.Fatalf("超期单堵满上限时建单应放行（200），实际 %d：%v", code, out)
	}
	for i := 0; i < 5; i++ {
		if st := l068Status(t, pool, fmt.Sprintf("WTSTALE%d", i)); st != "expired" {
			t.Fatalf("超期单 WTSTALE%d 应被置 expired，实际 %s", i, st)
		}
	}
}

// 5 笔未超期 pending → 仍 429 拦截，且一笔都不许被误过期。
func TestL068FreshPendingStillBlocks(t *testing.T) {
	pool, h := cryptoTopupSetup(t, false, "")
	for i := 0; i < 5; i++ {
		l068InsertOrder(t, pool, fmt.Sprintf("WTFRESH%d", i), "pending", time.Minute)
	}
	code, out := cryptoTopupCreate(t, h, "alipay")
	if code != http.StatusTooManyRequests {
		t.Fatalf("未超期单满上限应回 429，实际 %d：%v", code, out)
	}
	for i := 0; i < 5; i++ {
		if st := l068Status(t, pool, fmt.Sprintf("WTFRESH%d", i)); st != "pending" {
			t.Fatalf("未超期单 WTFRESH%d 不应被过期，实际 %s", i, st)
		}
	}
}

// 4 笔未超期 + 1 笔超期 → 过期后计数 4 < 5，放行；
// 未超期的 4 笔保持 pending。
func TestL068MixedPending(t *testing.T) {
	pool, h := cryptoTopupSetup(t, false, "")
	for i := 0; i < 4; i++ {
		l068InsertOrder(t, pool, fmt.Sprintf("WTMIXF%d", i), "pending", time.Minute)
	}
	l068InsertOrder(t, pool, "WTMIXSTALE", "pending", 2*time.Hour)
	code, out := cryptoTopupCreate(t, h, "alipay")
	if code != http.StatusOK {
		t.Fatalf("混合场景建单应放行（200），实际 %d：%v", code, out)
	}
	if st := l068Status(t, pool, "WTMIXSTALE"); st != "expired" {
		t.Fatalf("超期单应 expired，实际 %s", st)
	}
	for i := 0; i < 4; i++ {
		if st := l068Status(t, pool, fmt.Sprintf("WTMIXF%d", i)); st != "pending" {
			t.Fatalf("未超期单 WTMIXF%d 应保持 pending，实际 %s", i, st)
		}
	}
}

// 已支付单不受过期影响；已过期单迟到回调仍入账（钱不丢），
// 状态转 paid、余额增加本金。
func TestL068PaidUntouchedAndExpiredCallbackCredits(t *testing.T) {
	pool, h := cryptoTopupSetup(t, false, "")
	l068InsertOrder(t, pool, "WTPAIDOLD", "paid", 48*time.Hour)
	l068InsertOrder(t, pool, "WTLATEPAY", "pending", 2*time.Hour)
	// 建单触发过期扫荡（计数未满也应扫）。
	if code, out := cryptoTopupCreate(t, h, "alipay"); code != http.StatusOK {
		t.Fatalf("建单应成功（200），实际 %d：%v", code, out)
	}
	if st := l068Status(t, pool, "WTPAIDOLD"); st != "paid" {
		t.Fatalf("已支付单不应被过期改动，实际 %s", st)
	}
	if st := l068Status(t, pool, "WTLATEPAY"); st != "expired" {
		t.Fatalf("超期单应先被置 expired，实际 %s", st)
	}
	// 迟到回调：金额与快照逐分相等（7416 分 = ¥74.16）。
	reply := cryptoNotify(t, h, "/api/user/wallet/topup/notify", "testkey",
		map[string]string{
			"out_trade_no": "WTLATEPAY",
			"trade_no":     "TRADE-LATE-1",
			"trade_status": "TRADE_SUCCESS",
			"money":        "74.16",
		})
	if reply != "success" {
		t.Fatalf("已过期单迟到回调应回 success，实际 %q", reply)
	}
	if st := l068Status(t, pool, "WTLATEPAY"); st != "paid" {
		t.Fatalf("迟到回调后订单应转 paid，实际 %s", st)
	}
	var bal string
	if err := pool.QueryRow(context.Background(),
		`SELECT balance::text FROM user_wallet_balances WHERE user_id = 1`).
		Scan(&bal); err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal != "10.00" {
		t.Fatalf("迟到回调应入账本金 $10.00，余额实际 %s", bal)
	}
}

// 配置键 topup_order_expire_minutes=0 → 永不过期（旧行为），
// 超期单仍堵上限回 429。
func TestL068ExpireDisabledByConfig(t *testing.T) {
	pool, h := cryptoTopupSetup(t, false, "")
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO system_configs (key, value)
		 VALUES ('topup_order_expire_minutes', '0')`); err != nil {
		t.Fatalf("config: %v", err)
	}
	for i := 0; i < 5; i++ {
		l068InsertOrder(t, pool, fmt.Sprintf("WTOFF%d", i), "pending", 48*time.Hour)
	}
	code, out := cryptoTopupCreate(t, h, "alipay")
	if code != http.StatusTooManyRequests {
		t.Fatalf("过期关闭时超期单仍应堵上限（429），实际 %d：%v", code, out)
	}
}
