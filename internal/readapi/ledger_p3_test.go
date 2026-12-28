package readapi

// 台账 P3 回归（L-001/L-002/L-003）：
//   - L-001 externalURLs 漏 Bangumi/豆瓣直达/AniList（ownProviderIDs
//     早已认这些键，ExternalUrls 却只给 TMDB/IMDb/豆瓣搜索）；
//   - L-003 AnyProviderIdEquals 只认 tmdb/imdb/tvdb 专列，
//     Bangumi/豆瓣/AniList/TvMaze 编号查不到（external_ids 里有）；
//   - L-002 虚拟季 Genres 硬编码 []，不继承剧（People/ProviderIds
//     都继承）。

import (
	"context"
	"strings"
	"testing"
)

func TestExternalURLsIncludesBangumiDoubanAniList(t *testing.T) {
	it := &Item{
		ItemType:    "series",
		Name:        strPtr("测试剧"),
		TmdbID:      strPtr("123"),
		ExternalIDs: strPtr(`{"bangumi": "456", "douban": "789", "anilist": "1011"}`),
	}
	urls := externalURLs(it)
	byName := map[string]string{}
	for _, u := range urls {
		m := u.(M)
		byName[m["Name"].(string)] = m["Url"].(string)
	}
	if byName["Bangumi"] != "https://bgm.tv/subject/456" {
		t.Errorf("Bangumi URL = %q, want https://bgm.tv/subject/456（全部 %v）", byName["Bangumi"], byName)
	}
	if byName["Douban"] != "https://movie.douban.com/subject/789/" {
		t.Errorf("Douban URL = %q, want 直达 subject 页（全部 %v）", byName["Douban"], byName)
	}
	if byName["AniList"] != "https://anilist.co/anime/1011" {
		t.Errorf("AniList URL = %q, want https://anilist.co/anime/1011（全部 %v）", byName["AniList"], byName)
	}
	if byName["TMDB"] != "https://www.themoviedb.org/tv/123" {
		t.Errorf("TMDB URL 回归：%q", byName["TMDB"])
	}
}

func TestExternalURLsDoubanSearchFallbackKept(t *testing.T) {
	// 无 douban 编号时保持旧搜索入口口径，不许消失。
	it := &Item{ItemType: "series", Name: strPtr("无编号剧")}
	found := false
	for _, u := range externalURLs(it) {
		m := u.(M)
		if m["Name"] == "Douban" && strings.Contains(m["Url"].(string), "subject_search") {
			found = true
		}
	}
	if !found {
		t.Errorf("无 douban 编号应保留豆瓣搜索入口：%v", externalURLs(it))
	}
}

// TestItemsBangumiProviderReturnsSeriesEpisodes（L-003）：
// AnyProviderIdEquals=Bangumi.<id> 走 external_ids 真查，
// 单集经 series 子查询匹配所属剧；真库门控同 tvdb 用例。
func TestItemsBangumiProviderReturnsSeriesEpisodes(t *testing.T) {
	pool := projTestPool(t)
	projFixture(t, pool)
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`UPDATE emby_items SET external_ids = '{"bangumi": "424242"}' WHERE id = 1001`); err != nil {
		t.Fatalf("seed external_ids: %v", err)
	}
	s := projServer(t, pool, "", "0")
	got, total := tvdbQueryGuids(t, s, "AnyProviderIdEquals=Bangumi.424242&IncludeItemTypes=Episode&Recursive=true&Limit=50")
	if total == 0 || len(got) == 0 {
		t.Fatalf("Bangumi.424242: got 0 items, want 三体剧集")
	}
	want, wantTotal := tvdbQueryGuids(t, s, "AnyProviderIdEquals=Tmdb.s1tmdb&IncludeItemTypes=Episode&Recursive=true&Limit=50")
	if total != wantTotal || len(got) != len(want) {
		t.Errorf("Bangumi.424242 = %v total=%d, want Tmdb 同款 %v total=%d", got, total, want, wantTotal)
	}
	// 不存在的号返回空，不退化全库。
	got, total = tvdbQueryGuids(t, s, "AnyProviderIdEquals=Bangumi.999999&IncludeItemTypes=Episode&Recursive=true&Limit=50")
	if len(got) != 0 || total != 0 {
		t.Fatalf("Bangumi.999999: got %d total=%d, want 0/0", len(got), total)
	}
}
