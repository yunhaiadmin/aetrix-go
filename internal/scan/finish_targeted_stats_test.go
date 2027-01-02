package scan

// finish_targeted_stats_test.go —— DV-88 次要项回归：定向轮
// finishScan 的 stats 分家（Python finish_scan 口径）。
//
// Python 的合并只发生在 _write_scan_state（库行写回）：
// _merge_targeted_sources 的 docstring 明示「返回新字典，不改
// 调用方的 stats（扫描流水记的是本轮自己的结果，不跟着合并）」，
// _finish_scan_run 拿到的是本轮原始 stats。Go 旧实现把合并后的
// 同一份 JSON 同时写库行与流水（emby_scan_runs.stats）——上一
// 轮的点名失败文案于是被继承进后续成功轮的 stats 来源条目，
// 后台看 stats 会误以为成功轮也报了错（生产 run 1597 实证）。
// run 的 error 列是单轮权威口径，stats 必须与之一致：流水记
// 本轮、库行记合并。
//
// 真库门控：MB_TEST_DATABASE_URL（与 dv78/mb1318 同口径，
// CI 无此 env 自动跳过）。

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestFinishScanTargetedRunStatsNotMerged(t *testing.T) {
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
		// finishScan 同事务 bump 列表缓存版本键，需要 system_configs。
		`CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text)`,
		`CREATE TABLE emby_libraries (id bigint PRIMARY KEY, is_scanning boolean,
			last_scan_at timestamptz, scan_started_at timestamptz,
			scan_status text, scan_stats text, scan_error text, item_count int)`,
		`CREATE TABLE emby_scan_runs (id bigint PRIMARY KEY, library_id bigint,
			status text, finished_at timestamptz, duration_ms bigint,
			stats text, error text)`,
		`CREATE TABLE emby_items (id bigint PRIMARY KEY, library_id bigint,
			item_type text, deleted_at timestamptz, merged_into_id bigint,
			file_path text)`,
		`INSERT INTO emby_libraries (id, item_count) VALUES (1, 0)`,
		`INSERT INTO emby_scan_runs (id, library_id, status) VALUES (99, 1, 'running')`,
	}
	for _, sql := range stmts {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("建表/种子失败 (%s): %v", sql, err)
		}
	}

	// 上一份库行统计：来源 A 上轮全量扫到 100 个文件、且带一条
	// 点名失败文案（旧轮的错误，正是会被误继承的那条）。
	oldJSON := `{"sources":[` +
		`{"label":"mount://1/A","kind":"mount","files":100,"walk_ms":5000,"error":"mount://1/A: 上轮失败文案"},` +
		`{"label":"mount://1/B","kind":"mount","files":50,"walk_ms":3000}` +
		`]}`
	// 本轮（定向，只走 B）：A 没走（files=0/walk_ms=0/无 error），
	// B 走了 3 个文件。本轮无任何失败。
	stats := NewScanStats()
	stats.AddSourceEntry(SourceEntry{Label: "mount://1/A", Kind: "mount", Files: 0, WalkMs: 0})
	stats.AddSourceEntry(SourceEntry{Label: "mount://1/B", Kind: "mount", Files: 3, WalkMs: 12})

	lib := &Library{ID: 1, ScanStats: &oldJSON}
	snap := &Snapshot{LibraryID: 1, Targeted: true,
		LimitPrefixes: []string{"mount://1/B/某剧 (2026)/Season 1"}}
	runID := int64(99)
	scanner := &Scanner{Store: &Store{}, Pool: pool, Cfg: Config{RunKeep: 0}}
	if err := scanner.finishScan(ctx, lib, snap, &runID, time.Now(), stats); err != nil {
		t.Fatalf("finishScan 失败: %v", err)
	}

	sourceByLabel := func(raw string) map[string]map[string]any {
		t.Helper()
		var doc map[string]any
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatalf("stats JSON 解析失败: %v", err)
		}
		out := map[string]map[string]any{}
		for _, e := range doc["sources"].([]any) {
			m := e.(map[string]any)
			out[m["label"].(string)] = m
		}
		return out
	}

	// 流水：记本轮自己的结果——A 必须是本轮零条目、无 error。
	var runStats string
	if err := pool.QueryRow(ctx, `SELECT stats FROM emby_scan_runs WHERE id=99`).Scan(&runStats); err != nil {
		t.Fatalf("读回流水 stats 失败: %v", err)
	}
	runA := sourceByLabel(runStats)["mount://1/A"]
	if runA == nil {
		t.Fatal("流水 stats 缺来源 A 条目")
	}
	if files, _ := runA["files"].(float64); files != 0 {
		t.Fatalf("流水 stats 的 A 应为本轮条目 (files=0)，got files=%v（被合并继承）", files)
	}
	if errText, _ := runA["error"].(string); errText != "" {
		t.Fatalf("流水 stats 的 A 不应带旧轮错误文案，got %q", errText)
	}

	// 库行：仍记合并后的统计——A 保留旧条目（files=100、旧文案
	// 在），B 以本轮为准（files=3）。库行合并口径不许跟着改。
	var libStats string
	if err := pool.QueryRow(ctx, `SELECT scan_stats FROM emby_libraries WHERE id=1`).Scan(&libStats); err != nil {
		t.Fatalf("读回库行 scan_stats 失败: %v", err)
	}
	libSrc := sourceByLabel(libStats)
	if files, _ := libSrc["mount://1/A"]["files"].(float64); files != 100 {
		t.Fatalf("库行 stats 的 A 应保留旧条目 (files=100)，got %v", files)
	}
	if files, _ := libSrc["mount://1/B"]["files"].(float64); files != 3 {
		t.Fatalf("库行 stats 的 B 应为本轮条目 (files=3)，got %v", files)
	}
}
