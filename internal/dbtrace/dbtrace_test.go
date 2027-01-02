package dbtrace

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/reqstats"
)

func TestScrubSQL(t *testing.T) {
	in := "SELECT * FROM web_users WHERE email = 'a@b.c' AND token = 'secret''x'\n  AND id = $1"
	out := ScrubSQL(in)
	if strings.Contains(out, "a@b.c") || strings.Contains(out, "secret") {
		t.Fatalf("字面量未脱敏: %s", out)
	}
	if !strings.Contains(out, "$1") || strings.Contains(out, "\n") {
		t.Fatalf("占位符/空白归一异常: %s", out)
	}
	long := ScrubSQL("SELECT " + strings.Repeat("x", 2000))
	if len([]rune(long)) > 520 {
		t.Fatalf("未截断: %d", len([]rune(long)))
	}
}

func TestTracerSlowOnlyAndCounters(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	tr := New(log, 50*time.Millisecond)
	ctx := context.Background()

	// 快查询：不打日志，计数 +1。
	c1 := tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "SELECT 1", Args: []any{"pw"}})
	tr.TraceQueryEnd(c1, nil, pgx.TraceQueryEndData{})
	if buf.Len() != 0 {
		t.Fatalf("快查询不应打日志: %s", buf.String())
	}

	// 慢查询：打一条，含脱敏 SQL 与耗时，不含参数值。
	c2 := tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{
		SQL: "SELECT * FROM t WHERE pw = 'hunter2'", Args: []any{"hunter2"}})
	time.Sleep(60 * time.Millisecond)
	tr.TraceQueryEnd(c2, nil, pgx.TraceQueryEndData{Err: errors.New("boom")})
	out := buf.String()
	if !strings.Contains(out, "慢查询") || !strings.Contains(out, "duration_ms") {
		t.Fatalf("慢查询日志缺失: %s", out)
	}
	if strings.Contains(out, "hunter2") {
		t.Fatalf("参数/字面量泄漏进日志: %s", out)
	}

	st := tr.Stats()
	if st.Queries != 2 || st.Slow != 1 || st.Errors != 1 {
		t.Fatalf("计数异常: %+v", st)
	}
}

func TestThresholdFromEnv(t *testing.T) {
	t.Setenv("SLOW_QUERY_MS", "")
	if got := ThresholdFromEnv(); got != time.Second {
		t.Fatalf("缺省应 1s: %v", got)
	}
	t.Setenv("SLOW_QUERY_MS", "250")
	if got := ThresholdFromEnv(); got != 250*time.Millisecond {
		t.Fatalf("250ms: %v", got)
	}
	t.Setenv("SLOW_QUERY_MS", "0")
	if got := ThresholdFromEnv(); got != 0 {
		t.Fatalf("0=关: %v", got)
	}
	t.Setenv("SLOW_QUERY_MS", "junk")
	if got := ThresholdFromEnv(); got != time.Second {
		t.Fatalf("非法回落缺省: %v", got)
	}
}

func TestTracerAccumulatesReqStats(t *testing.T) {
	tr := New(nil, 0)
	ctx, counter := reqstats.WithCounter(context.Background())
	for i := 0; i < 3; i++ {
		c := tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "SELECT $1", Args: []any{"x"}})
		time.Sleep(2 * time.Millisecond)
		tr.TraceQueryEnd(c, nil, pgx.TraceQueryEndData{})
	}
	snap := counter.Snapshot()
	if snap.DBRoundTrips != 3 {
		t.Fatalf("db_round_trips = %d, want 3", snap.DBRoundTrips)
	}
	if snap.DBTotalMs < 6 {
		t.Fatalf("db_total_ms = %v, want >= 6", snap.DBTotalMs)
	}
	// 无计数器的 ctx（后台任务）不 panic、进程计数照常。
	c := tr.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	tr.TraceQueryEnd(c, nil, pgx.TraceQueryEndData{})
	if got := tr.Stats().Queries; got != 4 {
		t.Fatalf("进程计数 = %d, want 4", got)
	}
}
