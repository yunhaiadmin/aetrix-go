package subtitlescan

// MB-08 / MB-09 回归（深挖报告 go-port-missed-behaviors-20261202）：
//   - MB-08：本工人插入 emby_media_streams 漏写 is_forced。Python
//     scanner 建外挂字幕行不设该列、ORM 默认 False；Go 漏写为
//     NULL。补显式 false。
//   - MB-09：display_title / title / external_path 写前未截断。
//     Python 建行后走 sanitize_stream_strings 按列宽截断
//     （display_title/title=500、external_path=1024）；Go 走全仓
//     唯一口径 probe.SanitizeStreamText。created_at 一并补
//     Python ORM 默认 now（enrich 字幕写路径已显式写）。
//
// 真库自证：MB_TEST_DATABASE_URL 未设时跳过（CI 无库环境）。
// 本地：便携 PG 建最小表后运行。

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestMB08MB09ExternalSubtitleInsertShape(t *testing.T) {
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
		DROP TABLE IF EXISTS emby_media_streams;
		DROP TABLE IF EXISTS emby_items;
		CREATE TABLE emby_items (id bigint PRIMARY KEY, subtitle_languages text);
		CREATE TABLE emby_media_streams (
			id bigserial PRIMARY KEY, item_id bigint, stream_index int,
			stream_type varchar(10), codec varchar(30), language varchar(20),
			display_title varchar(500), title varchar(500),
			is_default boolean, is_forced boolean, is_external boolean,
			external_path varchar(1024), created_at timestamp);
		INSERT INTO emby_items (id) VALUES (1);`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	longName := strings.Repeat("a", 600) + ".srt"
	longPath := "/mnt/" + strings.Repeat("d", 1100) + "/" + longName
	store := NewPgStore(pool)
	n, err := store.UpdateExternalSubtitles(ctx, ItemRow{ID: 1},
		[]MatchedSubtitle{{Language: "chi", Path: longPath}})
	if err != nil {
		t.Fatalf("UpdateExternalSubtitles: %v", err)
	}
	if n != 1 {
		t.Fatalf("count = %d, want 1", n)
	}
	var (
		isForced     *bool
		displayTitle string
		extPath      string
		createdAt    any
	)
	err = pool.QueryRow(ctx, `
		SELECT is_forced, display_title, external_path, created_at
		FROM emby_media_streams WHERE item_id = 1`).Scan(
		&isForced, &displayTitle, &extPath, &createdAt)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if isForced == nil || *isForced {
		t.Fatalf("is_forced 应为 false 非 NULL（MB-08），实得 %v", isForced)
	}
	if n := len([]rune(displayTitle)); n != 500 {
		t.Fatalf("display_title 截断后 %d runes, want 500（MB-09）", n)
	}
	if n := len([]rune(extPath)); n != 1024 {
		t.Fatalf("external_path 截断后 %d runes, want 1024（MB-09）", n)
	}
	if createdAt == nil {
		t.Fatalf("created_at 应非 NULL（Python ORM 默认 now）")
	}
}
