// Command readapi 是定格清单第 2 步的独立只读服务（实现验证用，
// 部署灰度是后半段的事）：把 internal/readapi 的只读高频面暴露成
// HTTP 接口，供第 0 步 parity 对拍工具与 Python 侧 harness 打同一
// 组用例。
//
// 路由：readapi.Handler() 的全集（/emby 前缀与裸路径双注册），外加
// GET /api/health（骨架同款存活体）。本服务只读：不执行任何写 SQL。
//
// 配置：AETRIX_GO_ENV_FILE 指向 .env（可选）；进程环境变量优先；
// DATABASE_URL 必需（同一 PostgreSQL，只读使用）；监听地址
// READAPI_GO_ADDR（默认 :18082，与 relay 的 :18081 错开）。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/httpserver"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

func main() {
	cfg, err := config.Load(os.Getenv("AETRIX_GO_ENV_FILE"))
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	dbURL := cfg.DatabaseURL()
	if dbURL == "" {
		log.Fatalf("DATABASE_URL is required")
	}
	pool, err := pgxpool.New(context.Background(), dbURL)
	if err != nil {
		log.Fatalf("pg pool: %v", err)
	}
	defer pool.Close()

	svc := readapi.New(pool, cfg)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(httpserver.NewHealthResponse())
	})
	mux.Handle("/", svc.Handler())

	addr := cfg.Get("READAPI_GO_ADDR", ":18082")
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	log.Printf("aetrix-go readapi listening on %s", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("serve: %v", err)
	}
}
