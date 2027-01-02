package biz

// 2026-12-30 启动期 DDL 死锁根治：biz Bootstrap 的非阻塞 DDL ensure
// 已挪到 listen 就绪后的后台 goroutine（MarkListening 放行）。
// 纯单测：不依赖数据库。

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

type deferredLogBuf struct {
	mu sync.Mutex
	sb strings.Builder
}

func (b *deferredLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.Write(p)
}

func (b *deferredLogBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.String()
}

func TestDeferredDDLWaitsForListenRecoversAndLogs(t *testing.T) {
	var buf deferredLogBuf
	s := &Server{
		log:         slog.New(slog.NewTextHandler(&buf, nil)),
		listenReady: make(chan struct{}),
	}
	order := make(chan string, 3)
	done := make(chan struct{})
	ensures := []dbx.DeferredEnsure{
		{Name: "panic_one", Fn: func(context.Context) error { order <- "panic_one"; panic("boom") }},
		{Name: "fail_one", Fn: func(context.Context) error { order <- "fail_one"; return errors.New("ddl lock timeout") }},
		{Name: "ok_one", Fn: func(context.Context) error { order <- "ok_one"; return nil }},
	}
	go func() {
		s.runDeferredDDL(context.Background(), ensures)
		close(done)
	}()

	// listen 就绪前不执行任何项目。
	select {
	case name := <-order:
		t.Fatalf("listen 就绪前不应执行 deferred ensure，got %s", name)
	case <-time.After(60 * time.Millisecond):
	}

	s.MarkListening()
	s.MarkListening() // 幂等
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runDeferredDDL 未在 listen 就绪后结束（疑似 panic 未回收或卡死）")
	}
	close(order)
	var got []string
	for n := range order {
		got = append(got, n)
	}
	if strings.Join(got, ",") != "panic_one,fail_one,ok_one" {
		t.Fatalf("执行顺序 = %v, want [panic_one fail_one ok_one]（单项 panic 不应中断后续）", got)
	}

	logs := buf.String()
	for _, want := range []string{
		"biz deferred ddl started",
		"biz deferred ddl panic",
		"ensure=panic_one",
		"biz deferred ddl ensure failed",
		"ensure=fail_one",
		"ddl lock timeout",
		"biz deferred ddl ensure done",
		"ensure=ok_one",
		"elapsed_ms=",
		"biz deferred ddl finished",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("结构化日志缺少 %q：\n%s", want, logs)
		}
	}
}

func TestDeferredDDLCanceledBeforeListenSkips(t *testing.T) {
	var buf deferredLogBuf
	s := &Server{
		log:         slog.New(slog.NewTextHandler(&buf, nil)),
		listenReady: make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ran := false
	s.runDeferredDDL(ctx, []dbx.DeferredEnsure{
		{Name: "should_not_run", Fn: func(context.Context) error { ran = true; return nil }},
	})
	if ran {
		t.Fatal("ctx 已取消时不应执行任何 deferred ensure")
	}
	if !strings.Contains(buf.String(), "biz deferred ddl skipped before listen ready") {
		t.Fatalf("应记录跳过日志：\n%s", buf.String())
	}
}

// 非阻塞 DDL 清单钉住：CONCURRENTLY 索引/触发器 ensure 都在后台清单里，
// 不会悄悄回到 Bootstrap 同步段挡 listen。
func TestDeferredDDLEnsuresCoversNonBlockingIndexesAndTriggers(t *testing.T) {
	s := &Server{}
	var names []string
	for _, en := range s.deferredDDLEnsures() {
		if en.Name == "" || en.Fn == nil {
			t.Fatalf("deferred ensure 项不完整：%+v", en)
		}
		names = append(names, en.Name)
	}
	want := []string{
		"calendar_premiere_index",
		"probe_counts_index",
		"enrich_counts_index",
		"enrich_recent_done_index",
		"tvdb_id_column_and_index",
		// 先回填后建索引（索引建在终值上，见 biz.go 清单注释）。
		"pinyin_variants_backfill",
		"pinyin_variants_index",
		"people_indexes",
		"counts_agg_triggers",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("deferredDDLEnsures = %v, want %v", names, want)
	}
}
