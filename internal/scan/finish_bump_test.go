package scan

// finish_bump_test.go —— 扫库终态 bump 列表去重缓存版本键
// （FYMS 代际键借鉴①）：finishScan（成功/partial/定向）与
// endScan（failed/interrupted，本轮可能已写入条目）都必须在
// 同事务 bump items_dedup_version_lib_<id>，否则新入库/已删
// 条目要等 TTL+SWR 才在列表刷新。
//
// 真库门控：MB_TEST_DATABASE_URL（与 finish_targeted 同口径）。

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestScanTerminalBumpsDedupVersion(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	defer pool.Close()
	stmts := []string{
		`DROP TABLE IF EXISTS emby_scan_runs, emby_items, emby_libraries, system_configs`,
		`CREATE TABLE emby_libraries (id bigint PRIMARY KEY, is_scanning boolean,
			last_scan_at timestamptz, scan_started_at timestamptz,
			scan_status text, scan_stats text, scan_error text, item_count int)`,
		`CREATE TABLE emby_scan_runs (id bigint PRIMARY KEY, library_id bigint,
			status text, finished_at timestamptz, duration_ms bigint,
			stats text, error text)`,
		`CREATE TABLE emby_items (id bigint PRIMARY KEY, library_id bigint,
			item_type text, deleted_at timestamptz, merged_into_id bigint,
			file_path text)`,
		`CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text)`,
		`INSERT INTO emby_libraries (id, item_count) VALUES (1, 0), (2, 0)`,
		`INSERT INTO emby_scan_runs (id, library_id, status) VALUES (99, 1, 'running'), (100, 2, 'running')`,
		`INSERT INTO system_configs (key, value) VALUES ('items_dedup_version_lib_1', '1000')`,
	}
	for _, sql := range stmts {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("建表/种子失败 (%s): %v", sql, err)
		}
	}
	versionOf := func(libID int64) string {
		t.Helper()
		var v string
		err := pool.QueryRow(ctx,
			`SELECT value FROM system_configs WHERE key = $1`,
			"items_dedup_version_lib_"+strconv.FormatInt(libID, 10)).Scan(&v)
		if err != nil {
			return ""
		}
		return v
	}

	scanner := &Scanner{Store: &Store{}, Pool: pool, Cfg: Config{RunKeep: 0}}
	stats := NewScanStats()
	stats.AddSourceEntry(SourceEntry{Label: "mount://1/A", Kind: "mount", Files: 3, WalkMs: 12})
	lib := &Library{ID: 1}
	snap := &Snapshot{LibraryID: 1, Targeted: true, LimitPrefixes: []string{"mount://1/A/某剧"}}
	runID := int64(99)
	if err := scanner.finishScan(ctx, lib, snap, &runID, time.Now(), stats); err != nil {
		t.Fatalf("finishScan 失败: %v", err)
	}
	if v := versionOf(1); v == "" || v == "1000" {
		t.Fatalf("finishScan 后版本键未推进：%q", v)
	}

	// 失败终态同样 bump（本轮可能已部分写入条目）。
	runID2 := int64(100)
	scanner.endScan(ctx, 2, &runID2, time.Now(), "failed", errors.New("boom"))
	if v := versionOf(2); v == "" {
		t.Fatal("endScan(failed) 后版本键不存在，应已 bump")
	}
}
