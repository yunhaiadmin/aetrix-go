// dynamiclibrary 对拍 Go 侧驱动：真 dynamiclibrary.Runner.Tick
// 跑一轮（种子已把两动态库设为到期），结果由 dump.py 比对。
//
// Env: DATABASE_URL。
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/dynamiclibrary"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

func main() {
	ctx := context.Background()
	pg, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "pool:", err)
		os.Exit(1)
	}
	defer pg.Close()
	getenv := func(k string) string { return os.Getenv(k) }
	cfg, err := config.Load("")
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(1)
	}
	tmdbClient := tmdb.New(cfg, workers.NewSysConfig(pg), nil)
	runner := dynamiclibrary.New(pg, tmdbClient,
		dynamiclibrary.ConfigFromEnv(getenv), slog.Default())
	if os.Getenv("BENCH") == "1" {
		// 基准：lib2 单库刷新 ×5（每轮复位后 Tick，lib3 恒失败
		// 快退、开销可忽略），与 bench.py 同口径。
		var total float64
		runs := 5
		for i := 0; i < runs; i++ {
			if _, err := pg.Exec(ctx, `DELETE FROM emby_dynamic_library_items
				WHERE library_id = 2`); err != nil {
				fmt.Fprintln(os.Stderr, "reset members:", err)
				os.Exit(1)
			}
			if _, err := pg.Exec(ctx, `UPDATE emby_libraries
				SET last_refresh_status = NULL,
				    next_refresh_at = '2020-01-01 00:00:00'
				WHERE id = 2`); err != nil {
				fmt.Fprintln(os.Stderr, "reset lib:", err)
				os.Exit(1)
			}
			t0 := time.Now()
			runner.Tick(ctx)
			total += float64(time.Since(t0).Microseconds()) / 1000.0
		}
		fmt.Printf("go tick (lib2 refresh + lib3 fast-fail): avg %.1f ms over %d runs\n",
			total/float64(runs), runs)
		return
	}
	runner.Tick(ctx)
	fmt.Println("tick done")
}
