package biz

// 批 9b 汇率 staleness（§4 H5）回归：
//   - 缓存过期后拉取失败，超上限（缺省 24h）拒绝用旧价成交；
//   - 上限做成可配置键 wallet_topup_rate_max_stale_hours；
//   - 手动价非法（0/负数/非法串）报错，不许静默落到 7.2；
//   - 有效手动价与限内缓存价仍照常用。
//
// 上游用 topupRateSources 覆盖为不可达地址来模拟“全挂”
// （127.0.0.1:1 拒绝连接，确定性失败，不依赖外网）。
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func fx9bSetConfig(t *testing.T, pool *pgxpool.Pool, pairs ...string) {
	t.Helper()
	if len(pairs)%2 != 0 {
		t.Fatal("pairs must be key/value")
	}
	ctx := context.Background()
	for i := 0; i < len(pairs); i += 2 {
		if _, err := pool.Exec(ctx,
			`INSERT INTO system_configs (key, value) VALUES ($1, $2)
			 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
			pairs[i], pairs[i+1]); err != nil {
			t.Fatalf("set config %s: %v", pairs[i], err)
		}
	}
}

// fx9bKillUpstream 把汇率上游源指到不可达地址并在用例结束
// 后恢复（确定性“上游全挂”，不依赖外网可达性）。
func fx9bKillUpstream(t *testing.T) {
	t.Helper()
	orig := topupRateSources
	topupRateSources = []string{"http://127.0.0.1:1/nope"}
	t.Cleanup(func() { topupRateSources = orig })
}

func fx9bOrderCount(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM wallet_topup_orders`).Scan(&n); err != nil {
		t.Fatalf("order count: %v", err)
	}
	return n
}

// TestFxStaleCacheOverCapRefusesOrder 缓存 25 小时旧＋上游全挂
// → 下单必须失败（缺省上限 24h），不许用旧价成交。
func TestFxStaleCacheOverCapRefusesOrder(t *testing.T) {
	pool, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	fx9bKillUpstream(t)
	fx9bSetConfig(t, pool,
		"wallet_topup_rate_manual_override", "false",
		"wallet_topup_rate_auto", "7.0",
		"wallet_topup_rate_fetched_at", pyISO(shanghaiNowNaive().Add(-25*time.Hour)))
	code, out := cryptoTopupCreate(t, h, "alipay")
	if code == 200 {
		t.Fatalf("create code = 200 (%v), want non-200: 25h 旧价超上限必须拒绝成交", out)
	}
	if n := fx9bOrderCount(t, pool); n != 0 {
		t.Fatalf("orders = %d, want 0", n)
	}
}

// TestFxStaleCacheWithinCapUsesCached 缓存 30 分钟新＋上游全挂
// → 下单成功，用缓存价成交（$10 × 7.0 × 1.02 缓冲 × 1.03 手续费 = ¥73.54）。
func TestFxStaleCacheWithinCapUsesCached(t *testing.T) {
	pool, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	fx9bKillUpstream(t)
	fx9bSetConfig(t, pool,
		"wallet_topup_rate_manual_override", "false",
		"wallet_topup_rate_auto", "7.0",
		"wallet_topup_rate_fetched_at", pyISO(shanghaiNowNaive().Add(-30*time.Minute)))
	code, out := cryptoTopupCreate(t, h, "alipay")
	if code != 200 {
		t.Fatalf("create code = %d (%v), want 200", code, out)
	}
	if out["amount_cny"] != "73.54" {
		t.Fatalf("amount_cny = %v, want 73.54 (缓存价 7.0)", out["amount_cny"])
	}
}

// TestFxStaleCapConfigurable 上限键可配：25 小时旧缓存，
// 上限改 48h → 下单成功（证明上限走配置而非写死 24h）。
func TestFxStaleCapConfigurable(t *testing.T) {
	pool, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	fx9bKillUpstream(t)
	fx9bSetConfig(t, pool,
		"wallet_topup_rate_manual_override", "false",
		"wallet_topup_rate_auto", "7.0",
		"wallet_topup_rate_fetched_at", pyISO(shanghaiNowNaive().Add(-25*time.Hour)),
		"wallet_topup_rate_max_stale_hours", "48")
	code, out := cryptoTopupCreate(t, h, "alipay")
	if code != 200 {
		t.Fatalf("create code = %d (%v), want 200 (上限 48h 应放行 25h 旧价)", code, out)
	}
	if out["amount_cny"] != "73.54" {
		t.Fatalf("amount_cny = %v, want 73.54", out["amount_cny"])
	}
}

// TestFxManualRateInvalidRejected 手动价非法（0/负数/非法串/
// 空）→ 下单必须失败，不许静默落到 7.2。
func TestFxManualRateInvalidRejected(t *testing.T) {
	for _, bad := range []string{"0", "0.00", "-1.5", "abc", "", "  "} {
		pool, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
		fx9bSetConfig(t, pool,
			"wallet_topup_rate_manual_override", "true",
			"wallet_topup_cny_rate", bad)
		code, out := cryptoTopupCreate(t, h, "alipay")
		if code == 200 {
			t.Fatalf("manual rate %q: create code = 200 (%v), want non-200", bad, out)
		}
		if n := fx9bOrderCount(t, pool); n != 0 {
			t.Fatalf("manual rate %q: orders = %d, want 0", bad, n)
		}
	}
}

// TestFxManualRateValidStillWorks 手动价合法 7.2 → 下单成功
// （对照：非法报错不能把合法手动价也拦掉；与既有
// TestFiatTopupControl 同口径 ¥75.64）。
func TestFxManualRateValidStillWorks(t *testing.T) {
	_, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	code, out := cryptoTopupCreate(t, h, "alipay")
	if code != 200 {
		t.Fatalf("create code = %d (%v), want 200", code, out)
	}
	if out["amount_cny"] != "75.64" {
		t.Fatalf("amount_cny = %v, want 75.64", out["amount_cny"])
	}
}

// TestFxNoCacheUpstreamDeadValidManualFallback 无缓存＋上游全挂
// → 回落到合法手动价成交（既有回落口径保留，只堵非法价）。
func TestFxNoCacheUpstreamDeadValidManualFallback(t *testing.T) {
	_, h := cryptoTopupSetup(t, true, "usdt.tron,ton.ton")
	fx9bKillUpstream(t)
	// cryptoTopupSetup 已置 manual_override=true、rate=7.2，
	// 且未写 wallet_topup_rate_auto 缓存行。
	code, out := cryptoTopupCreate(t, h, "alipay")
	if code != 200 {
		t.Fatalf("create code = %d (%v), want 200", code, out)
	}
	if out["amount_cny"] != "75.64" {
		t.Fatalf("amount_cny = %v, want 75.64", out["amount_cny"])
	}
}
