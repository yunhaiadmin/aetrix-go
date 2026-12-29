// Command proto 是定格清单第 5 步的独立协议面服务：把
// internal/proto 的 Emby 协议面暴露成 HTTP 接口。S1 落静态兼容
// 面、S2 落未迁只读面（规格 §2 A5），供第 0 步 parity 对拍工具
// 与 Python 侧 harness 打同一组用例；生产灰度接线（cedar 侧
// go_proto_* 拦截转发）在后续批次，本进程不自立鉴权（令牌校
// 验复用第 2 步 readapi 实现）。
//
// 路由：proto.Handler() 的全集（/emby 前缀与裸路径双注册），外加
// GET /api/health（骨架同款存活体）、GET /__stats（进程内嵌 relay
// 热缓存统计快照，运维只读；与 cmd/relay 的 /__stats 同口径，公网
// nginx 不转发本路径）。S3 起本服务执行用户数据写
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
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/dbtrace"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/httpserver"
	"github.com/yunhaiadmin/aetrix-go/internal/logging"
	"github.com/yunhaiadmin/aetrix-go/internal/proto"
)

func main() {
	log := logging.Setup("proto")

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
	poolCfg.MaxConns = int32(envx.IntPositive(cfg.Get("PROTO_POOL_MAX_CONNS", ""), 32))
	poolCfg.MinConns = int32(envx.IntPositive(cfg.Get("PROTO_POOL_MIN_CONNS", ""), 4))
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	poolCfg.HealthCheckPeriod = 30 * time.Second
	poolCfg.ConnConfig.Tracer = dbtrace.FromEnv(log)
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		log.Error("pg pool", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	svc := proto.New(pool, cfg)
	// facet 名单/封面/logo 启动预热（后台串行，不阻断监听）：
	// /Studios 恒返全量且端点稀有，无预热时部署后首调同步
	// 冷重建实测 2.9 秒（2026-12-17 晚高峰尖峰）。
	go svc.PrewarmFacets(context.Background())
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(httpserver.NewHealthResponse())
	})
	// 信号预存内部口（worker → proto）：令牌未配时处理器恒 404。
	mux.HandleFunc("POST /internal/prefetch", svc.PrefetchInternalHandler())
	// 进程内嵌 relay 热缓存统计（只读运维口）：生产 /emby 取流全走
	// 这里的内嵌 relay，独立 relay 进程没流量导致其 /__stats 恒 0。
	// 外层 mux 不被公网 nginx 转发（nginx 只路由 /api/ 与协议段），
	// 与 /internal/prefetch、cmd/relay 的 /__stats 同一暴露口径。
	mux.HandleFunc("GET /__stats", svc.RelayStatsHandler())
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
		// WriteTimeout 90 秒（批 1 观测先行，推翻此前批 D「不设」
		// 的裁定）：Cloudflare 约 100 秒切断无字节停滞的响应，
		// 90 秒让我们先于 CF 失败、拿到可归因的服务端侧信号
		// （在途慢请求日志 10 秒即报，见 httpx.RequestTiming），
		// 而不是等 CF 524。
		//
		// 取舍（已实测，见 PR 描述）：Go 的 WriteTimeout 是绝对
		// 截止——handler 每 200ms 写一个 chunk 的 3 秒响应，
		// WriteTimeout=1s 时 1.0 秒即被切断，周期性 Flush 不重
		// 置它；与 CF「只切无字节停滞」不等同。proto 的 relay
		// 流面（serveMountRelayProc/serveDriveRelayProc、音频
		// 转码分片）与 API 共用本 server：单个 range 传输超过
		// 90 秒会被切断，客户端须重发该 range（Emby 播放器按
		// range 重试可续播）。若后续观测到流面误杀率上升，应把
		// 流面拆到独立 server/端口再调，不要只调大本值。
		WriteTimeout: 90 * time.Second,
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
