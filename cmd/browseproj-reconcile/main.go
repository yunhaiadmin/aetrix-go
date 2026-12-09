// Command browseproj-reconcile 是浏览投影对账脚本（PR-1，设计
// §3.2 兜底口径）：抽一库做覆盖比对（投影行数 vs live 代表组数、
// 抽样行键比对），对不上把差异组打脏（reason=reconcile），供
// PR-2 排水工人追平。全量对账低峰跑。
//
// 用法：
//
//	MB_TEST_DATABASE_URL 未用；库连接走配置（AETRIX_GO_ENV_FILE
//	指向 .env，或进程环境 DATABASE_URL，进程环境优先）：
//	go run ./cmd/browseproj-reconcile -lib 2
//	go run ./cmd/browseproj-reconcile -lib 2 -shelf-gate 0 -sample 100 -dry-run
//
// 退出码：0＝对账完成且零差异；2＝对账完成但有差异（已打脏，除
// 非 -dry-run）；1＝出错。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/browseproj"
)

func main() {
	libID := flag.Int64("lib", 0, "要对账的库 id（必填）")
	shelfGate := flag.Int("shelf-gate", 1, "货架门模式：1 开、0 关")
	sample := flag.Int("sample", 50, "抽样行键比对数（0 = 全比）")
	dryRun := flag.Bool("dry-run", false, "只出报告、不写脏队")
	flag.Parse()
	if *libID <= 0 {
		flag.Usage()
		os.Exit(1)
	}
	cfg, err := config.Load(os.Getenv("AETRIX_GO_ENV_FILE"))
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	dsn := cfg.DatabaseURL()
	if dsn == "" {
		log.Fatal("DATABASE_URL is empty: <redacted>")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	rep, err := browseproj.ReconcileLibrary(ctx, pool, *libID, *shelfGate == 1, *sample, !*dryRun)
	if err != nil {
		log.Fatalf("reconcile: %v", err)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rep); err != nil {
		log.Fatalf("encode: %v", err)
	}
	if len(rep.MissingIDs) > 0 || len(rep.ExtraIDs) > 0 || rep.SampleMismatches > 0 {
		fmt.Fprintf(os.Stderr, "MISMATCH lib=%d live=%d proj=%d missing=%d extra=%d sample_mismatch=%d marked_dirty=%d\n",
			rep.LibraryID, rep.LiveCount, rep.ProjCount,
			len(rep.MissingIDs), len(rep.ExtraIDs), rep.SampleMismatches, rep.MarkedDirty)
		os.Exit(2)
	}
	fmt.Fprintf(os.Stderr, "OK lib=%d live=%d proj=%d\n", rep.LibraryID, rep.LiveCount, rep.ProjCount)
}
