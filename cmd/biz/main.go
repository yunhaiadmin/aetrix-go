// Command biz 是定格清单第 6 步的业务面服务（S1 起）：插件宿主
// 框架、常驻分发路由与插件管理端，后续 S2–S7 的业务面路由都挂
// 在 internal/biz 的同一框架上。
//
// 启动装配对齐 Python main.py：host.bootstrap(start_tasks 按角色)
// ——API 角色不起调度任务（BIZ_START_TASKS=1 时本进程兼跑调度器，
// 对齐 worker 角色），装配失败只记日志不拦启动。
//
// 配置：AETRIX_GO_ENV_FILE 指向 .env（可选）；DATABASE_URL 必需；
// SECRET_KEY 必需（门户 JWT，与 Python 同值）；监听 BIZ_GO_ADDR
// （默认 :18084，与 proto 的 :18083 错开、内网）。
package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/biz"
	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/dbtrace"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/logging"
)

func main() {
	log := logging.Setup("biz")

	cfg, err := config.Load(os.Getenv("AETRIX_GO_ENV_FILE"))
	if err != nil {
		log.Error("load config", "error", err)
		os.Exit(1)
	}
	dbURL := cfg.DatabaseURL()
	if dbURL == "" {
		log.Error("DATABASE_URL is required")
		os.Exit(1)
	}
	secret := cfg.Get("SECRET_KEY", "")
	if secret == "" {
		log.Error("SECRET_KEY is required")
		os.Exit(1)
	}
	poolCfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		log.Error("pg pool config", "error", err)
		os.Exit(1)
	}
	poolCfg.MaxConns = int32(envx.IntPositive(cfg.Get("BIZ_POOL_MAX_CONNS", ""), 32))
	poolCfg.MinConns = int32(envx.IntPositive(cfg.Get("BIZ_POOL_MIN_CONNS", ""), 4))
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.HealthCheckPeriod = 30 * time.Second
	dbTracer := dbtrace.FromEnv(log)
	poolCfg.ConnConfig.Tracer = dbTracer
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		log.Error("pg pool", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	svc := biz.New(pool, log, secret)
	svc.SetDBTracer(dbTracer)
	svc.SetEnvConfig(cfg)
	// 同步段只剩请求 SQL 直接依赖的列/表 ensure（目录预检，毫秒级）；
	// CONCURRENTLY 索引/触发器 ensure 已排入后台，等 MarkListening 后
	// 才执行，不再挡 listen（2026-12-30 step179 死锁后 biz 启动曾拖慢 34 秒）。
	svc.Bootstrap(context.Background(), cfg.Get("BIZ_START_TASKS", "") == "1")

	addr := cfg.Get("BIZ_GO_ADDR", "")
	if addr == "" {
		addr = ":18084"
	}
	// 先绑定再起 Serve；MarkListening 在 Serve 已就位后放行后台 DDL。
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Error("listen", "error", err)
		os.Exit(1)
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           svc.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Info("biz listening", "addr", addr)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("serve", "error", err)
			os.Exit(1)
		}
	}()
	svc.MarkListening()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	svc.Shutdown()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Error("shutdown", "error", err)
	}
}
