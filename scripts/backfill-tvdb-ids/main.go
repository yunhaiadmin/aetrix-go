// Command backfill-tvdb-ids 是一次性存量回填脚本（只备不用：
// 由 parent 在 TVDB 真查到部署后择时执行，本仓 CI 不调用它）。
//
// 背景：TVDB 真查到（2026-12-11）新增 tvdb_id 列＋索引，刮削与
// 扫描两处 ApplyDetails 自部署起对新入库/新刮削的剧双写 tvdb_id
// 列与 external_ids JSON；但存量 7,826 部有 tmdb_id 的剧
// （2026-12-11 实测）列仍为空，AnyProviderIdEquals=Tvdb.<id>
// 查不到它们。本脚本逐部调 TMDB 详情（external_ids.tvdb_id）
// 回填存量。
//
// 宇宙：live 未合并的 series，且 tmdb_id 非空、tvdb_id 为空
// （无 tmdb_id 的 2,044 部剧本次不覆盖——无 TMDB 号可查）。
// 速率：复用 tmdb 客户端内建限流器（默认 4/s）与详情缓存，
// 满速约 33 分钟，低峰 1–2 小时。单线程顺序跑，不并发。
//
// 默认 dry-run（调 TMDB 只数不写）；加 --commit 才真正写库。
// 连接串走 --dsn 或 env DATABASE_URL；TMDB 密钥走进程环境
// （TMDB_API_KEY(S)）或 SystemConfig tmdb_api_keys，与 worker
// 同口径（config.Load + workers.NewSysConfig）。
//
// 三类计数口径：
//   - found：TMDB 详情 external_ids.tvdb_id 非空，可回填；
//     commit 时写列＋JSON 双写（与两处 ApplyDetails 同口径，
//     JSON 只填空、不覆盖已有键），只写 tvdb_id 仍为空的行，
//     可重复执行。
//   - missing：TMDB 详情无 tvdb_id（TMDB 侧未收录该号、或该剧
//     无 TVDB 映射），跳过不写。
//   - failed：TMDB 调用失败（重试 1 次仍失败），跳过不写空——
//     失败行不写 tvdb_id，留待下次重跑。
//
// 验收（合署部署后 parent 执行时核对）：回填后 tvdb_id 非空
// series 数与脚本 found 计数一致；抽查 20 部剧，列值与 TMDB
// external_ids.tvdb_id 逐一对得上。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

type row struct {
	ID          int64
	TmdbID      string
	ExternalIDs string
}

// mergeExternalIDsJSONFillOnly 只填空合并一个键进 external_ids
// JSON（坏 JSON 按空表处理；已有同键非空值不覆盖；未改动原样
// 返回）。与 internal/scan 的同名 helper 同口径。
func mergeExternalIDsJSONFillOnly(raw, key, value string) string {
	value = strings.TrimSpace(value)
	if key == "" || value == "" {
		return raw
	}
	ids := map[string]string{}
	if strings.TrimSpace(raw) != "" {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			for k, v := range parsed {
				if s, ok := v.(string); ok {
					ids[k] = s
				}
			}
		}
	}
	if strings.TrimSpace(ids[key]) != "" {
		return raw
	}
	ids[key] = value
	b, err := json.Marshal(ids)
	if err != nil {
		return raw
	}
	return string(b)
}

// extractTvdbID 从 TMDB 详情取 external_ids.tvdb_id。TMDB 该
// 字段是 JSON 数字（如 367340）不是字符串，取值口径与
// enrich/scan 的 mStr 一致：string/float64/int/json.Number 都
// 认（数字转十进制字符串、去空格），缺失/null 返回 ""。
// 2026-12-11 回填 --commit 曾只认 string，7,826 部全被计为
// missing、写 0 行。
func extractTvdbID(data map[string]any) string {
	if data == nil {
		return ""
	}
	ext, ok := data["external_ids"].(map[string]any)
	if !ok {
		return ""
	}
	switch v := ext["tvdb_id"].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case json.Number:
		return strings.TrimSpace(v.String())
	}
	return ""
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
	pool, err := pgxpool.New(ctx, *dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "连接失败:", err)
		os.Exit(1)
	}
	defer pool.Close()

	mode := "dry-run（只数不写）"
	if *commit {
		mode = "commit（写库）"
	}
	fmt.Println("模式:", mode)

	cfg, err := config.Load(os.Getenv("AETRIX_GO_ENV_FILE"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "配置加载失败:", err)
		os.Exit(1)
	}
	client := tmdb.New(cfg, workers.NewSysConfig(pool), nil)

	// 宇宙：live 未合并 series，有 tmdb_id、无 tvdb_id。
	// tvdb_id 列不存在时（部署前误跑）查询直接报错退出，不静默空跑。
	q := `SELECT id, tmdb_id, COALESCE(external_ids, '') FROM emby_items
		WHERE deleted_at IS NULL AND merged_into_id IS NULL
		  AND item_type = 'series'
		  AND NULLIF(TRIM(tmdb_id), '') IS NOT NULL
		  AND NULLIF(TRIM(tvdb_id), '') IS NULL
		ORDER BY id`
	if *limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", *limit)
	}
	rows, err := pool.Query(ctx, q)
	if err != nil {
		fmt.Fprintln(os.Stderr, "查询失败（tvdb_id 列可能尚未部署）:", err)
		os.Exit(1)
	}
	var items []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.ID, &r.TmdbID, &r.ExternalIDs); err != nil {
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
	fmt.Println("待回填 series:", len(items))

	var found, missing, failed int
	var failedSamples, missingSamples []string
	type fill struct {
		id  int64
		tv  string
		raw string
	}
	var fills []fill
	for i, it := range items {
		data, err := client.Details(ctx, it.TmdbID, "series")
		if err != nil {
			// 失败重试 1 次（瞬时抖动）；仍失败计 failed，不写空。
			time.Sleep(2 * time.Second)
			data, err = client.Details(ctx, it.TmdbID, "series")
		}
		if err != nil {
			failed++
			if len(failedSamples) < 5 {
				failedSamples = append(failedSamples,
					fmt.Sprintf("id=%d tmdb_id=%s err=%v", it.ID, it.TmdbID, err))
			}
			continue
		}
		tv := extractTvdbID(data)
		if tv == "" {
			missing++
			if len(missingSamples) < 5 {
				missingSamples = append(missingSamples,
					fmt.Sprintf("id=%d tmdb_id=%s", it.ID, it.TmdbID))
			}
			continue
		}
		found++
		fills = append(fills, fill{id: it.ID, tv: tv, raw: it.ExternalIDs})
		if (i+1)%500 == 0 {
			fmt.Printf("进度 %d/%d found=%d missing=%d failed=%d\n",
				i+1, len(items), found, missing, failed)
		}
	}

	fmt.Println("可回填 found:", found)
	fmt.Println("无 tvdb 号 missing:", missing)
	fmt.Println("调用失败 failed:", failed)
	for _, s := range missingSamples {
		fmt.Println("  missing 样例:", s)
	}
	for _, s := range failedSamples {
		fmt.Println("  failed 样例:", s)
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
	for _, f := range fills {
		merged := mergeExternalIDsJSONFillOnly(f.raw, "tvdb", f.tv)
		tag, err := tx.Exec(ctx,
			`UPDATE emby_items SET tvdb_id = $2, external_ids = $3
				WHERE id = $1 AND NULLIF(TRIM(tvdb_id), '') IS NULL`,
			f.id, f.tv, merged)
		if err != nil {
			fmt.Fprintln(os.Stderr, "写库失败:", err)
			os.Exit(1)
		}
		updated += tag.RowsAffected()
	}
	if err := tx.Commit(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "提交事务失败:", err)
		os.Exit(1)
	}
	fmt.Println("已写回填行:", updated)
}
