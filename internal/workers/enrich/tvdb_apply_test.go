package enrich

// TVDB 真查到回归钉：ApplyTmdbDetails 从 TMDB 详情 external_ids
// 取 tvdb_id，双写 tvdb_id 列与 external_ids JSON；缺失时不写空
// 覆盖已有值；manual_unbound 行不写。
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"testing"
	"time"
)

func tvdbDetails(tvdb, imdb string) map[string]any {
	ext := map[string]any{}
	if tvdb != "" {
		ext["tvdb_id"] = tvdb
	}
	if imdb != "" {
		ext["imdb_id"] = imdb
	}
	return map[string]any{
		"name":         "三体",
		"external_ids": ext,
	}
}

func TestApplyTmdbDetailsExtractsTvdbID(t *testing.T) {
	pool := residualPool(t)
	stub := newResidualStubTMDB(t)
	env := residualEnv(t, pool, stub)
	ctx := context.Background()

	it := NewItemFromRow(map[string]any{
		"id": int64(1), "item_type": "series", "name": "三体",
		"production_year": int64(2023),
		"tmdb_id":         "12345",
		"metadata_source": "tmdb",
		"premiere_date":   time.Date(2023, 1, 15, 0, 0, 0, 0, time.Local),
	})
	env.ApplyTmdbDetails(ctx, it, tvdbDetails("12345", "tt1234567"))
	if got := it.TvdbID(); got != "12345" {
		t.Errorf("TvdbID() = %q, want 12345", got)
	}
	if got := it.ExternalIDsMap()["tvdb"]; got != "12345" {
		t.Errorf("external_ids[tvdb] = %q, want 12345（双写）", got)
	}
	if got := it.ImdbID(); got != "tt1234567" {
		t.Errorf("ImdbID() = %q, want tt1234567（对照）", got)
	}
}

func TestApplyTmdbDetailsTvdbMissingKeepsExisting(t *testing.T) {
	pool := residualPool(t)
	stub := newResidualStubTMDB(t)
	env := residualEnv(t, pool, stub)
	ctx := context.Background()

	it := NewItemFromRow(map[string]any{
		"id": int64(1), "item_type": "series", "name": "三体",
		"production_year": int64(2023),
		"tmdb_id":         "12345",
		"metadata_source": "tmdb",
		"premiere_date":   time.Date(2023, 1, 15, 0, 0, 0, 0, time.Local),
	})
	it.SetTvdbID("999")
	it.MergeExternalID("tvdb", "999")
	// 详情里没有 tvdb_id：不写空覆盖已有值。
	env.ApplyTmdbDetails(ctx, it, tvdbDetails("", "tt1234567"))
	if got := it.TvdbID(); got != "999" {
		t.Errorf("TvdbID() = %q, want 999（缺失不覆盖）", got)
	}
	if got := it.ExternalIDsMap()["tvdb"]; got != "999" {
		t.Errorf("external_ids[tvdb] = %q, want 999（缺失不覆盖）", got)
	}
}

func TestApplyTmdbDetailsTvdbSkipsManualUnbound(t *testing.T) {
	pool := residualPool(t)
	stub := newResidualStubTMDB(t)
	env := residualEnv(t, pool, stub)
	ctx := context.Background()

	it := NewItemFromRow(map[string]any{
		"id": int64(1), "item_type": "series", "name": "三体",
		"production_year": int64(2023),
		"tmdb_id":         "12345",
		"metadata_source": "tmdb",
		"manual_unbound":  true,
		"premiere_date":   time.Date(2023, 1, 15, 0, 0, 0, 0, time.Local),
	})
	env.ApplyTmdbDetails(ctx, it, tvdbDetails("12345", "tt1234567"))
	if got := it.TvdbID(); got != "" {
		t.Errorf("manual_unbound 行 TvdbID() = %q, want 空", got)
	}
	if got := it.ExternalIDsMap()["tvdb"]; got != "" {
		t.Errorf("manual_unbound 行 external_ids[tvdb] = %q, want 空", got)
	}
}

func TestMergeExternalIDTvdbFillOnly(t *testing.T) {
	it := NewItemFromRow(map[string]any{
		"id": int64(1), "item_type": "series", "name": "三体",
		"tmdb_id": "12345",
	})
	if !it.MergeExternalID("tvdb", "12345") {
		t.Fatalf("MergeExternalID(tvdb, 12345) = false, want true")
	}
	if got := it.TvdbID(); got != "12345" {
		t.Errorf("TvdbID() = %q, want 12345", got)
	}
	if got := it.ExternalIDsMap()["tvdb"]; got != "12345" {
		t.Errorf("external_ids[tvdb] = %q, want 12345", got)
	}
	// 只填空：已有值不覆盖。
	if it.MergeExternalID("tvdb", "777") {
		t.Errorf("MergeExternalID(tvdb, 777) = true, want false（只填空）")
	}
	if got := it.TvdbID(); got != "12345" {
		t.Errorf("TvdbID() = %q, want 12345（只填空）", got)
	}
}
