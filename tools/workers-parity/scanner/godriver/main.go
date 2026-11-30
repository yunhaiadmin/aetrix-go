// godriver 是 scanner 对拍的 Go 侧驱动：对夹具库逐个库调
// scan.Scanner.ScanLibrarySync(trigger=manual)，每库输出一行
// {"library_id": N, "stats": <Encode 后的 stats JSON>}。
//
// Env: DATABASE_URL；参数为库 id 列表。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/scan"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/probe"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

func main() {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		fatal("pool: %v", err)
	}
	defer pool.Close()
	cfg, err := config.Load("")
	if err != nil {
		fatal("config: %v", err)
	}
	store := &scan.Store{Pool: pool}
	sys := workers.NewSysConfig(pool)
	scanner := scan.NewScanner(store, pool, scan.LoadConfig(),
		&scan.TmdbRunner{Client: tmdb.New(cfg, sys, nil)},
		probe.ConfigFromEnv(cfg))
	for _, raw := range os.Args[1:] {
		libID, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			fatal("bad lib id %q", raw)
		}
		stats, err := scanner.ScanLibrarySync(ctx, libID, nil, "manual", nil)
		if err != nil {
			fmt.Println(string(mustJSON(map[string]any{"library_id": libID, "error": err.Error()})))
			continue
		}
		var statsDoc map[string]any
		if err := json.Unmarshal([]byte(stats.Encode()), &statsDoc); err != nil {
			fatal("stats encode: %v", err)
		}
		fmt.Println(string(mustJSON(map[string]any{"library_id": libID, "stats": statsDoc})))
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
