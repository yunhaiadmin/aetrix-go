package enrich

import (
	"strings"
	"testing"
	"time"
)

// 播出平台治本（2026-12-07）enrich 写入侧回归：
//   - 病根：TMDB production_companies 从不落 studios 列，全站
//     仅 NFO 来源的百余条有值，/Studios 的成员池薄到客户端
//     自拼胶片条大半是灰格。
//   - 本组钉住：详情带公司 → 只填空落字（裸逗号拼接，与 NFO
//     写入及存量文本逐字同口径）；已有值绝不覆盖；无公司
//     不写空；详情落库门把 studios 缺失算作需要落库（否则
//     海报+imdb 齐全的存量条目详情永不落库、回捞白跑）。

func studiosDetails() map[string]any {
	return map[string]any{"production_companies": []any{
		map[string]any{"id": float64(4), "name": "Paramount"},
		map[string]any{"id": float64(140793), "name": "StudioCanal"},
	}}
}

func TestFillStudiosFillsEmpty(t *testing.T) {
	it := NewItemFromRow(map[string]any{"id": int64(1), "studios": nil})
	if !FillStudios(it, studiosDetails()) {
		t.Fatal("FillStudios 应写入并返回 true")
	}
	// 裸逗号拼接：与生产存量样本（Brooksfilms,Paramount,StudioCanal）同形态。
	if got := it.Str("studios"); got != "Paramount,StudioCanal" {
		t.Fatalf("studios = %q, want %q", got, "Paramount,StudioCanal")
	}
}

func TestFillStudiosNeverOverwrites(t *testing.T) {
	it := NewItemFromRow(map[string]any{
		"id": int64(2), "studios": "Brooksfilms,Paramount,StudioCanal",
	})
	if FillStudios(it, studiosDetails()) {
		t.Fatal("已有 studios 时不许写入")
	}
	if got := it.Str("studios"); got != "Brooksfilms,Paramount,StudioCanal" {
		t.Fatalf("studios 被改写 = %q", got)
	}
}

func TestFillStudiosNoCompaniesNoWrite(t *testing.T) {
	cases := []struct {
		name string
		data map[string]any
	}{
		{"nil详情", nil},
		{"无companies键", map[string]any{}},
		{"空companies", map[string]any{"production_companies": []any{}}},
		{"公司名全空", map[string]any{"production_companies": []any{
			map[string]any{"id": float64(1), "name": "  "},
		}}},
	}
	for _, tc := range cases {
		it := NewItemFromRow(map[string]any{"id": int64(3), "studios": nil})
		if FillStudios(it, tc.data) {
			t.Errorf("%s：不应写入", tc.name)
		}
		if got := it.Str("studios"); got != "" {
			t.Errorf("%s：studios = %q, want 空（不写空串占位）", tc.name, got)
		}
	}
}

func TestFillStudiosLengthCapKeepsWholeNames(t *testing.T) {
	long := strings.Repeat("长", 100) // 单名 300 字节
	data := map[string]any{"production_companies": []any{
		map[string]any{"name": long},
		map[string]any{"name": strings.Repeat("宽", 100)},
		map[string]any{"name": strings.Repeat("高", 100)},
	}}
	it := NewItemFromRow(map[string]any{"id": int64(4), "studios": nil})
	if !FillStudios(it, data) {
		t.Fatal("应写入")
	}
	got := it.Str("studios")
	if len(got) > 500 {
		t.Fatalf("studios 长 %d 超 500 上限", len(got))
	}
	// 只许在整名边界截断：结果必须是第一个完整名本身，
	// 不许出现半截名（studios 是 facet 来源，半截即假工作室）。
	if got != long {
		t.Fatalf("studios = %q…，want 恰为第一个完整公司名", got[:30])
	}
}

func TestDetailsNeededForStudiosGate(t *testing.T) {
	complete := map[string]any{
		"id": int64(5), "imdb_id": "tt1234567", "studios": "Paramount",
		// 2026-12-09 日历数据落地 W1：premiere_date 缺失也算需要
		// 落详情，故“齐全”须含 premiere_date，否则本例按新门应触发。
		"premiere_date": time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local),
	}
	it := NewItemFromRow(complete)
	if detailsNeededFor(it, false, true) {
		t.Error("海报/imdb/studios/播出日期齐全且无修复请求时不应再落详情")
	}
	noStudios := NewItemFromRow(map[string]any{
		"id": int64(6), "imdb_id": "tt1234567", "studios": nil,
	})
	if !detailsNeededFor(noStudios, false, true) {
		t.Error("studios 缺失必须算需要落详情（存量回捞靠此门写入）")
	}
	// 只缺 premiere_date 也必须触发（W1：否则回捞入队也白跑）。
	noPremiere := NewItemFromRow(map[string]any{
		"id": int64(7), "imdb_id": "tt1234567", "studios": "Paramount",
	})
	if !detailsNeededFor(noPremiere, false, true) {
		t.Error("premiere_date 缺失必须算需要落详情（存量回捞靠此门写入）")
	}
	if !detailsNeededFor(it, true, true) {
		t.Error("修复请求应需要落详情")
	}
	if !detailsNeededFor(it, false, false) {
		t.Error("缺海报应需要落详情")
	}
}

func TestFillCandidatesStudios(t *testing.T) {
	f := &Fetched{TMDBDetails: studiosDetails()}
	out := fillCandidates(f)
	if got, _ := out["studios"].(string); got != "Paramount,StudioCanal" {
		t.Fatalf("fillCandidates[studios] = %q, want %q", got, "Paramount,StudioCanal")
	}
	// 无详情/无公司时不产候选，ApplyFill 不会误写。
	if _, ok := fillCandidates(&Fetched{})["studios"]; ok {
		t.Error("无详情时不应产 studios 候选")
	}
	// fillStillMissing 对 studios 走文本空判（ApplyFill 的只填空守卫）。
	empty := NewItemFromRow(map[string]any{"id": int64(7), "studios": nil})
	filled := NewItemFromRow(map[string]any{"id": int64(8), "studios": "Paramount"})
	if !fillStillMissing(empty, "studios") || fillStillMissing(filled, "studios") {
		t.Error("fillStillMissing(studios) 空判口径错误")
	}
}
