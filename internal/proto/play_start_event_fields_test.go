package proto

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// TestPlayStartEventCarriesUserAndTotal 是起播事件两列缺口的回归：
// emby_play_start_events 的 resolve 事件必须带已认证用户的 user_id
// 与 total_ms（与 resolve_ms 同一计时起点、且 >= resolve_ms）。
// 基线红：写入点从不给这两列赋值，恒 NULL。
// MB_TEST_DATABASE_URL 门控（草稿 PG），未设跳过。
func TestPlayStartEventCarriesUserAndTotal(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_play_start_events;
		CREATE TABLE emby_play_start_events (
			id bigserial PRIMARY KEY,
			created_at timestamptz NOT NULL DEFAULT now(),
			user_id bigint, item_id bigint, provider text,
			mount_id bigint, method text, variant text,
			result text, error_kind text,
			resolve_ms int, total_ms int)`)
	if err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	srv := New(pool, cfg)

	// 本地文件条目：resolve 走 local 分支成功，事件 result=ok。
	clip := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(clip, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	it := &readapi.Item{ID: 4242, FilePath: &clip}
	uid := int64(777)
	if _, ge := srv.playTargetFor(ctx, &uid, it, ""); ge != nil {
		t.Fatalf("playTargetFor: %v", ge)
	}

	// flusher 1 秒节拍批量落库：轮询等行出现。
	var userID *int64
	var totalMs, resolveMs *int
	var result string
	deadline := time.Now().Add(15 * time.Second)
	for {
		err = pool.QueryRow(ctx, `
			SELECT user_id, total_ms, resolve_ms, result
			FROM emby_play_start_events ORDER BY id DESC LIMIT 1`).
			Scan(&userID, &totalMs, &resolveMs, &result)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no play_start row flushed: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if result != "ok" {
		t.Errorf("result = %q, want ok", result)
	}
	if userID == nil {
		t.Error("user_id is NULL, want the authenticated user id")
	} else if *userID != 777 {
		t.Errorf("user_id = %d, want 777", *userID)
	}
	if totalMs == nil {
		t.Error("total_ms is NULL, want resolve-span total")
	} else if resolveMs != nil && *totalMs < *resolveMs {
		t.Errorf("total_ms = %d < resolve_ms = %d", *totalMs, *resolveMs)
	}
	if resolveMs == nil {
		t.Error("resolve_ms is NULL (baseline sanity)")
	}
}
