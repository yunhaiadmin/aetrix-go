// Command proto 是定格清单第 5 步的独立协议面服务：把
// internal/proto 的 Emby 协议面暴露成 HTTP 接口。S1 落静态兼容
// 面、S2 落未迁只读面（规格 §2 A5），供第 0 步 parity 对拍工具
// 与 Python 侧 harness 打同一组用例；生产灰度接线（cedar 侧
// go_proto_* 拦截转发）在后续批次，本进程不自立鉴权（令牌校
// 验复用第 2 步 readapi 实现）。
//
// 路由：proto.Handler() 的全集（/emby 前缀与裸路径双注册），外加
// GET /api/health（骨架同款存活体）。S3 起本服务执行用户数据写
// SQL（收藏/已看/评分/片段等，仅 S3 切片内的端点）；S4 起执行会话
// 写 SQL（播放上报/进度/停止、会话列表与停播、登出吊销，仅 S4
// 切片内的端点）；其余仍只读，另一写动作是 TMDB 剧集组/详情的磁盘
// 缓存回写（与 Python episode_groups 本体同行为、同格式）。
//
// 配置：AETRIX_GO_ENV_FILE 指向 .env（可选）；进程环境变量优先；
// DATABASE_URL 必需（同一 PostgreSQL；S3 起执行 S3 切片内的写 SQL）；监听地址
// PROTO_GO_ADDR（默认 :18083，与 readapi 的 :18082 错开、内网）。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/httpserver"
	"github.com/yunhaiadmin/aetrix-go/internal/proto"
)

// envInt 解析正整数 env 值，非法/缺失回默认。
func envInt(raw string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v > 0 {
		return v
	}
	return def
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	log := slog.Default().With("service", "proto")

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
	poolCfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		log.Error("pg pool config", "error", err)
		os.Exit(1)
	}
	// 连接池口径与 readapi 同（规格 §20.3 的调参结论沿用）：上限
	// 32 与 Python 侧同量级、下限 4 保热、30 分钟最长存活、5 分
	// 钟空闲回收、30 秒健康检查。均可 env 覆盖。
	poolCfg.MaxConns = int32(envInt(cfg.Get("PROTO_POOL_MAX_CONNS", ""), 32))
	poolCfg.MinConns = int32(envInt(cfg.Get("PROTO_POOL_MIN_CONNS", ""), 4))
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.HealthCheckPeriod = 30 * time.Second
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		log.Error("pg pool", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	svc := proto.New(pool, cfg)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(httpserver.NewHealthResponse())
	})
	// 信号预存内部口（worker → proto）：令牌未配时处理器恒 404。
	mux.HandleFunc("POST /internal/prefetch", svc.PrefetchInternalHandler())
	mux.Handle("/", svc.Handler())

	addr := cfg.Get("PROTO_GO_ADDR", "")
	if addr == "" {
		addr = ":18083"
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		// 不设 WriteTimeout：与 readapi 对齐批 D 的裁定一致（流面
		// 在后续切片，写超时会误杀长响应）。
	}

	go func() {
		log.Info("proto listening", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("serve", "error", err)
			os.Exit(1)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Error("shutdown", "error", err)
	}
}
