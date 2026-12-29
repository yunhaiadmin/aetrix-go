package biz

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// GET /api/site/web-remux 的 env 接管路径（不触库）：WEB_REMUX_ENABLED
// 精确 "true" 才开；非法值按关兜底。
func TestSiteWebRemuxEnvOverride(t *testing.T) {
	s := &Server{log: slog.Default(), cfg: bizcfg.New(nil)}
	// 直接调公开只读 handler（不经全站中间件，避免 env 用例触库）；
	// 路由注册与中间件链路由下面的 DB 用例经 Handler 覆盖。
	get := func() bool {
		t.Helper()
		rec := httptest.NewRecorder()
		s.hSiteWebRemux(rec, httptest.NewRequest(http.MethodGet, "/api/site/web-remux", nil), nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("body not JSON: %v (%q)", err, rec.Body.String())
		}
		if len(body) != 1 {
			t.Fatalf("body keys = %v, want only enabled", body)
		}
		v, ok := body["enabled"].(bool)
		if !ok {
			t.Fatalf("enabled not bool: %v", body["enabled"])
		}
		return v
	}
	t.Setenv("WEB_REMUX_ENABLED", "true")
	if !get() {
		t.Fatal("env true must return enabled=true")
	}
	t.Setenv("WEB_REMUX_ENABLED", "banana")
	if get() {
		t.Fatal("invalid env value must fall back to enabled=false")
	}
	t.Setenv("WEB_REMUX_ENABLED", "false")
	if get() {
		t.Fatal("env false must return enabled=false")
	}
}

func webRemuxTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	// 其他包内真库用例可能已建过只有 key/value 的 system_configs；
	// 补齐 SaveConfig 需要的 description/updated_at 列（幂等）。
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS system_configs (key text PRIMARY KEY, value text, description text, updated_at timestamp)`,
		`ALTER TABLE system_configs ADD COLUMN IF NOT EXISTS description text`,
		`ALTER TABLE system_configs ADD COLUMN IF NOT EXISTS updated_at timestamp`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("ensure system_configs (%s): %v", q, err)
		}
	}
	clear := func() {
		_, _ = pool.Exec(ctx, `DELETE FROM system_configs WHERE key = 'web_remux_enabled'`)
	}
	clear()
	t.Cleanup(clear)
	return pool
}

// GET /api/site/web-remux 的 DB 路径：缺省/空行/非法值都兜底 false，
// schema SaveConfig(true) 后返回 true，改回 false 后立刻返回 false。
func TestSiteWebRemuxDBFlag(t *testing.T) {
	pool := webRemuxTestPool(t)
	t.Setenv("WEB_REMUX_ENABLED", "")
	ctx := context.Background()
	s := &Server{pool: pool, cfg: bizcfg.New(pool), log: slog.Default()}
	h := s.Handler()
	get := func() bool {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/site/web-remux", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("body not JSON: %v (%q)", err, rec.Body.String())
		}
		v, ok := body["enabled"].(bool)
		if !ok || len(body) != 1 {
			t.Fatalf("body = %v, want exactly {\"enabled\": bool}", body)
		}
		return v
	}
	// 默认：无行 → false。
	if get() {
		t.Fatal("default without row must be false")
	}
	// 无效值兜底 false。
	if _, err := pool.Exec(ctx,
		`INSERT INTO system_configs (key, value) VALUES ('web_remux_enabled', 'banana')
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`); err != nil {
		t.Fatalf("seed invalid: %v", err)
	}
	if get() {
		t.Fatal("invalid value must fall back to false")
	}
	// 经 schema SaveConfig 写入 true → 公开端点返回 true。
	if _, err := s.cfg.SaveConfig(ctx, pool, "web_remux",
		[]bizcfg.KeyValue{{Key: "web_remux_enabled", Value: true}}, nil); err != nil {
		t.Fatalf("SaveConfig(true): %v", err)
	}
	if !get() {
		t.Fatal("after SaveConfig(true) endpoint must return true")
	}
	// 改回 false → 立刻 false（可一键关闭回滚）。
	if _, err := s.cfg.SaveConfig(ctx, pool, "web_remux",
		[]bizcfg.KeyValue{{Key: "web_remux_enabled", Value: false}}, nil); err != nil {
		t.Fatalf("SaveConfig(false): %v", err)
	}
	if get() {
		t.Fatal("after SaveConfig(false) endpoint must return false")
	}
}
