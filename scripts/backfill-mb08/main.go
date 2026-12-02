// Command backfill-mb08 是 MB-08/MB-10 的一次性存量修复脚本
// （只备不用：由 parent 在代码修复部署后择时执行，本仓 CI 不
// 调用它；本脚本不由施工方在生产执行）。
//
// 背景：Go probe 重建 emby_media_streams 时漏写 is_default /
// is_forced / is_external 三列（Python media_probe 的白名单
// _PROBE_STREAM_COLS 不含三列、探针行恒为 ORM 默认 False），
// subtitlescan 插入漏写 is_forced，probe 章节派生段漏写
// emby_media_segments.is_suppressed——存量行三列成片 NULL。
// 代码侧已随本脚本同 PR 修复；本脚本只处理存量：
//
//  1. emby_media_streams 中 is_default / is_forced / is_external
//     任一为 NULL 的行，把为 NULL 的列置 false（逐列 COALESCE，
//     已有真值不动）。报告计数（2026-12-02）：三列 NULL 各
//     2095 行、为同一行集。
//  2. emby_media_segments 中 is_suppressed 为 NULL 的行置 false。
//     报告计数（2026-12-02）：38 / 61 行。
//
// 默认 dry-run（只数不写）；加 --commit 才真正写库，写后复数
// 应为 0。连接串走 --dsn 或 env DATABASE_URL。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5"
)

func main() {
	commit := flag.Bool("commit", false, "真正写库（缺省 dry-run 只数）")
	dsn := flag.String("dsn", os.Getenv("DATABASE_URL"), "PG 连接串（或 env DATABASE_URL）")
	flag.Parse()
	if *dsn == "" {
		fmt.Fprintln(os.Stderr, "缺少连接串：--dsn 或 env DATABASE_URL")
		os.Exit(2)
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, *dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "connect:", err)
		os.Exit(1)
	}
	defer conn.Close(ctx)

	counts := []struct {
		label string
		sql   string
	}{
		{"streams.is_default NULL", `SELECT count(*) FROM emby_media_streams WHERE is_default IS NULL`},
		{"streams.is_forced NULL", `SELECT count(*) FROM emby_media_streams WHERE is_forced IS NULL`},
		{"streams.is_external NULL", `SELECT count(*) FROM emby_media_streams WHERE is_external IS NULL`},
		{"segments.is_suppressed NULL", `SELECT count(*) FROM emby_media_segments WHERE is_suppressed IS NULL`},
	}
	report := func(stage string) {
		for _, c := range counts {
			var n int64
			if err := conn.QueryRow(ctx, c.sql).Scan(&n); err != nil {
				fmt.Fprintln(os.Stderr, "count:", err)
				os.Exit(1)
			}
			fmt.Printf("%s %s = %d\n", stage, c.label, n)
		}
	}
	report("before")

	if !*commit {
		fmt.Println("dry-run：未写库。确认计数后加 --commit 执行。")
		return
	}
	tag, err := conn.Exec(ctx, `
		UPDATE emby_media_streams
		SET is_default = COALESCE(is_default, false),
		    is_forced = COALESCE(is_forced, false),
		    is_external = COALESCE(is_external, false)
		WHERE is_default IS NULL OR is_forced IS NULL OR is_external IS NULL`)
	if err != nil {
		fmt.Fprintln(os.Stderr, "update streams:", err)
		os.Exit(1)
	}
	fmt.Println("streams updated rows =", tag.RowsAffected())
	tag, err = conn.Exec(ctx, `
		UPDATE emby_media_segments SET is_suppressed = false
		WHERE is_suppressed IS NULL`)
	if err != nil {
		fmt.Fprintln(os.Stderr, "update segments:", err)
		os.Exit(1)
	}
	fmt.Println("segments updated rows =", tag.RowsAffected())
	report("after")
}
