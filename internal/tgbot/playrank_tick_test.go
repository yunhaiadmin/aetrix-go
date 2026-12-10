// playrank_tick_test.go：PlayrankTick 的上海时间口径回归。
//
// 背景：容器是 UTC，插件 tick 传 time.Now()（UTC），PlayrankTick
// 曾把入参直接当上海时间做发送时刻与日期键判定，导致配置的
// 21:30 实际在北京时间次日 05:30 才触发。修法是在 Tick 入口把
// 入参归一化到 Asia/Shanghai。本文件用固定时刻钉住该行为。
//
// 真库测试走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与仓内
// 既有 tgbot 测试同口径；空榜路径不发消息、不需要 Sender。
package tgbot

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

func playrankTickTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	_, err = pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS system_configs (
			key text PRIMARY KEY, value text, description text, updated_at timestamptz
		);
		-- 包内其他测试会先建只有 (key, value) 两列的 system_configs；
		-- WriteValues 的 upsert 要写 updated_at，必须保证列存在。
		ALTER TABLE system_configs ADD COLUMN IF NOT EXISTS description text;
		ALTER TABLE system_configs ADD COLUMN IF NOT EXISTS updated_at timestamptz;
		CREATE TABLE IF NOT EXISTS emby_playback_sessions (
			item_id bigint, user_id bigint, position_ticks bigint, start_time timestamptz
		);
		-- emby_items 的列取与包内其他测试（paidbot2/paidbot）的并集，
		-- 再加本测试要的 duration_ticks / deleted_at；ALTER 补列是
		-- 为了兼容先跑的测试留下的较瘦表结构。
		CREATE TABLE IF NOT EXISTS emby_items (
			id bigint PRIMARY KEY, guid text, item_type text, series_id bigint,
			merged_into_id bigint, duration_ticks bigint, deleted_at timestamptz
		);
		ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS guid text;
		ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS item_type text;
		ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS series_id bigint;
		ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS merged_into_id bigint;
		ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS duration_ticks bigint;
		ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS deleted_at timestamptz;`)
	if err != nil {
		t.Fatalf("建测试表失败: %v", err)
	}
	return pool
}

// playrankTickTestBot 建一个只走空榜路径的 Bot：开关开、发送时刻
// 21:30、lastRun 清空；播放表留空，PushDailyRank 必走 "empty"。
func playrankTickTestBot(t *testing.T, pool *pgxpool.Pool) *Bot {
	t.Helper()
	ctx := context.Background()
	_, err := pool.Exec(ctx,
		`DELETE FROM system_configs WHERE key IN ('bot_playrank_enabled','bot_playrank_time','bot_playrank_last_run')`)
	if err != nil {
		t.Fatalf("清测试键失败: %v", err)
	}
	_, err = pool.Exec(ctx,
		`INSERT INTO system_configs (key, value) VALUES
			('bot_playrank_enabled', 'true'),
			('bot_playrank_time', '21:30')`)
	if err != nil {
		t.Fatalf("置测试键失败: %v", err)
	}
	return &Bot{Pool: pool, Cfg: bizcfg.New(pool)}
}

func playrankLastRun(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var v *string
	err := pool.QueryRow(context.Background(),
		`SELECT value FROM system_configs WHERE key = 'bot_playrank_last_run'`).Scan(&v)
	if err != nil {
		return ""
	}
	if v == nil {
		return ""
	}
	return *v
}

// UTC 13:30 = 北京时间 21:30，必须触发一次（空榜记 "day:empty"），
// 且日期键写上海日期。
func TestPlayrankTickTriggersAt2130CST(t *testing.T) {
	pool := playrankTickTestPool(t)
	b := playrankTickTestBot(t, pool)
	now := time.Date(2026, 12, 10, 13, 30, 0, 0, time.UTC)
	actions := b.PlayrankTick(context.Background(), now)
	if len(actions) != 1 || actions[0] != "day:empty" {
		t.Fatalf("13:30 UTC 动作 = %v, want [day:empty]", actions)
	}
	if got := playrankLastRun(t, pool); got != "2026-12-10" {
		t.Fatalf("日期键 = %q, want 2026-12-10（上海日期）", got)
	}
}

// UTC 21:30 = 北京时间次日 05:30，未到发送时刻，必须不触发、
// 不写日期键。
func TestPlayrankTickDoesNotTriggerAt2130UTC(t *testing.T) {
	pool := playrankTickTestPool(t)
	b := playrankTickTestBot(t, pool)
	now := time.Date(2026, 12, 10, 21, 30, 0, 0, time.UTC)
	if actions := b.PlayrankTick(context.Background(), now); len(actions) != 0 {
		t.Fatalf("21:30 UTC 动作 = %v, want 空", actions)
	}
	if got := playrankLastRun(t, pool); got != "" {
		t.Fatalf("日期键 = %q, want 空（不应写入）", got)
	}
}

// 同日第二次 tick 不重复触发（切换日防重：首次触发写上海日期键，
// 同日 22:30 CST 再来一次也只认该键）。
func TestPlayrankTickIdempotentSameDay(t *testing.T) {
	pool := playrankTickTestPool(t)
	b := playrankTickTestBot(t, pool)
	ctx := context.Background()
	first := b.PlayrankTick(ctx, time.Date(2026, 12, 10, 13, 30, 0, 0, time.UTC))
	if len(first) != 1 || first[0] != "day:empty" {
		t.Fatalf("首次动作 = %v, want [day:empty]", first)
	}
	second := b.PlayrankTick(ctx, time.Date(2026, 12, 10, 14, 30, 0, 0, time.UTC))
	if len(second) != 0 {
		t.Fatalf("同日第二次动作 = %v, want 空", second)
	}
}
