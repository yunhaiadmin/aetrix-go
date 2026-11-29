// Command dbcheck 是 PostgreSQL 连通自检（第 0 步）：
// 用与 Python 侧相同的 DATABASE_URL 连接同一个库，只读查一行即退。
// 全程只读事务，不写库、不动表结构。
//
// 用法：
//
//	AETRIX_GO_ENV_FILE=/path/to/.env go run ./cmd/dbcheck
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

func main() {
	cfg, err := config.Load(os.Getenv("AETRIX_GO_ENV_FILE"))
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	dsn := cfg.DatabaseURL()
	if dsn == "" {
		log.Fatal("DATABASE_URL is empty: set it in .env or the environment")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		log.Fatalf("connect: %v", err)
	}
	defer conn.Close(ctx)
	if err := conn.Ping(ctx); err != nil {
		log.Fatalf("ping: %v", err)
	}

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		log.Fatalf("begin read-only tx: %v", err)
	}
	defer tx.Rollback(ctx)

	var dbName string
	var publicTables int
	err = tx.QueryRow(ctx,
		`SELECT current_database(),
		        (SELECT count(*) FROM information_schema.tables WHERE table_schema = $1)`, "public",
	).Scan(&dbName, &publicTables)
	if err != nil {
		log.Fatalf("probe query: %v", err)
	}
	fmt.Printf("dbcheck ok: database=%s public_tables=%d pool_size_config=%d (read-only, nothing written)\n",
		dbName, publicTables, cfg.DBPoolSize())
}
