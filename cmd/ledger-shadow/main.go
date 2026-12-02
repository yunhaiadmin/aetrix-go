// Command ledger-shadow 是第 6 步 S7 的账本影子模式驱动：
// 把一份写账操作流（JSONL，每行 {method, path, body,
// authorization, content_type}）重放到连着隔离影子库的 Go biz
// 服务上，再用 biz.DiffLedgerTables 逐行比对影子库与真实库
// （余额 / 到期 / 流水哈希链），差异非 0 时退出码非 0。
//
// 开关：真实库 system_configs 的 go_ledger_shadow 须为 true
// （LEDGER_SHADOW_FORCE=1 可越过，供夹具与排障）。
//
// 环境：DATABASE_URL（真实库）、LEDGER_SHADOW_DATABASE_URL
// （影子库）、SECRET_KEY（与真实服务同值，重放的 JWT 才有效）。
// 用法：ledger-shadow [-ts exact|minute|date|ignore] ops.jsonl
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/biz"
)

type op struct {
	Method        string `json:"method"`
	Path          string `json:"path"`
	Body          string `json:"body"`
	Authorization string `json:"authorization"`
	ContentType   string `json:"content_type"`
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "ledger-shadow: "+format+"\n", args...)
	os.Exit(2)
}

func main() {
	tsMode := "minute"
	args := os.Args[1:]
	if len(args) >= 2 && args[0] == "-ts" {
		tsMode = args[1]
		args = args[2:]
	}
	if len(args) != 1 {
		fail("用法: ledger-shadow [-ts exact|minute|date|ignore] ops.jsonl")
	}
	realURL := os.Getenv("DATABASE_URL")
	shadowURL := os.Getenv("LEDGER_SHADOW_DATABASE_URL")
	secret := os.Getenv("SECRET_KEY")
	if realURL == "" || shadowURL == "" || secret == "" {
		fail("DATABASE_URL / LEDGER_SHADOW_DATABASE_URL / SECRET_KEY 必填")
	}
	ctx := context.Background()
	realPool, err := pgxpool.New(ctx, realURL)
	if err != nil {
		fail("真实库连接失败: %v", err)
	}
	defer realPool.Close()
	shadowPool, err := pgxpool.New(ctx, shadowURL)
	if err != nil {
		fail("影子库连接失败: %v", err)
	}
	defer shadowPool.Close()

	if os.Getenv("LEDGER_SHADOW_FORCE") != "1" &&
		!biz.ShadowEnabled(ctx, realPool) {
		fail("go_ledger_shadow 未开启（真实库 system_configs），拒绝重放")
	}

	f, err := os.Open(args[0])
	if err != nil {
		fail("打开操作流失败: %v", err)
	}
	defer f.Close()
	ops := []op{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var o op
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			fail("操作流解析失败: %v", err)
		}
		ops = append(ops, o)
	}
	if err := scanner.Err(); err != nil {
		fail("操作流读取失败: %v", err)
	}

	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	svc := biz.New(shadowPool, log, secret)
	server := httptest.NewServer(svc.Handler())
	defer server.Close()
	client := &http.Client{Timeout: 60 * time.Second}
	replayed, failed := 0, 0
	for i, o := range ops {
		var body io.Reader
		if o.Body != "" {
			body = strings.NewReader(o.Body)
		}
		req, err := http.NewRequestWithContext(ctx, o.Method,
			server.URL+o.Path, body)
		if err != nil {
			fail("构造请求失败 #%d: %v", i, err)
		}
		if o.Authorization != "" {
			req.Header.Set("Authorization", o.Authorization)
		}
		if o.ContentType != "" {
			req.Header.Set("Content-Type", o.ContentType)
		}
		resp, err := client.Do(req)
		if err != nil {
			fmt.Printf("replay #%d %s %s: ERROR %v\n", i, o.Method, o.Path, err)
			failed++
			continue
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 500 {
			fmt.Printf("replay #%d %s %s: %d\n", i, o.Method, o.Path,
				resp.StatusCode)
			failed++
			continue
		}
		replayed++
	}
	fmt.Printf("replayed=%d failed=%d ops=%d\n", replayed, failed, len(ops))

	diffs, err := biz.DiffLedgerTables(ctx, realPool, shadowPool, tsMode)
	if err != nil {
		fail("diff 失败: %v", err)
	}
	total := 0
	for _, d := range diffs {
		n := d.DiffCount()
		total += n
		status := "OK"
		if d.Missing {
			status = "MISSING"
			total++
		} else if n > 0 {
			status = "DIFF"
		}
		fmt.Printf("table %-28s real=%-6d shadow=%-6d diff=%-4d %s\n",
			d.Table, d.RowsA, d.RowsB, n, status)
		for _, line := range d.Diffs {
			fmt.Printf("    %s\n", line)
		}
	}
	fmt.Printf("total_diff=%d\n", total)
	if total > 0 || failed > 0 {
		os.Exit(1)
	}
}
