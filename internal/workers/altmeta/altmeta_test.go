package altmeta

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func withServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	oldSuggest, oldSearch, oldBase := SuggestURL, BangumiSearchURL, BangumiAPIBase
	SuggestURL = srv.URL + "/j/subject_suggest"
	BangumiSearchURL = srv.URL + "/search/subject"
	BangumiAPIBase = srv.URL + "/v0"
	t.Cleanup(func() { SuggestURL, BangumiSearchURL, BangumiAPIBase = oldSuggest, oldSearch, oldBase })
}

func TestSearchDoubanSuggest(t *testing.T) {
	withServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":"123","title":"电锯人","year":"2022","img":"http://img/x.jpg","type":"tv","url":"http://db/123"}]`)
	})
	ctx := context.Background()
	year := 2022
	hit := Search(ctx, "电锯人", &year, "series", 0)
	if hit == nil || hit.ID != "123" || hit.Title != "电锯人" {
		t.Fatalf("hit = %+v", hit)
	}
	// 年份不符丢弃
	year2 := 2023
	if hit := Search(ctx, "电锯人", &year2, "series", 0); hit != nil {
		t.Fatalf("year mismatch must drop, got %+v", hit)
	}
	// 类型不符（movie 冒充剧集）丢弃
	withServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":"9","title":"电锯人","year":"2022","type":"movie"}]`)
	})
	if hit := Search(ctx, "电锯人", nil, "series", 0); hit != nil {
		t.Fatalf("type mismatch must drop, got %+v", hit)
	}
}

func TestSearchDoubanTitlePrefix(t *testing.T) {
	withServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":"1","title":"朱音落语","year":"2026","type":"tv"}]`)
	})
	// 「落语朱音」vs「朱音落语」：清洗后既非全等也非前缀 → 丢弃（宁漏不错）
	if hit := Search(context.Background(), "落语朱音", nil, "series", 0); hit != nil {
		t.Fatalf("word-order swap must drop, got %+v", hit)
	}
}

func TestSearchBangumi(t *testing.T) {
	withServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"list":[{"id":7,"name":"チェンソーマン","name_cn":"电锯人","type":2,"air_date":"2022-10-12","images":{"large":"http://img/l.jpg"},"url":"http://bgm/7"},{"id":8,"name":"x","name_cn":"电锯人 舞台剧","type":2}]}`)
	})
	hit := SearchBangumi(context.Background(), "电锯人", nil, "series", 0)
	if hit == nil || hit.ID != "7" || hit.OriginalTitle != "チェンソーマン" {
		t.Fatalf("hit = %+v", hit)
	}
	if hit.Year != 2022 {
		t.Fatalf("year = %v", hit.Year)
	}
}

func TestFetchBangumiCharacters(t *testing.T) {
	withServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"name":"淀治","actors":[{"name":"户谷菊之介","images":{"medium":"http://img/a.jpg"}}]},{"name":"玛奇玛","actors":[]}]`)
	})
	rows := FetchBangumiCharacters(context.Background(), "7", 0)
	if len(rows) != 1 || rows[0].Name != "户谷菊之介" || rows[0].Role != "淀治" {
		t.Fatalf("rows = %+v", rows)
	}
	// 全部无出演者时退回角色名兜底
	withServer(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"name":"玛奇玛","actors":[]},{"name":"帕瓦","actors":[]}]`)
	})
	rows = FetchBangumiCharacters(context.Background(), "7", 0)
	if len(rows) != 2 || rows[0].Name != "玛奇玛" || rows[1].SortOrder != 1 {
		t.Fatalf("fallback rows = %+v", rows)
	}
}

func TestCleanTitleAlt(t *testing.T) {
	if got := CleanTitle("B PROJECT"); got != "bproject" {
		t.Fatalf("clean = %q", got)
	}
	if got := CleanTitle("B-PROJECT"); got != "bproject" {
		t.Fatalf("clean = %q", got)
	}
}

// 批 13b 钉死：altmeta httpError 是出站客户端错误（status 可为
// 0 表示网络层失败、字段 msg），与 httpx.HTTPError（入站
// detail 形状）语义不同，保留原地不并入。
func TestHTTPErrorOutboundSemanticsPinned(t *testing.T) {
	if got := breakerStatus(&httpError{status: 0, msg: "dial fail"}); got != 0 {
		t.Fatalf("network status = %d", got)
	}
	if got := breakerStatus(&httpError{status: 429, msg: "HTTP 429"}); got != 429 {
		t.Fatalf("http status = %d", got)
	}
	if got := (&httpError{status: 0, msg: "返回的不是 JSON"}).Error(); got != "返回的不是 JSON" {
		t.Fatalf("Error() = %q", got)
	}
}
