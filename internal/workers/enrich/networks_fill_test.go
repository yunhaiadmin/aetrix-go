package enrich

// 播出平台 PR-2（2026-12-09）networks 入库回归：
//   - TMDB networks（播出网络）只填空落 networks 列（裸逗号拼接，
//     与 studios 同口径）；已有值绝不覆盖；无网络不写空；电影
//     详情天生无 networks 字段，空是正常态、绝不能算缺失（否则
//     每部电影每轮都取详情烧配额）。
//   - 取数决策（wantDetailsForNFO）与落库门（detailsNeededFor）
//     只对剧认 networks 缺失；两段式补资料段（fillCandidates /
//     ApplyFill）同口径产出 networks 候选。

import (
	"strings"
	"testing"
	"time"
)

func networksDetails() map[string]any {
	return map[string]any{"networks": []any{
		map[string]any{"id": float64(49), "name": "HBO"},
		map[string]any{"id": float64(213), "name": "Netflix"},
	}}
}

func TestFillNetworksFillsEmpty(t *testing.T) {
	it := NewItemFromRow(map[string]any{"id": int64(1), "networks": nil})
	if !FillNetworks(it, networksDetails()) {
		t.Fatal("FillNetworks 应写入并返回 true")
	}
	// 裸逗号拼接：与 studios 同形态。
	if got := it.Str("networks"); got != "HBO,Netflix" {
		t.Fatalf("networks = %q, want %q", got, "HBO,Netflix")
	}
}

func TestFillNetworksNeverOverwrites(t *testing.T) {
	it := NewItemFromRow(map[string]any{
		"id": int64(2), "networks": "CCTV",
	})
	if FillNetworks(it, networksDetails()) {
		t.Fatal("已有 networks 时不许写入")
	}
	if got := it.Str("networks"); got != "CCTV" {
		t.Fatalf("networks 被改写 = %q", got)
	}
}

func TestFillNetworksNoNetworksNoWrite(t *testing.T) {
	cases := []struct {
		name string
		data map[string]any
	}{
		{"nil详情", nil},
		{"无networks键", map[string]any{}},
		{"空networks", map[string]any{"networks": []any{}}},
		{"网络名全空", map[string]any{"networks": []any{
			map[string]any{"id": float64(1), "name": "  "},
		}}},
	}
	for _, tc := range cases {
		it := NewItemFromRow(map[string]any{"id": int64(3), "networks": nil})
		if FillNetworks(it, tc.data) {
			t.Errorf("%s：不应写入", tc.name)
		}
		if got := it.Str("networks"); got != "" {
			t.Errorf("%s：networks = %q, want 空（不写空串占位）", tc.name, got)
		}
	}
}

func TestFillNetworksLengthCapKeepsWholeNames(t *testing.T) {
	long := strings.Repeat("长", 100) // 单名 300 字节
	data := map[string]any{"networks": []any{
		map[string]any{"name": long},
		map[string]any{"name": strings.Repeat("宽", 100)},
		map[string]any{"name": strings.Repeat("高", 100)},
	}}
	it := NewItemFromRow(map[string]any{"id": int64(4), "networks": nil})
	if !FillNetworks(it, data) {
		t.Fatal("应写入")
	}
	got := it.Str("networks")
	if len(got) > 500 {
		t.Fatalf("networks 长 %d 超 500 上限", len(got))
	}
	// 只许在整名边界截断：结果必须是第一个完整名本身，
	// 不许出现半截名（networks 是 facet 来源，半截即假平台）。
	if got != long {
		t.Fatalf("networks = %q…，want 恰为第一个完整网络名", got[:30])
	}
}

// 电影详情天生无 networks 字段：不写、不算缺失。
func TestFillNetworksMovieDetailsWithoutNetworks(t *testing.T) {
	it := NewItemFromRow(map[string]any{
		"id": int64(5), "item_type": "movie", "networks": nil,
	})
	movieDetails := map[string]any{
		"title": "测试电影", "release_date": "2021-03-04",
		"production_companies": []any{
			map[string]any{"id": float64(4), "name": "Paramount"},
		},
	}
	if FillNetworks(it, movieDetails) {
		t.Fatal("电影详情无 networks 时不许写入")
	}
	if got := it.Str("networks"); got != "" {
		t.Fatalf("networks = %q, want 空", got)
	}
}

func TestDetailsNeededForNetworksGate(t *testing.T) {
	// 2026-12-09 播出平台 PR-3：剧的“齐全”含两 logo 列。
	complete := map[string]any{
		"id": int64(6), "item_type": "series", "imdb_id": "tt1234567",
		"studios": "Paramount", "networks": "HBO",
		"studios_logos":  "/logo.png",
		"networks_logos": "/hbo.png",
		"premiere_date":  time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local),
	}
	it := NewItemFromRow(complete)
	if detailsNeededFor(it, false, true) {
		t.Error("海报/imdb/studios/networks/播出日期齐全且无修复请求时不应再落详情")
	}
	// 剧只缺 networks 也必须触发（否则回捞入队也白跑）。
	noNetworks := NewItemFromRow(map[string]any{
		"id": int64(7), "item_type": "series", "imdb_id": "tt1234567",
		"studios": "Paramount", "networks": nil,
		"premiere_date": time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local),
	})
	if !detailsNeededFor(noNetworks, false, true) {
		t.Error("剧的 networks 缺失必须算需要落详情（存量回捞靠此门写入）")
	}
	// 电影 networks 空是正常态：齐全时不触发，不许多烧 TMDB。
	// 2026-12-09 播出平台 PR-3：电影的“齐全”含 studios_logos
	//（networks_logos 仅剧认，电影空位不算缺）。
	movieNoNetworks := NewItemFromRow(map[string]any{
		"id": int64(8), "item_type": "movie", "imdb_id": "tt1234567",
		"studios": "Paramount", "networks": nil,
		"studios_logos": "/logo.png",
		"premiere_date": time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local),
	})
	if detailsNeededFor(movieNoNetworks, false, true) {
		t.Error("电影 networks 为空不许算需要落详情（电影详情天生无该字段）")
	}
}

func TestWantDetailsForNFONetworks(t *testing.T) {
	base := map[string]any{
		"item_type": "series", "poster_path": "poster.jpg",
		"premiere_date": time.Date(2021, 3, 4, 0, 0, 0, 0, time.Local),
		"studios":       "Paramount",
	}
	// 剧缺 networks：要取详情。
	it := NewItemFromRow(base)
	if !wantDetailsForNFO(it, false) {
		t.Error("剧缺 networks 时 wantDetailsForNFO 应为 true")
	}
	// 剧 networks 已有：其余齐全时不取。
	// 2026-12-09 播出平台 PR-3：“其余齐全”含两 logo 列。
	withNetworks := map[string]any{}
	for k, v := range base {
		withNetworks[k] = v
	}
	withNetworks["networks"] = "HBO"
	withNetworks["studios_logos"] = "/logo.png"
	withNetworks["networks_logos"] = "/hbo.png"
	it = NewItemFromRow(withNetworks)
	if wantDetailsForNFO(it, false) {
		t.Error("剧 networks 齐全时 wantDetailsForNFO 应为 false，不多烧 TMDB")
	}
	// 电影缺 networks：不取（电影详情天生无该字段）。
	// 2026-12-09 播出平台 PR-3：电影的“齐全”含 studios_logos。
	movie := map[string]any{}
	for k, v := range base {
		movie[k] = v
	}
	movie["item_type"] = "movie"
	movie["studios_logos"] = "/logo.png"
	it = NewItemFromRow(movie)
	if wantDetailsForNFO(it, false) {
		t.Error("电影缺 networks 时 wantDetailsForNFO 应为 false")
	}
	// 单集不认 networks。
	episode := map[string]any{}
	for k, v := range base {
		episode[k] = v
	}
	episode["item_type"] = "episode"
	it = NewItemFromRow(episode)
	if wantDetailsForNFO(it, false) {
		t.Error("单集缺 networks 时 wantDetailsForNFO 应为 false")
	}
}

func TestFillCandidatesNetworks(t *testing.T) {
	f := &Fetched{TMDBDetails: networksDetails()}
	out := fillCandidates(f)
	if got, _ := out["networks"].(string); got != "HBO,Netflix" {
		t.Fatalf("fillCandidates[networks] = %q, want %q", got, "HBO,Netflix")
	}
	// 无详情/无网络时不产候选，ApplyFill 不会误写。
	if _, ok := fillCandidates(&Fetched{})["networks"]; ok {
		t.Error("无详情时不应产 networks 候选")
	}
	// fillStillMissing 对 networks 走文本空判（ApplyFill 的只填空守卫）。
	empty := NewItemFromRow(map[string]any{"id": int64(9), "networks": nil})
	filled := NewItemFromRow(map[string]any{"id": int64(10), "networks": "HBO"})
	if !fillStillMissing(empty, "networks") || fillStillMissing(filled, "networks") {
		t.Error("fillStillMissing(networks) 空判口径错误")
	}
}
