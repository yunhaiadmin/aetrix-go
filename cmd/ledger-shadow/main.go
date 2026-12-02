// Command ledger-shadow 是第 6 步 S7 的账本影子模式驱动：
// 把一份写账操作流（JSONL，每行 {method, path, body,
// authorization, content_type}；G9a 生产捕获行另带 {user_id, ts}）
// 重放到连着隔离影子库的 Go biz 服务上，再用
// biz.DiffLedgerTables 逐行比对影子库与真实库（余额 / 到期 /
// 流水哈希链），差异非 0 时退出码非 0。
//
// 重放凭据（G9b，设计稿 §4.2/§10）：捕获行不存原始 Authorization，
// 带 user_id 的行由驱动按影子库 token_version 用 SECRET_KEY 现签
// access JWT（webauth 唯一签发实现，见 op.go）；无 user_id 的行
// （易支付回调等）按 body 原文重放；夹具行的 authorization 字段
// 保留、原样使用。
//
// 开关：真实库 system_configs 的 go_ledger_shadow 须为 true
// （LEDGER_SHADOW_FORCE=1 可越过，供夹具与排障）。
//
// 环境：DATABASE_URL（真实库）、LEDGER_SHADOW_DATABASE_URL
// （影子库）、SECRET_KEY（与真实服务同值，重放的 JWT 才有效；
// 只用于签名，绝不打印）。
// 用法：ledger-shadow [-ts exact|minute|date|ignore] ops.jsonl
package main

import (
	"context"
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
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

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
	ops, err := parseOps(f)
	if err != nil {
		fail("%v", err)
	}

	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	svc := biz.New(shadowPool, log, secret)
	server := httptest.NewServer(svc.Handler())
	defer server.Close()
	client := &http.Client{Timeout: 60 * time.Second}
	lookup := shadowUserLookup(shadowPool)
	accessMinutes := webauth.EnvInt(os.Getenv,
		"ACCESS_TOKEN_EXPIRE_MINUTES", 120)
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
		header, missing, err := authorizationFor(ctx, o, []byte(secret),
			lookup, accessMinutes)
		if err != nil {
			fail("重放凭据准备失败 #%d: %v", i, err)
		}
		if missing {
			fmt.Printf("replay #%d %s %s: WARN user_id=%d 影子库无此用户，无凭据重放\n",
				i, o.Method, o.Path, *o.UserID)
		}
		if header != "" {
			req.Header.Set("Authorization", header)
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
