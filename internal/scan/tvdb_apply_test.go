package scan

// TVDB 真查到回归钉：扫描路径 ApplyDetails 从 TMDB 详情
// external_ids 取 tvdb_id，写 TvdbID 列（与 imdb 同口径：
// 非空且非 manual_unbound 时写）并只填空合并进 external_ids JSON。

import (
	"encoding/json"
	"testing"
)

func tvdbScanItem() *Item {
	return &Item{
		TmdbID:         strPtr("12345"),
		MetadataSource: strPtr("tmdb"),
	}
}

func tvdbScanData(tvdb, imdb string) map[string]any {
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

func TestScanApplyDetailsExtractsTvdbID(t *testing.T) {
	item := tvdbScanItem()
	ApplyDetails(item, tvdbScanData("12345", "tt1234567"), true)
	if got := strOr(item.TvdbID); got != "12345" {
		t.Errorf("TvdbID = %q, want 12345", got)
	}
	if got := strOr(item.ImdbID); got != "tt1234567" {
		t.Errorf("ImdbID = %q, want tt1234567（对照）", got)
	}
	// 双写 JSON：external_ids 含 tvdb 键。
	var ids map[string]any
	if err := json.Unmarshal([]byte(strOr(item.ExternalIDs)), &ids); err != nil {
		t.Fatalf("external_ids 不是合法 JSON：%v（%q）", err, strOr(item.ExternalIDs))
	}
	if ids["tvdb"] != "12345" {
		t.Errorf("external_ids[tvdb] = %v, want 12345（双写）", ids["tvdb"])
	}
}

func TestScanApplyDetailsTvdbMissingKeepsExisting(t *testing.T) {
	item := tvdbScanItem()
	item.TvdbID = strPtr("999")
	item.ExternalIDs = strPtr(`{"tvdb": "999"}`)
	// 详情里没有 tvdb_id：列与 JSON 都不写空覆盖已有值。
	ApplyDetails(item, tvdbScanData("", "tt1234567"), true)
	if got := strOr(item.TvdbID); got != "999" {
		t.Errorf("TvdbID = %q, want 999（缺失不覆盖）", got)
	}
	var ids map[string]any
	if err := json.Unmarshal([]byte(strOr(item.ExternalIDs)), &ids); err != nil {
		t.Fatalf("external_ids 不是合法 JSON：%v", err)
	}
	if ids["tvdb"] != "999" {
		t.Errorf("external_ids[tvdb] = %v, want 999（缺失不覆盖）", ids["tvdb"])
	}
}

func TestScanApplyDetailsTvdbSkipsManualUnbound(t *testing.T) {
	item := tvdbScanItem()
	item.ManualUnbound = boolPtrV(true)
	ApplyDetails(item, tvdbScanData("12345", "tt1234567"), true)
	if got := strOr(item.TvdbID); got != "" {
		t.Errorf("manual_unbound 行 TvdbID = %q, want 空", got)
	}
}

func TestScanApplyDetailsTvdbJSONFillOnly(t *testing.T) {
	item := tvdbScanItem()
	item.ExternalIDs = strPtr(`{"tvdb": "999"}`)
	// 列随 imdb 口径覆盖；JSON 只填空，已有 tvdb 键不覆盖。
	ApplyDetails(item, tvdbScanData("12345", ""), true)
	if got := strOr(item.TvdbID); got != "12345" {
		t.Errorf("TvdbID = %q, want 12345（列随 imdb 覆盖）", got)
	}
	var ids map[string]any
	if err := json.Unmarshal([]byte(strOr(item.ExternalIDs)), &ids); err != nil {
		t.Fatalf("external_ids 不是合法 JSON：%v", err)
	}
	if ids["tvdb"] != "999" {
		t.Errorf("external_ids[tvdb] = %v, want 999（JSON 只填空）", ids["tvdb"])
	}
}
