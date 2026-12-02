// Command backfill-l050 是 L-050 的一次性存量修复脚本（只备不用：
// 由 parent 在代码修复部署后择时执行，本仓 CI 不调用它）。
//
// 背景：Go 扫描移植漏掉 Python 侧两处隐含维护——emby_items 的
// date_added（models.MediaItem 的 Column default）与 identity_bound /
// has_identity（identity_gate flush 钩子物化列）。2026-11-30 第 4 步
// Go 扫描接管后新入库行三列成片 NULL：TG 入库播报（选片硬条件
// date_added 非空且 14 天内）断播、已绑定剧的新集不上货架。
// 代码侧已随本脚本同 PR 修复；本脚本只处理存量：
//
//  1. date_added IS NULL 的行回填为「执行时刻」（用户 2026-12-02
//     拍板口径：让这批行落进播报的 14 天窗口，由播报程序自然汇总
//     补播一轮）；可用 --date-added-value 显式指定其它时刻。
//  2. identity_bound / has_identity 按 identity_gate 的
//     compute_flag_map 口径全表重算（自身绑定 = tmdb/imdb strip 后
//     非空，或 external_ids 任一在用来源键非空；season/episode
//     跟随所属 series 已绑定且未软删；其余类型 has_identity 恒真），
//     只写与现值不同的行（IS DISTINCT FROM），可重复执行。
//  3. 同批审计（go-port-missed-behaviors-20261202）其余 NULL 存量
//     按各自 Python 口径补齐：is_hidden / metadata_locked NULL →
//     false（MB-04，模型默认值）；enrich_attempts / enrich_priority /
//     enrich_failed_reschedules / enrich_none_reschedules NULL → 0、
//     enrich_field_refill_done NULL → false（MB-05，模型默认值）；
//     pinyin_full / pinyin_initials 任一为 NULL 的行按 name 用
//     pinyin 包（pinyin_sort.make_pinyin_fields 移植）重算（MB-06）；
//     date_modified NULL → 取该行 date_added（MB-03：这批行从未被
//     Go 侧更新过，创建时间即最后修改时间；date_added 段先行执行
//     保证其非空）。
//
// 默认 dry-run（只数不写）；加 --commit 才真正写库。连接串走
// --dsn 或 env DATABASE_URL。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/pinyin"
)

// externalIDKeys 与 identity_gate.EXTERNAL_ID_KEYS 逐字一致。
var externalIDKeys = []string{"tmdb", "imdb", "douban", "bangumi", "anilist", "tvmaze", "tvdb"}

// externalBoundSQL 与 enrich 包 externalBoundSQL 同一构造（identity_gate
// ._external_bound_sql）：任一键「正形命中且空形不命中」。
func externalBoundSQL(col string) string {
	parts := make([]string, 0, len(externalIDKeys))
	for _, k := range externalIDKeys {
		parts = append(parts, fmt.Sprintf(
			`((%[1]s LIKE '%%"%[2]s": "%%' OR %[1]s LIKE '%%"%[2]s":"%%') AND NOT (%[1]s LIKE '%%"%[2]s": ""%%' OR %[1]s LIKE '%%"%[2]s":""%%'))`,
			col, k))
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

// ownExpr 行自身已绑定的 SQL 判据（identity_gate._own_bound）。
func ownExpr(alias string) string {
	return fmt.Sprintf(`((%[1]s.tmdb_id IS NOT NULL AND trim(%[1]s.tmdb_id) <> '')
		OR (%[1]s.imdb_id IS NOT NULL AND trim(%[1]s.imdb_id) <> '')
		OR (%[1]s.external_ids IS NOT NULL AND %[2]s))`,
		alias, externalBoundSQL(alias+".external_ids"))
}

// flagsCTE 计算每行的应然标记（与 compute_flag_map 逐项对应：
// series 有效判据按 series 行原始字段现算、不读其物化列、不校验
// 目标行类型——与 Python 口径逐字对齐）。
func flagsCTE() string {
	return fmt.Sprintf(`
WITH flags AS (
	SELECT i.id,
		%[1]s AS own,
		CASE
			WHEN i.item_type IN ('movie','series') THEN %[1]s
			WHEN i.item_type IN ('season','episode') THEN %[1]s OR EXISTS (
				SELECT 1 FROM emby_items s
				WHERE s.id = i.series_id AND s.deleted_at IS NULL AND %[2]s)
			ELSE true
		END AS verdict
	FROM emby_items i
)`, ownExpr("i"), ownExpr("s"))
}

const mismatchWhere = `WHERE i.identity_bound IS DISTINCT FROM f.own
	OR i.has_identity IS DISTINCT FROM f.verdict`

func main() {
	dsn := flag.String("dsn", os.Getenv("DATABASE_URL"), "PG 连接串（或 env DATABASE_URL）")
	commit := flag.Bool("commit", false, "真正写库（缺省 dry-run 只数不写）")
	dateAddedValue := flag.String("date-added-value", "",
		"date_added 回填值（RFC3339）；缺省为执行时刻（补播口径）")
	flag.Parse()

	if *dsn == "" {
		fmt.Fprintln(os.Stderr, "缺少连接串：--dsn 或 env DATABASE_URL")
		os.Exit(2)
	}
	fillTime := time.Now()
	if *dateAddedValue != "" {
		t, err := time.Parse(time.RFC3339, *dateAddedValue)
		if err != nil {
			fmt.Fprintf(os.Stderr, "--date-added-value 解析失败: %v\n", err)
			os.Exit(2)
		}
		fillTime = t
	}

	ctx := context.Background()
	conn, err := pgx.Connect(ctx, *dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接失败: %v\n", err)
		os.Exit(1)
	}
	defer conn.Close(ctx)

	mode := "dry-run（只数不写）"
	if *commit {
		mode = "commit（写库）"
	}
	fmt.Printf("backfill-l050 模式=%s date_added 回填值=%s\n",
		mode, fillTime.Format(time.RFC3339))

	// ---- date_added 存量 ----
	var nullAdded int64
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM emby_items WHERE date_added IS NULL`).Scan(&nullAdded); err != nil {
		fmt.Fprintf(os.Stderr, "统计 date_added 失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("date_added IS NULL: %d 行\n", nullAdded)
	rows, err := conn.Query(ctx,
		`SELECT item_type, count(*) FROM emby_items
		 WHERE date_added IS NULL GROUP BY item_type ORDER BY item_type`)
	if err != nil {
		fmt.Fprintf(os.Stderr, "按类型统计失败: %v\n", err)
		os.Exit(1)
	}
	for rows.Next() {
		var typ string
		var n int64
		if err := rows.Scan(&typ, &n); err != nil {
			fmt.Fprintf(os.Stderr, "读取类型统计失败: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("  其中 %s: %d 行\n", typ, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "类型统计失败: %v\n", err)
		os.Exit(1)
	}

	// ---- 身份标记存量 ----
	countMismatch := func() (int64, error) {
		var n int64
		err := conn.QueryRow(ctx,
			flagsCTE()+` SELECT count(*) FROM flags f
			 JOIN emby_items i ON i.id = f.id `+mismatchWhere).Scan(&n)
		return n, err
	}
	mismatch, err := countMismatch()
	if err != nil {
		fmt.Fprintf(os.Stderr, "统计身份标记差异失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("identity_bound / has_identity 与应然值不一致: %d 行\n", mismatch)

	// ---- 简单默认段（MB-03/04/05）：NULL → 模型默认值 ----
	// date_modified 段依赖 date_added 已回填，执行序在 date_added 之后。
	type segment struct {
		label string
		where string
		set   string
	}
	segments := []segment{
		{"is_hidden", "is_hidden IS NULL", "is_hidden = false"},
		{"metadata_locked", "metadata_locked IS NULL", "metadata_locked = false"},
		{"enrich_attempts", "enrich_attempts IS NULL", "enrich_attempts = 0"},
		{"enrich_priority", "enrich_priority IS NULL", "enrich_priority = 0"},
		{"enrich_failed_reschedules", "enrich_failed_reschedules IS NULL", "enrich_failed_reschedules = 0"},
		{"enrich_none_reschedules", "enrich_none_reschedules IS NULL", "enrich_none_reschedules = 0"},
		{"enrich_field_refill_done", "enrich_field_refill_done IS NULL", "enrich_field_refill_done = false"},
		{"date_modified", "date_modified IS NULL", "date_modified = date_added"},
	}
	countSeg := func(s segment) (int64, error) {
		var n int64
		err := conn.QueryRow(ctx,
			`SELECT count(*) FROM emby_items WHERE `+s.where).Scan(&n)
		return n, err
	}
	segCounts := make([]int64, len(segments))
	for i, s := range segments {
		n, err := countSeg(s)
		if err != nil {
			fmt.Fprintf(os.Stderr, "统计 %s 失败: %v\n", s.label, err)
			os.Exit(1)
		}
		segCounts[i] = n
		fmt.Printf("%s: %d 行\n", s.label, n)
	}

	// ---- 拼音段（MB-06）：任一拼音列 NULL 的行按 name 重算 ----
	countPinyin := func() (int64, error) {
		var n int64
		err := conn.QueryRow(ctx,
			`SELECT count(*) FROM emby_items
			 WHERE pinyin_full IS NULL OR pinyin_initials IS NULL`).Scan(&n)
		return n, err
	}
	nullPinyin, err := countPinyin()
	if err != nil {
		fmt.Fprintf(os.Stderr, "统计拼音存量失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("pinyin_full / pinyin_initials 任一为 NULL: %d 行\n", nullPinyin)

	if !*commit {
		fmt.Println("dry-run 结束，未写任何数据。确认后加 --commit 执行。")
		return
	}

	// ---- 写库 ----
	if nullAdded > 0 {
		tag, err := conn.Exec(ctx,
			`UPDATE emby_items SET date_added = $1 WHERE date_added IS NULL`, fillTime)
		if err != nil {
			fmt.Fprintf(os.Stderr, "回填 date_added 失败: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("date_added 已回填: %d 行\n", tag.RowsAffected())
	}
	for i, s := range segments {
		if segCounts[i] == 0 {
			continue
		}
		tag, err := conn.Exec(ctx,
			`UPDATE emby_items SET `+s.set+` WHERE `+s.where)
		if err != nil {
			fmt.Fprintf(os.Stderr, "回填 %s 失败: %v\n", s.label, err)
			os.Exit(1)
		}
		fmt.Printf("%s 已回填: %d 行\n", s.label, tag.RowsAffected())
	}
	if mismatch > 0 {
		tag, err := conn.Exec(ctx,
			flagsCTE()+` UPDATE emby_items i
			 SET identity_bound = f.own, has_identity = f.verdict
			 FROM flags f WHERE i.id = f.id AND (`+
				`i.identity_bound IS DISTINCT FROM f.own
				OR i.has_identity IS DISTINCT FROM f.verdict)`)
		if err != nil {
			fmt.Fprintf(os.Stderr, "重算身份标记失败: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("身份标记已重算: %d 行\n", tag.RowsAffected())
	}
	if nullPinyin > 0 {
		rows, err := conn.Query(ctx,
			`SELECT id, name FROM emby_items
			 WHERE pinyin_full IS NULL OR pinyin_initials IS NULL ORDER BY id`)
		if err != nil {
			fmt.Fprintf(os.Stderr, "读取拼音存量失败: %v\n", err)
			os.Exit(1)
		}
		type pyRow struct {
			id   int64
			name string
		}
		var todo []pyRow
		for rows.Next() {
			var r pyRow
			if err := rows.Scan(&r.id, &r.name); err != nil {
				rows.Close()
				fmt.Fprintf(os.Stderr, "读取拼音存量行失败: %v\n", err)
				os.Exit(1)
			}
			todo = append(todo, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			fmt.Fprintf(os.Stderr, "读取拼音存量失败: %v\n", err)
			os.Exit(1)
		}
		done := 0
		for _, r := range todo {
			if _, err := conn.Exec(ctx,
				`UPDATE emby_items SET pinyin_full = $2, pinyin_initials = $3 WHERE id = $1`,
				r.id, pinyin.Full(r.name), pinyin.Initials(r.name)); err != nil {
				fmt.Fprintf(os.Stderr, "回填拼音失败（id=%d）: %v\n", r.id, err)
				os.Exit(1)
			}
			done++
		}
		fmt.Printf("拼音已重算: %d 行\n", done)
	}

	// ---- 对账 ----
	var leftAdded, leftMismatch, leftPinyin int64
	if err := conn.QueryRow(ctx,
		`SELECT count(*) FROM emby_items WHERE date_added IS NULL`).Scan(&leftAdded); err != nil {
		fmt.Fprintf(os.Stderr, "对账 date_added 失败: %v\n", err)
		os.Exit(1)
	}
	if leftMismatch, err = countMismatch(); err != nil {
		fmt.Fprintf(os.Stderr, "对账身份标记失败: %v\n", err)
		os.Exit(1)
	}
	if leftPinyin, err = countPinyin(); err != nil {
		fmt.Fprintf(os.Stderr, "对账拼音失败: %v\n", err)
		os.Exit(1)
	}
	leftSegs := int64(0)
	for _, s := range segments {
		n, err := countSeg(s)
		if err != nil {
			fmt.Fprintf(os.Stderr, "对账 %s 失败: %v\n", s.label, err)
			os.Exit(1)
		}
		leftSegs += n
	}
	fmt.Printf("对账：date_added 残 NULL %d 行，身份标记残差异 %d 行，"+
		"默认段残 NULL 合计 %d 行，拼音残 NULL %d 行\n",
		leftAdded, leftMismatch, leftSegs, leftPinyin)
	if leftAdded != 0 || leftMismatch != 0 || leftSegs != 0 || leftPinyin != 0 {
		os.Exit(1)
	}
}
