// Command backfill-episode-numbers 是一次性存量修复脚本（只备不用：
// 由 parent 在解析修复部署后择时执行，本仓 CI 不调用它）。
//
// 背景：扫描文件名解析漏提五类集号（L-085 上游根因），全库 1,852 条
// live 未合并单集的 episode_number 为 NULL（2026-12-10 实测）：
//  1. S01EP09 / S01EE01 式（E 后夹 P 或 E），1,098 条；
//  2. S<年份>E<集号>式（S1940E01，季号年份），322 条（全是猫和老鼠）；
//  3. S0101 粘连式（S01E01），264 条；
//  4. [01][…] 方括号集号（后紧跟另一组方括号标签），9 条。
//
// 代码侧已随本脚本同 PR 修复（internal/scan.ParseMediaFilename）；
// 本脚本只处理存量：对 episode_number IS NULL 的 live 未合并单集
// 用修后解析重提集号。只读 SQL 镜像估算的 dry-run 三数：可提 802、
// 冲突 891（季号不一致 105＋集号已被占 528＋批内重号 258）、不可提
// 159；回填后预期 NULL 余量 1,050 条（冲突与不可提之和，逐条有说法）。
//
// 默认 dry-run（只数不写）；加 --commit 才真正写库。连接串走
// --dsn 或 env DATABASE_URL。
//
// 三类计数口径：
//   - 可提：解析出集号，且季号与现值一致（解析出季号才比），且
//     同 series+season 下无其他 live 行已占该集号（含本轮已分配
//     的——后分配的行计入冲突，不静默造重号）。
//   - 冲突：解析出集号，但季号与现值不一致，或同 series+season
//     下已有其他 live 行占该集号；一律跳过不写，等人工定夺。
//   - 不可提：解析不出集号（如文件名根本无集号），跳过。
//
// 只写与现值不同的行（WHERE episode_number IS NULL），可重复执行。
// 集号只写 episode_number 一列，不动 name/season_number/其他字段。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/scan"
)

type row struct {
	ID           int64
	FilePath     string
	SeriesID     *int64
	SeasonNumber *int64
}

func main() {
	dsn := flag.String("dsn", os.Getenv("DATABASE_URL"), "PG 连接串（或 env DATABASE_URL）")
	commit := flag.Bool("commit", false, "真正写库（缺省 dry-run 只数不写）")
	limit := flag.Int("limit", 0, "最多处理行数（0=不限）")
	flag.Parse()
	if *dsn == "" {
		fmt.Fprintln(os.Stderr, "缺少连接串：--dsn 或 env DATABASE_URL")
		os.Exit(2)
	}
	ctx := context.Background()
	pool, err := pgx.Connect(ctx, *dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "连接失败:", err)
		os.Exit(1)
	}
	defer pool.Close(ctx)

	mode := "dry-run（只数不写）"
	if *commit {
		mode = "commit（写库）"
	}
	fmt.Println("模式:", mode)

	q := `SELECT id, file_path, series_id, season_number FROM emby_items
		WHERE deleted_at IS NULL AND merged_into_id IS NULL
		  AND item_type = 'episode' AND episode_number IS NULL
		ORDER BY id`
	if *limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", *limit)
	}
	rows, err := pool.Query(ctx, q)
	if err != nil {
		fmt.Fprintln(os.Stderr, "查询失败:", err)
		os.Exit(1)
	}
	var items []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.ID, &r.FilePath, &r.SeriesID, &r.SeasonNumber); err != nil {
			fmt.Fprintln(os.Stderr, "读行失败:", err)
			os.Exit(1)
		}
		items = append(items, r)
	}
	rows.Close()
	if rows.Err() != nil {
		fmt.Fprintln(os.Stderr, "读行失败:", rows.Err())
		os.Exit(1)
	}
	fmt.Println("待处理 NULL 行:", len(items))

	// 本轮已分配的 (series_id, season, episode)，防同批造重号。
	assigned := map[string]bool{}
	keyOf := func(series *int64, season *int64, ep int) string {
		sid, sno := int64(0), int64(-1)
		if series != nil {
			sid = *series
		}
		if season != nil {
			sno = *season
		}
		return fmt.Sprintf("%d/%d/%d", sid, sno, ep)
	}
	var fillable, conflict, unfillable int
	var fill []row
	var fillEp []int
	var conflictSamples, unfillSamples []string
	for _, it := range items {
		// 行本身就是 episode，解析一律按剧集库口径（与入库时
		// tvshows 库的解析口径一致；Sxxxx/[01] 两形态只在 tv
		// 口径下生效）。
		parsed := scan.ParseMediaFilename(it.FilePath, "tvshows")
		if parsed.Episode == nil {
			unfillable++
			if len(unfillSamples) < 5 {
				unfillSamples = append(unfillSamples, it.FilePath)
			}
			continue
		}
		ep := *parsed.Episode
		season := it.SeasonNumber
		if parsed.Season != nil {
			ps := int64(*parsed.Season)
			if season != nil && ps != *season {
				conflict++
				if len(conflictSamples) < 5 {
					conflictSamples = append(conflictSamples,
						fmt.Sprintf("id=%d 季号不一致：现值=%d 解析=%d %s", it.ID, *season, *parsed.Season, it.FilePath))
				}
				continue
			}
			season = &ps
		}
		if it.SeriesID != nil {
			var taken bool
			err := pool.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM emby_items
					WHERE deleted_at IS NULL AND merged_into_id IS NULL
					  AND item_type = 'episode' AND series_id = $1
					  AND season_number IS NOT DISTINCT FROM $2
					  AND episode_number = $3 AND id <> $4)`,
				*it.SeriesID, season, ep, it.ID).Scan(&taken)
			if err != nil {
				fmt.Fprintln(os.Stderr, "冲突检查失败:", err)
				os.Exit(1)
			}
			if taken || assigned[keyOf(it.SeriesID, season, ep)] {
				conflict++
				if len(conflictSamples) < 5 {
					conflictSamples = append(conflictSamples,
						fmt.Sprintf("id=%d 同 series+season 下集号 %d 已被占 %s", it.ID, ep, it.FilePath))
				}
				continue
			}
			assigned[keyOf(it.SeriesID, season, ep)] = true
		}
		fillable++
		fill = append(fill, it)
		fillEp = append(fillEp, ep)
	}

	fmt.Println("可提:", fillable)
	fmt.Println("冲突:", conflict)
	fmt.Println("不可提:", unfillable)
	for _, s := range conflictSamples {
		fmt.Println("  冲突样例:", s)
	}
	for _, s := range unfillSamples {
		fmt.Println("  不可提样例:", s)
	}

	if !*commit {
		fmt.Println("dry-run 结束，未写任何数据。确认后加 --commit 执行。")
		return
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "开启事务失败:", err)
		os.Exit(1)
	}
	defer tx.Rollback(ctx)
	var updated int64
	for i, it := range fill {
		tag, err := tx.Exec(ctx,
			`UPDATE emby_items SET episode_number = $2
				WHERE id = $1 AND episode_number IS NULL`,
			it.ID, fillEp[i])
		if err != nil {
			fmt.Fprintln(os.Stderr, "写库失败:", err)
			os.Exit(1)
		}
		updated += tag.RowsAffected()
	}
	if err := tx.Commit(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "提交失败:", err)
		os.Exit(1)
	}
	fmt.Println("已写回 episode_number:", updated)
}
