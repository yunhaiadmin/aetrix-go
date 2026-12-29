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

	// 1) 手动重绘：写回样式/文字 + 新封面，指纹置 NULL。
	if err := s.persistManualCoverRender(ctx, 16, "library-covers/g16.aaaaaaaa.webp",
		"collage", str("手动标题"), str("手动副标")); err != nil {
		t.Fatalf("persistManualCoverRender: %v", err)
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
	if err := s.persistManualCoverRegenerate(ctx, 16, "library-covers/g16.bbbbbbbb.webp"); err != nil {
		t.Fatalf("persistManualCoverRegenerate: %v", err)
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
