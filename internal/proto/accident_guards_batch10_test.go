package proto

// 批 10 拦事故用例（proto 侧）：流量周期三套时钟 + DB 抖动注入 +
// 容器 TZ=UTC 边界。红先行：在基线（未修代码）上标 RED 的用例必须
// 失败；批 8/9 的修复合进来后变绿。只加测试，不改生产代码。
//
// 用例分组（与 PLAN.md §2 第 9 条、§3 混沌形态对应）：
//  2 流量周期三套时钟：容器 TZ=UTC、锚点日=31 日、北京时间
//    00:00–08:00 播放 → 三处口径（门禁 periodBounds、展示
//    currentPeriod、记账 trafficNoteBytes 的日键）算出的周期与
//    用量必须一致；2 月锚点钳制。
//  7 DB 抖动注入：流量刷盘 DB 报错时失败批次不得静默丢失；
//    门禁判定 DB 报错时不得 fail-open 放行。
//  8 容器 TZ=UTC 边界：periodBounds 的结果不得随 time.Local
//    漂移（同一锚点/同一时刻，UTC 与上海时区下必须同一周期）。
//
// 真库用例走 MB_TEST_DATABASE_URL 门控（未设自动 skip）；纯函数
// 用例不触库。periodBounds 用例显式钉死 time.Local = UTC，
// 模拟容器 TZ=UTC。

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

var batch10CST = time.FixedZone("CST", 8*3600)

func batch10ProtoPool(t *testing.T) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS user_traffic_exchange_logs;
		DROP TABLE IF EXISTS user_traffic_usage_daily;
		CREATE TABLE user_traffic_usage_daily (
			user_id bigint NOT NULL, day date NOT NULL,
			relay_bytes bigint NOT NULL DEFAULT 0,
			local_bytes bigint NOT NULL DEFAULT 0,
			direct_plays bigint NOT NULL DEFAULT 0,
			updated_at timestamp,
			PRIMARY KEY (user_id, day));
		CREATE TABLE user_traffic_exchange_logs (
			id bigserial PRIMARY KEY, user_id bigint NOT NULL,
			period_start date NOT NULL, bytes_credited bigint NOT NULL DEFAULT 0);`); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

func batch10ProtoServer(t *testing.T, pool *pgxpool.Pool) *Server {
	t.Helper()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	s := New(pool, cfg)
	return s
}

func batch10DeadPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(),
		"postgres://postgres@127.0.0.1:1/batch10?connect_timeout=2")
	if err != nil {
		t.Fatalf("dead pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func batch10SetLocalUTC(t *testing.T) {
	t.Helper()
	old := time.Local
	time.Local = time.UTC
	t.Cleanup(func() { time.Local = old })
}

// ---------- 第 2 组：流量周期三套时钟 ----------

// 锚点 31、北京时间 2026-03-31 00:30 播放 → 上海墙钟周期应为
// [03-31, 04-30)。基线 proto periodBounds 用 time.Local（容器
// UTC）算锚点，周期落在 [02-28, 03-31)，该播放被算进旧周期。
func TestBatch10PeriodBoundsAnchor31BeijingMidnight(t *testing.T) {
	batch10SetLocalUTC(t)
	play := time.Date(2026, 3, 31, 0, 30, 0, 0, batch10CST)
	start, end := periodBounds(31, play)
	if play.Before(start) || !play.Before(end) {
		t.Fatalf("RED: periodBounds(31, 北京时间 03-31 00:30) = [%s, %s)，播放不在周期内（上海墙钟应为 [03-31, 04-30)）",
			start.Format("2006-01-02 15:04"), end.Format("2006-01-02 15:04"))
	}
}

// 锚点 31、北京时间 2026-03-01 00:30 播放 → 上海墙钟周期应为
// [02-28 00:00 CST, 03-31 00:00 CST)（2 月锚点钳到 28 日）。
// 基线 UTC 口径算出 [02-28 00:00 UTC, 03-31 00:00 UTC)：日期
// 看似相同，但边界时刻差 8 小时——北京时间 03-31 00:30 的播放
// 会被算进这个已结束的周期，而不是新周期。
func TestBatch10PeriodBoundsAnchor31FebClamp(t *testing.T) {
	batch10SetLocalUTC(t)
	play := time.Date(2026, 3, 1, 0, 30, 0, 0, batch10CST)
	start, end := periodBounds(31, play)
	wantStart := time.Date(2026, 2, 28, 0, 0, 0, 0, batch10CST)
	wantEnd := time.Date(2026, 3, 31, 0, 0, 0, 0, batch10CST)
	if !start.Equal(wantStart) || !end.Equal(wantEnd) {
		t.Fatalf("RED: periodBounds(31, 北京时间 03-01 00:30) = [%s, %s)，want [%s, %s)（上海墙钟；2 月锚点钳 28 日，边界时刻差 8 小时）",
			start.Format("2006-01-02 15:04 MST"), end.Format("2006-01-02 15:04 MST"),
			wantStart.Format("2006-01-02 15:04 MST"), wantEnd.Format("2006-01-02 15:04 MST"))
	}
	if got := start.Format("2006-01-02"); got != "2026-02-28" {
		t.Fatalf("RED: 锚点 31 在 2 月应钳到 28 日，周期起点 = %s", got)
	}
}

// 记账日键与周期口径一致：北京时间 03-31 00:30 的播放，其日账
// 行（UTC 口径日键 03-30）在上海周期 [03-31, 04-30) 内必须被
// 计入用量；基线 trafficUsedBytes 按日键查，查不到 → 用量 0。
func TestBatch10TrafficUsedCountsShanghaiPeriod(t *testing.T) {
	pool := batch10ProtoPool(t)
	s := batch10ProtoServer(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`INSERT INTO user_traffic_usage_daily (user_id, day, relay_bytes, local_bytes, direct_plays, updated_at)
		 VALUES (1, '2026-03-30', 100, 0, 0, now())`); err != nil {
		t.Fatalf("seed daily: %v", err)
	}
	// 上海墙钟周期 [03-31, 04-30)：该行是北京时间 03-31 00:30 的播放。
	start := time.Date(2026, 3, 31, 0, 0, 0, 0, batch10CST)
	end := time.Date(2026, 4, 30, 0, 0, 0, 0, batch10CST)
	used, err := s.trafficUsedBytes(ctx, 1, start, end)
	if err != nil {
		t.Fatalf("trafficUsedBytes: %v", err)
	}
	if used != 100 {
		t.Fatalf("RED: 上海周期 [03-31, 04-30) 内用量 = %d，want 100（北京时间 03-31 00:30 的播放被 UTC 日键 03-30 漏计）", used)
	}
}

// 2 月锚点钳制对照：锚点 31、2 月 15 日 → 周期 [01-31, 02-28)。
func TestBatch10PeriodBoundsFebClampControl(t *testing.T) {
	batch10SetLocalUTC(t)
	ref := time.Date(2026, 2, 15, 12, 0, 0, 0, batch10CST)
	start, end := periodBounds(31, ref)
	if got := start.In(batch10CST).Format("2006-01-02"); got != "2026-01-31" {
		t.Fatalf("周期起点 = %s, want 2026-01-31", got)
	}
	if got := end.In(batch10CST).Format("2006-01-02"); got != "2026-02-28" {
		t.Fatalf("RED: 周期终点 = %s, want 2026-02-28（锚点 31 在 2 月须钳到 28 日）", got)
	}
}

// ---------- 第 7 组：DB 抖动注入（proto 侧） ----------

// 流量刷盘 DB 报错 → 失败批次不得静默丢失，须保留在内存待重试。
func TestBatch10TrafficFlushDeadDBRetains(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	s := New(batch10DeadPool(t), cfg)
	s.s7.trafficOn = true
	key := trafficKey{UserID: 7, Day: "2026-03-31"}
	s.s7.trafficMu.Lock()
	s.s7.trafficPending[key] = &trafficCell{Relay: 123, Local: 45, Plays: 1}
	s.s7.trafficMu.Unlock()
	s.trafficFlushNow()
	s.s7.trafficMu.Lock()
	defer s.s7.trafficMu.Unlock()
	if _, ok := s.s7.trafficPending[key]; !ok {
		t.Fatal("RED: 刷盘 DB 报错后该批流量从内存清除且无落盘——123+45 字节永久丢失，应保留待重试")
	}
}

// 门禁判定 DB 报错 → 不得 fail-open 放行。
func TestBatch10TrafficGateDeadDBFailClosed(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	s := New(batch10DeadPool(t), cfg)
	if !s.userTrafficExhausted(context.Background(), 7) {
		t.Fatal("RED: 门禁判定 DB 报错时返回不限流（fail-open）——DB 抖动期间超额用户可继续播放，应 fail-closed")
	}
}

// ---------- 第 8 组：容器 TZ=UTC 边界 ----------

// periodBounds 的结果不得随 time.Local 漂移：同一锚点、同一时刻，
// time.Local=UTC 与 =上海 时必须算出同一周期。
func TestBatch10PeriodBoundsTZInvariant(t *testing.T) {
	ref := time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)
	old := time.Local
	defer func() { time.Local = old }()
	time.Local = time.UTC
	s1, e1 := periodBounds(31, ref)
	time.Local = batch10CST
	s2, e2 := periodBounds(31, ref)
	if !s1.Equal(s2) || !e1.Equal(e2) {
		t.Fatalf("RED: periodBounds(31, %s) 随 time.Local 漂移：UTC 下 [%d, %d)，上海下 [%d, %d)（unix 秒；容器 TZ 决定周期边界）",
			ref.Format("2006-01-02 15:04"),
			s1.Unix(), e1.Unix(), s2.Unix(), e2.Unix())
	}
}
