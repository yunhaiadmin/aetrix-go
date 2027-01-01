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
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/dbtrace"
	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/httpserver"
	"github.com/yunhaiadmin/aetrix-go/internal/logging"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

func main() {
	log := logging.Setup("readapi")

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
	// 只读高频场景调参（规格 §20.3）：上限 32 与 Python 侧连接池
	// （生产 25）同量级、互不抢占同一 PostgreSQL；下限 4 保持热
	// 连接，削冷连接建立延迟；连接最长存活 30 分钟、空闲 5 分钟
	// 回收，防服务端重启/长闲置后坏连接滞留。均可 env 覆盖。
	poolCfg.MaxConns = int32(envx.IntPositive(cfg.Get("READAPI_POOL_MAX_CONNS", ""), 32))
	poolCfg.MinConns = int32(envx.IntPositive(cfg.Get("READAPI_POOL_MIN_CONNS", ""), 4))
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

	// 2026-12-09 日历数据落地 W5：未播出集占位行标记列幂等建回
	// （本列被 readapi 多处 SQL 引用，须在服务流量前存在；失败
	// 只记日志不挡启动，与 biz 侧 ensure 同口径）。
	ensureColumnDDL(log, pool, "emby_items", []string{"is_announced"},
		`ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS is_announced boolean NOT NULL DEFAULT false`,
		"readapi announced column ensure failed")

	// 2026-12-09 播出平台 PR-2：TMDB 播出网络列幂等建回
	// （/Studios 文本列回退与 facet 同步读本列，须在服务流量前
	// 存在；失败只记日志不挡启动，与 announced 列同口径）。
	ensureColumnDDL(log, pool, "emby_items", []string{"networks"},
		`ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS networks text`,
		"readapi networks column ensure failed")

	// 2026-12-09 播出平台 PR-3：厂牌 logo 列幂等建回
	// （/Studios 的 logo 映射读本列，须在服务流量前存在；
	// 失败只记日志不挡启动，与 networks 列同口径）。
	ensureColumnDDL(log, pool, "emby_items", []string{"studios_logos", "networks_logos"},
		`ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS studios_logos text, ADD COLUMN IF NOT EXISTS networks_logos text`,
		"readapi logos columns ensure failed")

	// 2026-12-11 TVDB 真查到：tvdb_id 列幂等建回
	// （items.go 的 AnyProviderIdEquals=Tvdb.<id> 生成 i.tvdb_id
	// 等值条件，须在服务流量前存在；失败只记日志不挡启动，
	// 与 networks 列同口径；索引由 biz 侧 ensure 建回）。
	ensureColumnDDL(log, pool, "emby_items", []string{"tvdb_id"},
		`ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS tvdb_id text`,
		"readapi tvdb_id column ensure failed")

	// 2027-01-01 多音字变体列幂等建回（itemCols 与搜索 ILIKE
	// 引用本列，须在服务流量前存在；索引与回填由 biz 侧
	// deferred DDL 建回/执行）。
	ensureColumnDDL(log, pool, "emby_items", []string{"pinyin_initials_variants"},
		`ALTER TABLE emby_items ADD COLUMN IF NOT EXISTS pinyin_initials_variants text`,
		"readapi pinyin variants column ensure failed")

	// 2026-12-12 杜比参数全链：流表杜比/色彩列幂等建回
	// （streamDTO 读这些列，须在服务流量前存在；失败只记日志
	// 不挡启动，与 tvdb_id 列同口径；DDL 与 probe 包
	// StreamMetaColumnsDDL 逐字一致，两处须同步）。
	ensureColumnDDL(log, pool, "emby_media_streams", []string{
		"codec_tag", "color_primaries", "color_space", "color_transfer",
		"dv_version_major", "dv_version_minor", "dv_profile", "dv_level",
		"dv_rpu_present", "dv_el_present", "dv_bl_present", "dv_bl_compat_id", "hdr10plus",
	},
		`ALTER TABLE emby_media_streams
	ADD COLUMN IF NOT EXISTS codec_tag text,
	ADD COLUMN IF NOT EXISTS color_primaries text,
	ADD COLUMN IF NOT EXISTS color_space text,
	ADD COLUMN IF NOT EXISTS color_transfer text,
	ADD COLUMN IF NOT EXISTS dv_version_major integer,
	ADD COLUMN IF NOT EXISTS dv_version_minor integer,
	ADD COLUMN IF NOT EXISTS dv_profile integer,
	ADD COLUMN IF NOT EXISTS dv_level integer,
	ADD COLUMN IF NOT EXISTS dv_rpu_present integer,
	ADD COLUMN IF NOT EXISTS dv_el_present integer,
	ADD COLUMN IF NOT EXISTS dv_bl_present integer,
	ADD COLUMN IF NOT EXISTS dv_bl_compat_id integer,
	ADD COLUMN IF NOT EXISTS hdr10plus boolean`,
		"readapi stream dolby columns ensure failed")

	svc := readapi.New(pool, cfg)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(httpserver.NewHealthResponse())
	})
	mux.Handle("/", svc.Handler())

	addr := cfg.Get("READAPI_GO_ADDR", ":18082")
	// readapi 只做 JSON/图片短响应（非流式）：读超时与空闲超时可收紧；
	// WriteTimeout 不设——图片变体等大响应体写出不应被掐断（审计 5a）。
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	log.Info("aetrix-go readapi listening", "addr", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("serve", "error", err)
		os.Exit(1)
	}
}

// ensureColumnDDL 启动期幂等建列：先查 pg_attribute 预检，列已存在
// 时跳过 ALTER TABLE（不取表锁、不触发启动慢查询），缺失才执行原
// 幂等 DDL；失败只记日志不挡启动（与既有 ensure 口径一致）。
func ensureColumnDDL(log *slog.Logger, pool *pgxpool.Pool, table string, cols []string, ddl, failLabel string) {
	ran, err := dbx.EnsureColumns(context.Background(), pool, table, cols, ddl)
	if err != nil {
		log.Warn(failLabel, "error", err)
		return
	}
	if ran {
		log.Info("readapi columns ensured", "table", table, "columns", cols)
	}
}
