package danmusrc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func i64p(v int64) *int64 { return &v }

func episodeItem() Item {
	return Item{
		ID: 42, Type: "episode", Name: "第1集",
		SeriesName: "爱情没有神话", Season: i64p(1), Episode: i64p(1),
	}
}

func TestCandidateFilenamesEpisodeAndMovie(t *testing.T) {
	got := CandidateFilenames(episodeItem())
	if len(got) != 1 || got[0] != "爱情没有神话 S01E01.mp4" {
		t.Fatalf("episode candidates = %v", got)
	}
	movie := Item{ID: 7, Type: "movie", Name: "某电影", Year: i64p(2024)}
	got = CandidateFilenames(movie)
	if len(got) != 1 || got[0] != "某电影 2024.mp4" {
		t.Fatalf("movie candidates = %v", got)
	}
}

func TestFetchMatchAndComments(t *testing.T) {
	var matchCalls, commentCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/v2/match"):
			matchCalls.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["fileName"] != "爱情没有神话 S01E01.mp4" {
				t.Errorf("match fileName = %v", body["fileName"])
			}
			_, _ = w.Write([]byte(`{"success":true,"isMatched":true,"matches":[{"episodeId":1001,"shift":1.5}]}`))
		case strings.HasSuffix(r.URL.Path, "/api/v2/comment/1001"):
			commentCalls.Add(1)
			_, _ = w.Write([]byte(`{"count":3,"comments":[
				{"cid":1,"p":"10.0,1,16777215,0","m":"第一条"},
				{"cid":2,"p":"5.0,5,16711680,0","m":"顶部红字"},
				{"cid":3,"p":"bad","m":"坏行跳过"}
			]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := &Source{BaseURL: srv.URL + "/tok", Timeout: 5 * time.Second}
	comments := src.Fetch(context.Background(), episodeItem())
	if len(comments) != 2 {
		t.Fatalf("comments = %+v", comments)
	}
	// 按时间排序且 shift 已加。
	if comments[0].Text != "顶部红字" || comments[0].Position != 6.5 || comments[0].Mode != 5 || comments[0].Color != 16711680 {
		t.Fatalf("comments[0] = %+v", comments[0])
	}
	if comments[1].Position != 11.5 {
		t.Fatalf("comments[1] = %+v", comments[1])
	}
	// 第二次走缓存，不再打源。
	again := src.Fetch(context.Background(), episodeItem())
	if len(again) != 2 || matchCalls.Load() != 1 || commentCalls.Load() != 1 {
		t.Fatalf("cache miss: again=%d match=%d comment=%d", len(again), matchCalls.Load(), commentCalls.Load())
	}
}

func TestFetchDegradesOnUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errorCode":401,"success":false,"errorMessage":"Unauthorized"}`))
	}))
	defer srv.Close()
	src := &Source{BaseURL: srv.URL, Timeout: 5 * time.Second}
	item := episodeItem()
	item.ID = 43
	if got := src.Fetch(context.Background(), item); len(got) != 0 {
		t.Fatalf("401 应降级为空，got %+v", got)
	}
}

func TestFetchNoMatchDegrades(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"isMatched":false,"matches":[]}`))
	}))
	defer srv.Close()
	src := &Source{BaseURL: srv.URL, Timeout: 5 * time.Second}
	item := episodeItem()
	item.ID = 44
	if got := src.Fetch(context.Background(), item); len(got) != 0 {
		t.Fatalf("无匹配应为空，got %+v", got)
	}
}

func TestRenderXMLMergesAndEscapes(t *testing.T) {
	xml := RenderXML(
		[]Comment{{Position: 3, Text: "站内<条>", Mode: 1, Color: 16777215}},
		[]Comment{{Position: 1, Text: "外部&条", Mode: 1, Color: 16777215}},
	)
	if !strings.HasPrefix(xml, `<?xml version="1.0" encoding="utf-8"?><i>`) {
		t.Fatalf("xml head = %s", xml)
	}
	if strings.Index(xml, "外部&amp;条") > strings.Index(xml, "站内&lt;条&gt;") {
		t.Fatalf("未按时间合并排序: %s", xml)
	}
	if RenderXML(nil, nil) != EmptyXML {
		t.Fatalf("空应为合法空文档")
	}
}

func TestWindowFilter(t *testing.T) {
	all := []Comment{{Position: 1}, {Position: 100}, {Position: 200}}
	got := Window(all, 50, 150)
	if len(got) != 1 || got[0].Position != 100 {
		t.Fatalf("window = %+v", got)
	}
}
