package enrich

// 播出平台 PR-3（2026-12-09）厂牌 logo 入库回归：
//   - TMDB logo_path（production_companies[].logo_path、
//     networks[].logo_path）只填空落 studios_logos /
//     networks_logos 列，与 studios/networks 名单位置一一对应、
//     空 logo 以空位保留；已有值绝不覆盖；全站无一 logo 时不写
//     空串占位（免得把列标成已填、堵死以后 TMDB 补 logo 的路）；
//   - 取数决策（wantDetailsForNFO）与落库门（detailsNeededFor）
//     只对剧/电影认 logo 缺失；两段式补资料段（fillCandidates /
//     ApplyFill）同口径产出 logo 候选。

import (
	"strings"
	"testing"
	"time"
)

func logosDetails() map[string]any {
	return map[string]any{
		"production_companies": []any{
			map[string]any{"id": float64(1), "name": "HBO", "logo_path": "/hbo.png"},
			map[string]any{"id": float64(2), "name": "NoLogo"},
			map[string]any{"id": float64(3), "name": "Paramount", "logo_path": "/para.png"},
		},
		"networks": []any{
			map[string]any{"id": float64(49), "name": "HBO", "logo_path": "/hbo.png"},
			map[string]any{"id": float64(213), "name": "Netflix"},
		},
	}
}

func TestFillStudiosLogosFillsEmpty(t *testing.T) {
	it := NewItemFromRow(map[string]any{"id": int64(1), "studios_logos": nil})
	if !FillStudiosLogos(it, logosDetails()) {
		t.Fatal("FillStudiosLogos 应写入并返回 true")
	}
	// 与 studios 名单位置一一对应：HBO 有、NoLogo 空位、Paramount 有。
	if got := it.Str("studios_logos"); got != "/hbo.png,,/para.png" {
		t.Fatalf("studios_logos = %q, want %q", got, "/hbo.png,,/para.png")
	}
}

func TestFillStudiosLogosNeverOverwrites(t *testing.T) {
	it := NewItemFromRow(map[string]any{
		"id": int64(2), "studios_logos": "/old.png",
	})
	if FillStudiosLogos(it, logosDetails()) {
		t.Fatal("已有 studios_logos 时不许写入")
	}
	if got := it.Str("studios_logos"); got != "/old.png" {
		t.Fatalf("studios_logos 被改写 = %q", got)
	}
}

func TestFillStudiosLogosNoLogosNoWrite(t *testing.T) {
	cases := []struct {
		name string
		data map[string]any
	}{
		{"nil详情", nil},
		{"无companies键", map[string]any{}},
		{"空companies", map[string]any{"production_companies": []any{}}},
		{"公司全无logo", map[string]any{"production_companies": []any{
			map[string]any{"id": float64(1), "name": "A"},
			map[string]any{"id": float64(2), "name": "B", "logo_path": ""},
		}}},
		{"公司名全空", map[string]any{"production_companies": []any{
			map[string]any{"id": float64(1), "name": "  "},
		}}},
	}
	for _, tc := range cases {
		it := NewItemFromRow(map[string]any{"id": int64(3), "studios_logos": nil})
		if FillStudiosLogos(it, tc.data) {
			t.Errorf("%s：不应写入", tc.name)
		}
		if got := it.Str("studios_logos"); got != "" {
			t.Errorf("%s：studios_logos = %q, want 空（不写空串占位）", tc.name, got)
		}
	}
}

func TestFillStudiosLogosTruncatesToSurvivingNames(t *testing.T) {
	// 名单拼接 500 字节整名截断时，logo 只取存活名单对应的前 N 条，
	// 不过多写（位置一一对应不许错位）。
	long := strings.Repeat("长", 100) // 单名 300 字节
	data := map[string]any{"production_companies": []any{
		map[string]any{"name": long, "logo_path": "/first.png"},
		map[string]any{"name": strings.Repeat("宽", 100), "logo_path": "/second.png"},
		map[string]any{"name": strings.Repeat("高", 100), "logo_path": "/third.png"},
	}}
	it := NewItemFromRow(map[string]any{"id": int64(4), "studios_logos": nil})
	if !FillStudiosLogos(it, data) {
		t.Fatal("应写入")
	}
	if got := it.Str("studios_logos"); got != "/first.png" {
		t.Fatalf("studios_logos = %q, want %q（只留存活名单对应的第一条）", got, "/first.png")
	}
}

func TestFillNetworksLogosFillsEmpty(t *testing.T) {
	it := NewItemFromRow(map[string]any{"id": int64(5), "networks_logos": nil})
	if !FillNetworksLogos(it, logosDetails()) {
		t.Fatal("FillNetworksLogos 应写入并返回 true")
	}
	if got := it.Str("networks_logos"); got != "/hbo.png," {
		t.Fatalf("networks_logos = %q, want %q", got, "/hbo.png,")
	}
}

func TestFillNetworksLogosNeverOverwrites(t *testing.T) {
	it := NewItemFromRow(map[string]any{
		"id": int64(6), "networks_logos": "/old.png",
	})
	if FillNetworksLogos(it, logosDetails()) {
		t.Fatal("已有 networks_logos 时不许写入")
	}
	if got := it.Str("networks_logos"); got != "/old.png" {
		t.Fatalf("networks_logos 被改写 = %q", got)
	}
}

func TestFillNetworksLogosNoLogosNoWrite(t *testing.T) {
	it := NewItemFromRow(map[string]any{"id": int64(7), "networks_logos": nil})
	data := map[string]any{"networks": []any{
		map[string]any{"id": float64(49), "name": "HBO"},
	}}
	if FillNetworksLogos(it, data) {
		t.Fatal("网络全无 logo 时不应写入")
	}
	if got := it.Str("networks_logos"); got != "" {
		t.Fatalf("networks_logos = %q, want 空", got)
	}
}

func TestDetailsNeededForLogosGate(t *testing.T) {
	complete := map[string]any{
		"id": int64(8), "item_type": "series", "imdb_id": "tt1234567",
		"studios": "Paramount", "networks": "HBO",
		"studios_logos": "/para.png", "networks_logos": "/hbo.png",
		"premiere_date": time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local),
	}
	it := NewItemFromRow(complete)
	if detailsNeededFor(it, false, true) {
		t.Error("海报/imdb/studios/networks/播出日期/logo 齐全且无修复请求时不应再落详情")
	}
	// 只缺 studios_logos 也必须触发（否则回捞入队也白跑）。
	noStudioLogo := NewItemFromRow(map[string]any{
		"id": int64(9), "item_type": "movie", "imdb_id": "tt1234567",
		"studios": "Paramount", "networks": nil,
		"studios_logos": nil, "networks_logos": nil,
		"premiere_date": time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local),
	})
	if !detailsNeededFor(noStudioLogo, false, true) {
		t.Error("电影缺 studios_logos 必须算需要落详情（存量回捞靠此门写入）")
	}
	// 只缺 networks_logos 的剧也必须触发。
	noNetworkLogo := NewItemFromRow(map[string]any{
		"id": int64(10), "item_type": "series", "imdb_id": "tt1234567",
		"studios": "Paramount", "networks": "HBO",
		"studios_logos": "/para.png", "networks_logos": nil,
		"premiere_date": time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local),
	})
	if !detailsNeededFor(noNetworkLogo, false, true) {
		t.Error("剧缺 networks_logos 必须算需要落详情")
	}
	// 电影缺 networks_logos 不触发（电影详情天生无 networks 字段，
	// networks_logos 亦然；与 networksMissing 同口径）。
	movieNoNetworkLogo := NewItemFromRow(map[string]any{
		"id": int64(11), "item_type": "movie", "imdb_id": "tt1234567",
		"studios": "Paramount", "networks": nil,
		"studios_logos": "/para.png", "networks_logos": nil,
		"premiere_date": time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local),
	})
	if detailsNeededFor(movieNoNetworkLogo, false, true) {
		t.Error("电影 networks_logos 为空不许算需要落详情")
	}
	// 单集不认 logo 缺失。
	episode := NewItemFromRow(map[string]any{
		"id": int64(12), "item_type": "episode", "imdb_id": "tt1234567",
		"studios": "Paramount", "networks": nil,
		"studios_logos": nil, "networks_logos": nil,
		"premiere_date": time.Date(2026, 1, 2, 0, 0, 0, 0, time.Local),
	})
	if detailsNeededFor(episode, false, true) {
		t.Error("单集 logo 缺失不许算需要落详情")
	}
}

func TestWantDetailsForNFOLogos(t *testing.T) {
	base := map[string]any{
		"item_type": "series", "poster_path": "poster.jpg",
		"premiere_date": time.Date(2021, 3, 4, 0, 0, 0, 0, time.Local),
		"studios":       "Paramount",
		"networks":      "HBO",
		"studios_logos": "/para.png",
		"networks_logos": "/hbo.png",
	}
	// 两 logo 齐全：不取。
	it := NewItemFromRow(base)
	if wantDetailsForNFO(it, false) {
		t.Error("logo 齐全时 wantDetailsForNFO 应为 false，不多烧 TMDB")
	}
	// 只缺 studios_logos：要取详情。
	noStudioLogo := map[string]any{}
	for k, v := range base {
		noStudioLogo[k] = v
	}
	noStudioLogo["studios_logos"] = nil
	it = NewItemFromRow(noStudioLogo)
	if !wantDetailsForNFO(it, false) {
		t.Error("缺 studios_logos 时 wantDetailsForNFO 应为 true")
	}
	// 只缺 networks_logos 的剧：要取详情。
	noNetworkLogo := map[string]any{}
	for k, v := range base {
		noNetworkLogo[k] = v
	}
	noNetworkLogo["networks_logos"] = nil
	it = NewItemFromRow(noNetworkLogo)
	if !wantDetailsForNFO(it, false) {
		t.Error("剧缺 networks_logos 时 wantDetailsForNFO 应为 true")
	}
	// 电影缺 networks_logos：不取。
	movie := map[string]any{}
	for k, v := range base {
		movie[k] = v
	}
	movie["item_type"] = "movie"
	movie["networks_logos"] = nil
	it = NewItemFromRow(movie)
	if wantDetailsForNFO(it, false) {
		t.Error("电影缺 networks_logos 时 wantDetailsForNFO 应为 false")
	}
}

func TestFillCandidatesLogos(t *testing.T) {
	f := &Fetched{TMDBDetails: logosDetails()}
	out := fillCandidates(f)
	if got, _ := out["studios_logos"].(string); got != "/hbo.png,,/para.png" {
		t.Fatalf("fillCandidates[studios_logos] = %q, want %q", got, "/hbo.png,,/para.png")
	}
	if got, _ := out["networks_logos"].(string); got != "/hbo.png," {
		t.Fatalf("fillCandidates[networks_logos] = %q, want %q", got, "/hbo.png,")
	}
	// 无详情时不产 logo 候选，ApplyFill 不会误写。
	if _, ok := fillCandidates(&Fetched{})["studios_logos"]; ok {
		t.Error("无详情时不应产 studios_logos 候选")
	}
	if _, ok := fillCandidates(&Fetched{})["networks_logos"]; ok {
		t.Error("无详情时不应产 networks_logos 候选")
	}
	// 全无 logo 时不产候选（不写空串占位）。
	noLogo := &Fetched{TMDBDetails: map[string]any{
		"production_companies": []any{
			map[string]any{"id": float64(1), "name": "A"},
		},
		"networks": []any{
			map[string]any{"id": float64(49), "name": "HBO"},
		},
	}}
	if _, ok := fillCandidates(noLogo)["studios_logos"]; ok {
		t.Error("公司全无 logo 时不应产 studios_logos 候选")
	}
	if _, ok := fillCandidates(noLogo)["networks_logos"]; ok {
		t.Error("网络全无 logo 时不应产 networks_logos 候选")
	}
	// fillStillMissing 对 logo 列走文本空判（ApplyFill 只填空守卫）。
	empty := NewItemFromRow(map[string]any{"id": int64(13), "studios_logos": nil, "networks_logos": nil})
	filled := NewItemFromRow(map[string]any{"id": int64(14), "studios_logos": "/a.png", "networks_logos": "/b.png"})
	if !fillStillMissing(empty, "studios_logos") || fillStillMissing(filled, "studios_logos") {
		t.Error("fillStillMissing(studios_logos) 空判口径错误")
	}
	if !fillStillMissing(empty, "networks_logos") || fillStillMissing(filled, "networks_logos") {
		t.Error("fillStillMissing(networks_logos) 空判口径错误")
	}
}
