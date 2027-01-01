package biz

// M2 回归（真 PG，MB_TEST_DATABASE_URL 门控，未设自动 skip）：
// #518 引入 emby_libraries.cover_hero_fingerprint 后，管理端手动
// 重绘（hCoverRender / persistManualCoverRender）与重新生成
// （hCoverRegenerate / persistManualCoverRegenerate）落库时必须把
// 该指纹列置 NULL，否则轮换下一轮会按旧指纹误判跳过。

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func coverFpTestPool(t *testing.T) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_libraries;
		CREATE TABLE emby_libraries (
			id bigint PRIMARY KEY, guid text, name text,
			cover_path text, cover_source text, cover_template text,
			cover_title text, cover_subtitle text,
			cover_hero_fingerprint text, updated_at timestamp);`); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

func TestManualCoverWritesClearHeroFingerprint(t *testing.T) {
	ctx := context.Background()
	pool := coverFpTestPool(t)
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_libraries
			(id, guid, name, cover_path, cover_source, cover_template,
			 cover_title, cover_subtitle, cover_hero_fingerprint, updated_at)
		VALUES (16, 'g16', '热门剧集', 'library-covers/g16.old.webp', 'generated',
			'poster', '旧标题', '旧副标', 'stale-fingerprint', '2026-01-01 00:00:00')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s := &Server{pool: pool}
	str := func(v string) *string { return &v }

	// 1) 手动重绘：写回样式/文字 + 新封面，指纹置 NULL（期望旧值
	// = 渲染前读到的 g16.old.webp）。
	saved, err := s.persistManualCoverRender(ctx, 16, "library-covers/g16.aaaaaaaa.webp",
		"collage", str("手动标题"), str("手动副标"), str("library-covers/g16.old.webp"))
	if err != nil || !saved {
		t.Fatalf("persistManualCoverRender: saved=%v err=%v", saved, err)
	}
	var coverPath, coverSource, coverTemplate, coverTitle, coverSub, fp string
	var fpNull bool
	if err := pool.QueryRow(ctx, `
		SELECT cover_path, cover_source, cover_template, cover_title,
		       cover_subtitle, COALESCE(cover_hero_fingerprint, ''), cover_hero_fingerprint IS NULL
		FROM emby_libraries WHERE id=16`).Scan(
		&coverPath, &coverSource, &coverTemplate, &coverTitle, &coverSub, &fp, &fpNull); err != nil {
		t.Fatalf("query after render: %v", err)
	}
	if !fpNull || fp != "" {
		t.Fatalf("cover_hero_fingerprint after manual render = %q (is null=%v), want NULL", fp, fpNull)
	}
	if coverPath != "library-covers/g16.aaaaaaaa.webp" || coverSource != "generated" {
		t.Fatalf("cover_path/source = %q/%q", coverPath, coverSource)
	}
	if coverTemplate != "collage" || coverTitle != "手动标题" || coverSub != "手动副标" {
		t.Fatalf("template/title/sub = %q/%q/%q", coverTemplate, coverTitle, coverSub)
	}

	// 2) 重新生成：再次预置旧指纹，落库仍必须清空（且保持既有样式/文字）。
	if _, err := pool.Exec(ctx, `UPDATE emby_libraries SET cover_hero_fingerprint='stale-fingerprint-2' WHERE id=16`); err != nil {
		t.Fatalf("seed fingerprint #2: %v", err)
	}
	saved, err = s.persistManualCoverRegenerate(ctx, 16, "library-covers/g16.bbbbbbbb.webp",
		str("library-covers/g16.aaaaaaaa.webp"))
	if err != nil || !saved {
		t.Fatalf("persistManualCoverRegenerate: saved=%v err=%v", saved, err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT cover_path, cover_source, cover_template, cover_title,
		       cover_subtitle, COALESCE(cover_hero_fingerprint, ''), cover_hero_fingerprint IS NULL
		FROM emby_libraries WHERE id=16`).Scan(
		&coverPath, &coverSource, &coverTemplate, &coverTitle, &coverSub, &fp, &fpNull); err != nil {
		t.Fatalf("query after regenerate: %v", err)
	}
	if !fpNull || fp != "" {
		t.Fatalf("cover_hero_fingerprint after regenerate = %q (is null=%v), want NULL", fp, fpNull)
	}
	if coverPath != "library-covers/g16.bbbbbbbb.webp" || coverSource != "generated" {
		t.Fatalf("cover_path/source = %q/%q", coverPath, coverSource)
	}
	if coverTemplate != "collage" || coverTitle != "手动标题" || coverSub != "手动副标" {
		t.Fatalf("regenerate must keep existing template/title/sub, got %q/%q/%q",
			coverTemplate, coverTitle, coverSub)
	}
}

// 渲染窗口竞态回归（真 PG）：期望旧值已不是现值时 persist 必须
// 0 行不写——窗口内刚生效的封面（手传/轮换）不被覆盖。render 与
// regenerate 两条落库语句同口径。
func TestManualCoverPersistStaleExpectedOld(t *testing.T) {
	ctx := context.Background()
	pool := coverFpTestPool(t)
	if _, err := pool.Exec(ctx, `
		INSERT INTO emby_libraries
			(id, guid, name, cover_path, cover_source, cover_template,
			 cover_title, cover_subtitle, cover_hero_fingerprint, updated_at)
		VALUES (17, 'g17', '竞态库', 'library-covers/g17.webp', 'upload', 'collage',
			'标题', '副标', 'fp', '2026-01-01 00:00:00')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s := &Server{pool: pool}
	str := func(v string) *string { return &v }
	stale := str("library-covers/g17.old.webp")

	saved, err := s.persistManualCoverRender(ctx, 17, "library-covers/g17.aaaaaaaa.webp",
		"collage", str("新标题"), nil, stale)
	if err != nil || saved {
		t.Fatalf("persistManualCoverRender stale: saved=%v err=%v, want saved=false", saved, err)
	}
	saved, err = s.persistManualCoverRegenerate(ctx, 17, "library-covers/g17.bbbbbbbb.webp", stale)
	if err != nil || saved {
		t.Fatalf("persistManualCoverRegenerate stale: saved=%v err=%v, want saved=false", saved, err)
	}
	var coverPath, coverSource, coverTitle string
	if err := pool.QueryRow(ctx, `
		SELECT cover_path, cover_source, cover_title
		FROM emby_libraries WHERE id=17`).Scan(&coverPath, &coverSource, &coverTitle); err != nil {
		t.Fatalf("query: %v", err)
	}
	if coverPath != "library-covers/g17.webp" || coverSource != "upload" || coverTitle != "标题" {
		t.Fatalf("window cover clobbered: path=%q source=%q title=%q", coverPath, coverSource, coverTitle)
	}
}

// 生成互斥回归：render 与 regenerate 共用 claimCoverRun——同一库
// 第二次占位必须失败，释放后可再占，不同库互不影响。
func TestClaimCoverRunSharedMutex(t *testing.T) {
	release, ok := claimCoverRun(424242)
	if !ok {
		t.Fatal("first claim should succeed")
	}
	if _, ok := claimCoverRun(424242); ok {
		t.Fatal("second claim for same library must fail while held")
	}
	other, ok := claimCoverRun(424243)
	if !ok {
		t.Fatal("different library claim should succeed")
	}
	other()
	release()
	again, ok := claimCoverRun(424242)
	if !ok {
		t.Fatal("claim after release should succeed")
	}
	again()
}
