// mergeversions 对拍 Go 侧驱动：真 mergeversions.Runner.MergeOnce
// 跑一轮，输出与 run_python.py 同形的 {groups, merged}。
//
// Env: DATABASE_URL。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/mergeversions"
)

func main() {
	ctx := context.Background()
	pg, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "pool:", err)
		os.Exit(1)
	}
	defer pg.Close()
	runner := mergeversions.New(pg, nil, nil,
		mergeversions.Config{Getenv: os.Getenv}, slog.Default())
	groups, merged := runner.MergeOnce(ctx)
	b, _ := json.Marshal(map[string]int{"groups": groups, "merged": merged})
	fmt.Println(string(b))
}
