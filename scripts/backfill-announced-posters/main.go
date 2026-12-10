// Command backfill-announced-posters 是一次性存量修复脚本
// （只备不用：由 parent 在代码修复部署后择时执行，本仓 CI 不
// 调用它；本脚本不由施工方在生产执行）。
//
// 背景：日历占位行（is_announced=true）建行时没写海报字段
// （insertAnnouncedEpisode 的 INSERT 列单漏了 poster_path /
// primary_image_url / backdrop_path / backdrop_image_url 四列），
// 且 enrich_status 直接写 'done' 不进常规认领，父级海报兜底
// （EnrichApply）够不着它们——12-08 起新增的 201 条占位行
// 全是无图行。代码侧已随本脚本同 PR 修复（建行时从父级抄）；
// 本脚本只处理存量：对 is_announced 且四图全空的单集行，从
// 父级季行（优先）／剧行（兜底）抄四字段，只填空、已有不动。
//
// 不要走 episode_still：这批行 201/201 无 file_path，夜间截
// 帧够不着。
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

const targetCountSQL = `SELECT count(*) FROM emby_items ph
WHERE ph.is_announced IS TRUE AND ph.item_type = 'episode'
  AND ph.deleted_at IS NULL AND ph.merged_into_id IS NULL
  AND (ph.poster_path IS NULL OR ph.poster_path = '')
  AND (ph.primary_image_url IS NULL OR ph.primary_image_url = '')
  AND (ph.backdrop_path IS NULL OR ph.backdrop_path = '')
  AND (ph.backdrop_image_url IS NULL OR ph.backdrop_image_url = '')`

const backfillSQL = `UPDATE emby_items ph
SET poster_path = COALESCE(
      (SELECT NULLIF(poster_path, '') FROM emby_items WHERE id = ph.parent_id AND deleted_at IS NULL AND merged_into_id IS NULL),
      (SELECT NULLIF(poster_path, '') FROM emby_items WHERE id = ph.series_id AND deleted_at IS NULL AND merged_into_id IS NULL)),
    primary_image_url = COALESCE(
      (SELECT NULLIF(primary_image_url, '') FROM emby_items WHERE id = ph.parent_id AND deleted_at IS NULL AND merged_into_id IS NULL),
      (SELECT NULLIF(primary_image_url, '') FROM emby_items WHERE id = ph.series_id AND deleted_at IS NULL AND merged_into_id IS NULL)),
    backdrop_path = COALESCE(
      (SELECT NULLIF(backdrop_path, '') FROM emby_items WHERE id = ph.parent_id AND deleted_at IS NULL AND merged_into_id IS NULL),
      (SELECT NULLIF(backdrop_path, '') FROM emby_items WHERE id = ph.series_id AND deleted_at IS NULL AND merged_into_id IS NULL)),
    backdrop_image_url = COALESCE(
      (SELECT NULLIF(backdrop_image_url, '') FROM emby_items WHERE id = ph.parent_id AND deleted_at IS NULL AND merged_into_id IS NULL),
      (SELECT NULLIF(backdrop_image_url, '') FROM emby_items WHERE id = ph.series_id AND deleted_at IS NULL AND merged_into_id IS NULL))
WHERE ph.is_announced IS TRUE AND ph.item_type = 'episode'
  AND ph.deleted_at IS NULL AND ph.merged_into_id IS NULL
  AND (ph.poster_path IS NULL OR ph.poster_path = '')
  AND (ph.primary_image_url IS NULL OR ph.primary_image_url = '')
  AND (ph.backdrop_path IS NULL OR ph.backdrop_path = '')
  AND (ph.backdrop_image_url IS NULL OR ph.backdrop_image_url = '')`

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

	report := func(stage string) {
		var n int64
		if err := conn.QueryRow(ctx, targetCountSQL).Scan(&n); err != nil {
			fmt.Fprintln(os.Stderr, "count:", err)
			os.Exit(1)
		}
		fmt.Printf("%s announced 四图全空 = %d\n", stage, n)
	}
	report("before")

	if !*commit {
		fmt.Println("dry-run：未写库。确认计数后加 --commit 执行。")
		return
	}
	tag, err := conn.Exec(ctx, backfillSQL)
	if err != nil {
		fmt.Fprintln(os.Stderr, "update:", err)
		os.Exit(1)
	}
	fmt.Println("updated rows =", tag.RowsAffected())
	report("after")
}
