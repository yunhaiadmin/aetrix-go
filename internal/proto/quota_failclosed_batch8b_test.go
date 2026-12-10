package proto

// 批 8b（§4 H2）：流量门禁 fail-closed —— 判定任何一步出错时按
// “已用完/限流”处理（拒绝播放），并记一条 Error 级结构化日志
// （带 request_id 与失败原因）；异常结果不进缓存。
//
// 红用例先行：本文件先于实现写出。DB 场景：用户有有效订阅、套餐
// 权益 monthly_traffic_bytes=1000，但已用量表 user_traffic_usage_daily
// 缺失 → trafficUsedBytes 报错。旧口径（trafficExhaustedUncached
// 回 (false,false) + userTrafficExhausted 回 false）放行，本用例红；
// 新口径必须拒绝播放。

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/period"
)

// batch8bQuotaPool 建批 8b 专用的真库环境（MB_TEST_DATABASE_URL 实跑，
// 未设则 skip——但本批要求实跑，CI/本地全量须带 DSN）。
// schema 只建门禁链实际读到的表；user_traffic_usage_daily 故意不建，
// 由用例按需补建，模拟“用量读不到”的 DB 出错。门禁链还读 teams /
// team_members / web_users（批 10 第 8 项起这些读失败也上抛、
// fail-closed），故三表须在位（空表即可），否则任一用例都会在第
// 一步就因“表不存在”限流、测不到后面的场景。
func batch8bQuotaPool(t *testing.T) *pgxpool.Pool {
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
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS user_traffic_usage_daily;
		DROP TABLE IF EXISTS user_traffic_exchange_logs;
		DROP TABLE IF EXISTS team_members;
		DROP TABLE IF EXISTS teams;
		DROP TABLE IF EXISTS web_users;
		DROP TABLE IF EXISTS user_subscriptions;
		DROP TABLE IF EXISTS subscription_plans;
		DROP TABLE IF EXISTS system_configs;
		CREATE TABLE system_configs (key text PRIMARY KEY, value text);
		CREATE TABLE teams (
			id bigint PRIMARY KEY, owner_id bigint NOT NULL,
			status text NOT NULL,
			plan_traffic_bytes bigint, plan_period_anchor_day bigint,
			plan_started_at timestamptz, plan_expires_at timestamptz);
		CREATE TABLE team_members (
			id bigint PRIMARY KEY, team_id bigint NOT NULL,
			user_id bigint NOT NULL, role text NOT NULL DEFAULT 'member');
		CREATE TABLE web_users (
			id bigint PRIMARY KEY, username text,
			is_active boolean, is_staff boolean,
			parent_user_id bigint, admin_role text);
		CREATE TABLE subscription_plans (
			id bigint PRIMARY KEY, entitlements text);
		CREATE TABLE user_subscriptions (
			id bigint PRIMARY KEY, user_id bigint NOT NULL,
			plan_id bigint NOT NULL, status text NOT NULL,
			start_date timestamptz, end_date timestamptz);
		INSERT INTO subscription_plans (id, entitlements)
			VALUES (1, '{"monthly_traffic_bytes": 1000}');
		INSERT INTO user_subscriptions
			(id, user_id, plan_id, status, start_date, end_date)
			VALUES
			(11, 1001, 1, 'active', now() - interval '40 days', now() + interval '20 days'),
			(12, 1002, 1, 'active', now() - interval '40 days', now() + interval '20 days'),
			(13, 1003, 1, 'active', now() - interval '40 days', now() + interval '20 days');`)
	if err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `
			DROP TABLE IF EXISTS user_traffic_usage_daily;
			DROP TABLE IF EXISTS user_traffic_exchange_logs;
			DROP TABLE IF EXISTS team_members;
			DROP TABLE IF EXISTS teams;
			DROP TABLE IF EXISTS web_users;
			DROP TABLE IF EXISTS user_subscriptions;
			DROP TABLE IF EXISTS subscription_plans;
			DROP TABLE IF EXISTS system_configs;`)
	})
	return pool
}

// batch8bQuotaServer 建带日志捕获的门禁 Server（production 同款构造）。
func batch8bQuotaServer(t *testing.T, pool *pgxpool.Pool) (*Server, *bytes.Buffer) {
	t.Helper()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	s := New(pool, cfg)
	var buf bytes.Buffer
	s.log = slog.New(slog.NewJSONHandler(&buf, nil))
	return s, &buf
}

func batch8bQuotaCtx() context.Context {
	return httpx.WithRequestID(context.Background(), "batch8b-req-1")
}

// TestTrafficGateFailClosedOnDBError DB 出错 → 拒绝播放 + Error 日志 +
// 异常不进缓存（表补建后同一用户立即恢复放行）。
func TestTrafficGateFailClosedOnDBError(t *testing.T) {
	pool := batch8bQuotaPool(t)
	s, logBuf := batch8bQuotaServer(t, pool)
	ctx := batch8bQuotaCtx()

	// 用量表缺失：trafficUsedBytes 必然报错。
	exhausted, ok := s.trafficExhaustedUncached(ctx, 1001)
	if !exhausted || ok {
		t.Fatalf("trafficExhaustedUncached(DB 出错) = (%v, %v)，want (true, false)（限流且不可信）",
			exhausted, ok)
	}
	if !s.userTrafficExhausted(ctx, 1001) {
		t.Fatal("userTrafficExhausted(DB 出错) = false，want true：判定出错必须拒绝播放，不许放行")
	}
	logged := logBuf.String()
	if !strings.Contains(logged, "batch8b-req-1") {
		t.Fatalf("Error 日志未带 request_id，日志输出：%q", logged)
	}
	if !strings.Contains(logged, "ERROR") {
		t.Fatalf("判定出错未记 Error 日志，日志输出：%q", logged)
	}
	if !strings.Contains(logged, "user_traffic_usage_daily") {
		t.Fatalf("Error 日志未带失败原因（表名/错误），日志输出：%q", logged)
	}

	// 异常不进缓存：把表补建回来（零用量），同一用户必须立即放行。
	// 若出错结论进了 30 秒缓存，这里仍会回 true。
	_, err := pool.Exec(ctx, `CREATE TABLE user_traffic_usage_daily (
		user_id bigint NOT NULL, day date NOT NULL,
		relay_bytes bigint NOT NULL DEFAULT 0,
		local_bytes bigint NOT NULL DEFAULT 0);
		CREATE TABLE user_traffic_exchange_logs (
		id bigserial PRIMARY KEY, user_id bigint NOT NULL,
		period_start date NOT NULL, bytes_credited bigint NOT NULL DEFAULT 0);`)
	if err != nil {
		t.Fatalf("create usage table: %v", err)
	}
	if s.userTrafficExhausted(ctx, 1001) {
		t.Fatal("表补建、零用量后 userTrafficExhausted 仍为 true：出错结论进了缓存")
	}

	// 锚点查询出错同样 fail-closed：配额改走配置默认值（不再依赖
	// 订阅表），再把 user_subscriptions 表删掉 → currentTrafficPeriod
	// 的订阅查询报错 → 必须拒绝播放。
	if _, err := pool.Exec(ctx, `INSERT INTO system_configs (key, value)
		VALUES ('traffic_default_monthly_bytes', '1000');
		DROP TABLE user_subscriptions;`); err != nil {
		t.Fatalf("setup anchor-error case: %v", err)
	}
	if !s.userTrafficExhausted(ctx, 2001) {
		t.Fatal("userTrafficExhausted(锚点订阅查询出错) = false，want true：判定任何一步出错都必须拒绝播放")
	}
}

// TestTrafficGateQuotaControl 对照组：DB 正常时配额判定不变
// （零用量放行、超量限流），证明 fail-closed 只改出错路径。
func TestTrafficGateQuotaControl(t *testing.T) {
	pool := batch8bQuotaPool(t)
	s, _ := batch8bQuotaServer(t, pool)
	ctx := batch8bQuotaCtx()
	_, err := pool.Exec(ctx, `CREATE TABLE user_traffic_usage_daily (
		user_id bigint NOT NULL, day date NOT NULL,
		relay_bytes bigint NOT NULL DEFAULT 0,
		local_bytes bigint NOT NULL DEFAULT 0);
		CREATE TABLE user_traffic_exchange_logs (
		id bigserial PRIMARY KEY, user_id bigint NOT NULL,
		period_start date NOT NULL, bytes_credited bigint NOT NULL DEFAULT 0);`)
	if err != nil {
		t.Fatalf("create usage table: %v", err)
	}

	if got, ok := s.trafficExhaustedUncached(ctx, 1002); got || !ok {
		t.Fatalf("trafficExhaustedUncached(零用量) = (%v, %v)，want (false, true)", got, ok)
	}
	if s.userTrafficExhausted(ctx, 1002) {
		t.Fatal("userTrafficExhausted(零用量) = true，want false")
	}

	// 1003 当天用掉 1500 字节 > 配额 1000 → 限流。
	_, err = pool.Exec(ctx, `INSERT INTO user_traffic_usage_daily
		(user_id, day, relay_bytes, local_bytes)
		VALUES (1003, CURRENT_DATE, 1500, 0)`)
	if err != nil {
		t.Fatalf("insert usage: %v", err)
	}
	if !s.userTrafficExhausted(ctx, 1003) {
		t.Fatal("userTrafficExhausted(用量 1500 > 配额 1000) = false，want true")
	}
}

// TestProtoPeriodBoundsMatchesUnified proto 的 periodBounds 只是
// period.Bounds 的别名：同一批 ref 下两者逐项一致，且与进程
// time.Local 无关（容器 TZ=UTC 时也不漂移）。
func TestProtoPeriodBoundsMatchesUnified(t *testing.T) {
	orig := time.Local
	t.Cleanup(func() { time.Local = orig })
	refs := []time.Time{
		time.Date(2026, 2, 10, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 2, 28, 16, 30, 0, 0, time.UTC), // 3 月 1 日 00:30 上海
		time.Date(2026, 2, 28, 23, 59, 0, 0, time.UTC), // 3 月 1 日 07:59 上海
		time.Date(2024, 2, 10, 0, 0, 0, 0, time.UTC),   // 闰年
		time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 30, 10, 0, 0, 0, time.UTC),
	}
	locals := []*time.Location{
		time.UTC,
		time.FixedZone("EST", -5*3600),
	}
	for _, anchor := range []int{1, 15, 28, 29, 30, 31} {
		for _, ref := range refs {
			for _, loc := range locals {
				time.Local = loc
				ps, pe := periodBounds(anchor, ref)
				us, ue := period.Bounds(anchor, ref)
				if !ps.Equal(us) || !pe.Equal(ue) {
					t.Fatalf("anchor %d ref %v Local=%s: proto=(%v,%v), period=(%v,%v)",
						anchor, ref, loc, ps, pe, us, ue)
				}
			}
		}
	}
}
