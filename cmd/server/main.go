// Command server 是 Go 骨架的最小可运行服务（第 0 步）。
//
// 用法：
//
//	AETRIX_GO_ENV_FILE=/path/to/.env GO_SERVER_ADDR=:8080 go run ./cmd/server
//
// 只提供 GET /api/health，形状与现行 Python 服务对齐，供对拍工具与
// 后续步骤在此之上逐块长出真实路由。
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/httpserver"
)

func main() {
	cfg, err := config.Load(os.Getenv("AETRIX_GO_ENV_FILE"))
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	addr := cfg.Get("GO_SERVER_ADDR", ":8080")
	srv := &http.Server{
		Addr:              addr,
		Handler:           httpserver.NewMux(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("aetrix-go skeleton listening on %s (health: GET /api/health)", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("serve: %v", err)
	}
}
