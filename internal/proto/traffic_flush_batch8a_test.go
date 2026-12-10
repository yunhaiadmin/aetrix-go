package proto

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

// 批 8a：流量刷盘持久化（PLAN §4 H1）。
// trafficFlushNow 旧行为：两个 Exec 全是 `_, _`，刷盘前内存 map 已
// 清空，失败批次永久丢失。本文件先红后绿：先用注入失败的桩复现
// “失败即丢”，再改代码变绿。

var errBatch8aBoom = errors.New("batch8a injected exec failure")

// batch8aSeedUser 往待刷 map 里直接种一行用户流量账。
func batch8aSeedUser(t *testing.T, s *Server, userID, relay, local, plays int64) trafficKey {
	t.Helper()
	key := trafficKey{UserID: userID, Day: time.Now().Format("2006-01-02")}
	s.s7.trafficMu.Lock()
	s.s7.trafficPending[key] = &trafficCell{Relay: relay, Local: local, Plays: plays}
	s.s7.trafficMu.Unlock()
	return key
}

// batch8aSeedLine 往待刷 map 里直接种一行线路流量账。
func batch8aSeedLine(t *testing.T, s *Server, host string, relay, local int64) lineTrafficKey {
	t.Helper()
	key := lineTrafficKey{Host: host, Day: time.Now().Format("2006-01-02")}
	s.s7.trafficMu.Lock()
	s.s7.trafficLinePending[key] = &trafficCell{Relay: relay, Local: local}
	s.s7.trafficMu.Unlock()
	return key
}

func batch8aPendingUser(t *testing.T, s *Server, key trafficKey) (*trafficCell, bool) {
	t.Helper()
	s.s7.trafficMu.Lock()
	defer s.s7.trafficMu.Unlock()
	cell, ok := s.s7.trafficPending[key]
	return cell, ok
}

func batch8aPendingLine(t *testing.T, s *Server, key lineTrafficKey) (*trafficCell, bool) {
	t.Helper()
	s.s7.trafficMu.Lock()
	defer s.s7.trafficMu.Unlock()
	cell, ok := s.s7.trafficLinePending[key]
	return cell, ok
}

// batch8aClearPending 清空待刷 map（测试收尾，避免 30 秒 flusher
// 迟到走到 nil pool）。
func batch8aClearPending(t *testing.T, s *Server) {
	t.Helper()
	s.s7.trafficMu.Lock()
	s.s7.trafficPending = map[trafficKey]*trafficCell{}
	s.s7.trafficLinePending = map[lineTrafficKey]*trafficCell{}
	s.s7.trafficMu.Unlock()
}

// batch8aFailNStub 返回一个 Exec 桩：前 failN 次调用失败，之后成功
// 并记下最后一次调用的参数；calls 计总调用次数。
func batch8aFailNStub(failN *int, calls *int, gotArgs *[]any) func(context.Context, *pgxpool.Pool, string, ...any) error {
	return func(_ context.Context, _ *pgxpool.Pool, _ string, args ...any) error {
		*calls++
		if *failN > 0 {
			*failN--
			return errBatch8aBoom
		}
		*gotArgs = append([]any(nil), args...)
		return nil
	}
}

func TestTrafficFlushBatch8aRetainsBatchOnExecFailure(t *testing.T) {
	s := newTestServer(t)
	s.s7.trafficOn = true
	t.Cleanup(func() { batch8aClearPending(t, s) })
	var buf bytes.Buffer
	s.log = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	key := batch8aSeedUser(t, s, 9001, 123456, 789, 3)
	failN := 1 << 30 // 一直失败
	calls := 0
	var gotArgs []any
	old := trafficFlushExec
	trafficFlushExec = batch8aFailNStub(&failN, &calls, &gotArgs)
	t.Cleanup(func() { trafficFlushExec = old })

	before := trafficFlushFailedRows.Load()
	s.trafficFlushNow()

	if calls != trafficFlushMaxAttempts {
		t.Errorf("Exec calls=%d, want %d（有界重试次数）", calls, trafficFlushMaxAttempts)
	}
	cell, ok := batch8aPendingUser(t, s, key)
	if !ok {
		t.Fatalf("失败批次丢失：刷盘失败后 pending 里找不到 user %d 的账", key.UserID)
	}
	if cell.Relay != 123456 || cell.Local != 789 || cell.Plays != 3 {
		t.Errorf("保留的批次被改写：relay=%d local=%d plays=%d, want 123456/789/3",
			cell.Relay, cell.Local, cell.Plays)
	}
	if got := trafficFlushFailedRows.Load() - before; got != 1 {
		t.Errorf("失败计数增量=%d, want 1", got)
	}
	logged := buf.String()
	if !strings.Contains(logged, `"level":"ERROR"`) || !strings.Contains(logged, "traffic flush failed") {
		t.Errorf("未记 Error 级结构化日志，日志内容：%q", logged)
	}
	if !strings.Contains(logged, "123456") {
		t.Errorf("Error 日志缺批次大小（relay_bytes=123456），日志内容：%q", logged)
	}
}

func TestTrafficFlushBatch8aRetriesThenSucceeds(t *testing.T) {
	s := newTestServer(t)
	s.s7.trafficOn = true
	t.Cleanup(func() { batch8aClearPending(t, s) })
	var buf bytes.Buffer
	s.log = slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	key := batch8aSeedUser(t, s, 9002, 100, 50, 2)
	failN := 1 << 30 // 第一轮一直失败
	calls := 0
	var gotArgs []any
	old := trafficFlushExec
	trafficFlushExec = batch8aFailNStub(&failN, &calls, &gotArgs)
	t.Cleanup(func() { trafficFlushExec = old })

	before := trafficFlushFailedRows.Load()
	s.trafficFlushNow()
	if _, ok := batch8aPendingUser(t, s, key); !ok {
		t.Fatalf("第一轮失败后批次丢失，无法验证合并重试")
	}

	// 期间又记一笔同 key 的账（直接累加，等价于 trafficNoteBytes
	// 的记账，但不启动 30 秒 flusher）：重试时必须带上合并后的数。
	s.s7.trafficMu.Lock()
	s.s7.trafficPending[key].Relay += 1000
	s.s7.trafficMu.Unlock()

	// 第二轮：前两次失败、第三次成功。先清掉第一轮的日志，只看本轮。
	buf.Reset()
	failN = 2
	calls = 0
	gotArgs = nil
	s.trafficFlushNow()

	if calls != 3 {
		t.Errorf("重试成功轮 Exec calls=%d, want 3（两次失败＋一次成功）", calls)
	}
	if _, ok := batch8aPendingUser(t, s, key); ok {
		t.Errorf("重试成功后批次仍在 pending 里，未清空")
	}
	if got := trafficFlushFailedRows.Load() - before; got != 1 {
		t.Errorf("失败计数增量=%d, want 1（只计第一轮的最终失败行）", got)
	}
	// 合并后的账：relay=1100, local=50, plays=2。
	if len(gotArgs) != 5 {
		t.Fatalf("成功轮 Exec 参数个数=%d, want 5，args=%v", len(gotArgs), gotArgs)
	}
	if gotArgs[2] != int64(1100) || gotArgs[3] != int64(50) || gotArgs[4] != int64(2) {
		t.Errorf("成功轮 Exec 参数 relay/local/plays=%v/%v/%v, want 1100/50/2", gotArgs[2], gotArgs[3], gotArgs[4])
	}
	if strings.Contains(buf.String(), `"level":"ERROR"`) {
		t.Errorf("重试成功轮不应再记 Error 日志，日志内容：%q", buf.String())
	}
}

// TestTrafficFlushBatch8aRealDBRetainsThenRecovers 真库复现：流量表不
// 存在时刷盘失败（relation does not exist），用户行＋线路行都必须
// 保留；建表后再刷一次，两行如数落库、pending 清空。
func TestTrafficFlushBatch8aRealDBRetainsThenRecovers(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	defer pool.Close()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	s := New(pool, cfg)
	s.s7.trafficOn = true
	t.Cleanup(func() { batch8aClearPending(t, s) })

	setup := []string{
		`DROP TABLE IF EXISTS user_traffic_usage_daily, line_traffic_usage_daily, server_realm_lines, server_realms CASCADE`,
		`CREATE TABLE server_realms (id bigserial PRIMARY KEY, is_active boolean NOT NULL DEFAULT true, sort_order bigint NOT NULL DEFAULT 0)`,
		`CREATE TABLE server_realm_lines (id bigserial PRIMARY KEY, realm_id bigint NOT NULL REFERENCES server_realms(id), url text, is_active boolean NOT NULL DEFAULT true, sort_order bigint NOT NULL DEFAULT 0)`,
		`INSERT INTO server_realms (id, is_active, sort_order) VALUES (1, true, 0)`,
		`INSERT INTO server_realm_lines (id, realm_id, url, is_active, sort_order) VALUES (1, 1, 'https://line-a.example.com', true, 0)`,
	}
	for _, q := range setup {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("setup: %v\nSQL: %s", err, q)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS user_traffic_usage_daily, line_traffic_usage_daily, server_realm_lines, server_realms CASCADE`)
	})

	day := time.Now().Format("2006-01-02")
	userKey := batch8aSeedUser(t, s, 9003, 5000, 600, 7)
	lineKey := batch8aSeedLine(t, s, "line-a.example.com", 8000, 900)

	// 第一轮：流量表不存在，刷盘失败，两行都必须保留。
	before := trafficFlushFailedRows.Load()
	s.trafficFlushNow()
	if got := trafficFlushFailedRows.Load() - before; got != 2 {
		t.Errorf("第一轮失败计数增量=%d, want 2（用户行＋线路行）", got)
	}
	cell, ok := batch8aPendingUser(t, s, userKey)
	if !ok || cell.Relay != 5000 || cell.Local != 600 || cell.Plays != 7 {
		t.Errorf("第一轮失败后用户行丢失/改写：ok=%v cell=%+v", ok, cell)
	}
	lcell, ok := batch8aPendingLine(t, s, lineKey)
	if !ok || lcell.Relay != 8000 || lcell.Local != 900 {
		t.Errorf("第一轮失败后线路行丢失/改写：ok=%v cell=%+v", ok, lcell)
	}

	// 建表后再刷一次：两行如数落库、pending 清空。
	for _, q := range []string{
		`CREATE TABLE user_traffic_usage_daily (user_id bigint NOT NULL, day date NOT NULL, relay_bytes bigint NOT NULL DEFAULT 0, local_bytes bigint NOT NULL DEFAULT 0, direct_plays bigint NOT NULL DEFAULT 0, updated_at timestamptz, PRIMARY KEY (user_id, day))`,
		`CREATE TABLE line_traffic_usage_daily (line_id bigint NOT NULL, day date NOT NULL, relay_bytes bigint NOT NULL DEFAULT 0, local_bytes bigint NOT NULL DEFAULT 0, updated_at timestamptz, PRIMARY KEY (line_id, day))`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("create traffic tables: %v", err)
		}
	}
	s.trafficFlushNow()
	if _, ok := batch8aPendingUser(t, s, userKey); ok {
		t.Errorf("第二轮成功后用户行仍在 pending 里")
	}
	if _, ok := batch8aPendingLine(t, s, lineKey); ok {
		t.Errorf("第二轮成功后线路行仍在 pending 里")
	}
	var relay, local, plays int64
	if err := pool.QueryRow(ctx,
		`SELECT relay_bytes, local_bytes, direct_plays FROM user_traffic_usage_daily WHERE user_id=$1 AND day=$2`,
		9003, day).Scan(&relay, &local, &plays); err != nil {
		t.Fatalf("查用户落库行：%v", err)
	}
	if relay != 5000 || local != 600 || plays != 7 {
		t.Errorf("用户落库 relay/local/plays=%d/%d/%d, want 5000/600/7", relay, local, plays)
	}
	var lrelay, llocal int64
	if err := pool.QueryRow(ctx,
		`SELECT relay_bytes, local_bytes FROM line_traffic_usage_daily WHERE line_id=$1 AND day=$2`,
		1, day).Scan(&lrelay, &llocal); err != nil {
		t.Fatalf("查线路落库行：%v", err)
	}
	if lrelay != 8000 || llocal != 900 {
		t.Errorf("线路落库 relay/local=%d/%d, want 8000/900", lrelay, llocal)
	}
}
