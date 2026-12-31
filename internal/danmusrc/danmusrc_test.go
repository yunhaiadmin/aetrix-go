package danmusrc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

// 超限均匀抽样保全窗覆盖（2026-12-31 热门综艺窗内 1600–2400
// 条、limit 500 头截断只剩每窗前 32–69 秒有弹幕的回归）。
func TestSampleEvenlyCoversWholeWindow(t *testing.T) {
	all := make([]Comment, 2000)
	for i := range all {
		all[i] = Comment{Position: float64(i) * 180 / 2000}
	}
	got := SampleEvenly(all, 500)
	if len(got) != 500 {
		t.Fatalf("len = %d, want 500", len(got))
	}
	if got[0].Position != all[0].Position || got[len(got)-1].Position != all[len(all)-1].Position {
		t.Fatalf("首尾未保留: first=%v last=%v", got[0].Position, got[len(got)-1].Position)
	}
	// 后段必须有弹幕：最后四分之一窗内至少百条量级（头截断为 0）
	tail := 0
	for _, c := range got {
		if c.Position >= 135 {
			tail++
		}
	}
	if tail < 100 {
		t.Fatalf("窗后段弹幕 = %d, want >= 100（头截断回归）", tail)
	}
	// 未超限原样、max<=0 回空、max=1 只回首条
	if len(SampleEvenly(all[:10], 500)) != 10 {
		t.Fatalf("未超限不应抽样")
	}
	if len(SampleEvenly(all, 0)) != 0 || len(SampleEvenly(all, -1)) != 0 {
		t.Fatalf("max<=0 应回空")
	}
	if one := SampleEvenly(all, 1); len(one) != 1 || one[0].Position != all[0].Position {
		t.Fatalf("max=1 = %+v", one)
	}
}

func TestFetchBoundedSlowSourceDoesNotBlock(t *testing.T) {
	var matchCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/v2/match"):
			matchCalls.Add(1)
			_, _ = w.Write([]byte(`{"success":true,"isMatched":true,"matches":[{"episodeId":2002,"shift":0}]}`))
		case strings.HasSuffix(r.URL.Path, "/api/v2/comment/2002"):
			_, _ = w.Write([]byte(`{"count":1,"comments":[{"cid":1,"p":"1.0,1,16777215,0","m":"慢源弹幕"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	src := &Source{BaseURL: srv.URL + "/tok", Timeout: 5 * time.Second}
	item := episodeItem()
	item.ID = 99
	start := time.Now()
	got, pending := src.FetchBoundedState(context.Background(), item, 50*time.Millisecond)
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("有界等待被慢源拖住: %v", elapsed)
	}
	if len(got) != 0 {
		t.Fatalf("超时应先回空，got %+v", got)
	}
	if !pending {
		t.Fatalf("超时回空必须标 pending，前端才知道重试同一窗")
	}
	// 后台填充完成后下一次命中缓存，且只打源一次（单飞）。
	deadline := time.Now().Add(3 * time.Second)
	for {
		got = src.FetchBounded(context.Background(), item, 50*time.Millisecond)
		if len(got) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("后台填充未进缓存")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if matchCalls.Load() != 1 {
		t.Fatalf("单飞失效，match 调用 %d 次", matchCalls.Load())
	}
	// 缓存命中（含最终结果）不再 pending，前端停重试。
	if _, pending := src.FetchBoundedState(context.Background(), item, 50*time.Millisecond); pending {
		t.Fatalf("缓存命中不应再标 pending")
	}
}

// 真实文件名没匹配上时，必须继续试下一个候选名（「剧名 SxxExx.mp4」）。
// 回归：fetchAndCache 原先在循环每个分支都 return，第二候选永远轮不到，
// 带压制组/分辨率后缀的原始文件名在外源未命中时弹幕恒为空。
func TestFetchFallsBackToSecondCandidate(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/v2/match"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			name, _ := body["fileName"].(string)
			mu.Lock()
			calls = append(calls, name)
			mu.Unlock()
			if name == "爱情没有神话 S01E01.mp4" {
				_, _ = w.Write([]byte(`{"success":true,"isMatched":true,"matches":[{"episodeId":1001,"shift":0}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"isMatched":false,"matches":[]}`))
		case strings.HasSuffix(r.URL.Path, "/api/v2/comment/1001"):
			_, _ = w.Write([]byte(`{"count":1,"comments":[{"cid":1,"p":"10.0,1,16777215,0","m":"兜底命中"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := &Source{BaseURL: srv.URL + "/tok", Timeout: 5 * time.Second}
	item := episodeItem()
	item.ID = 45
	rawName := "Show.S01E01.1080p.WEB-DL.mkv"
	item.FilePath = &rawName
	comments := src.Fetch(context.Background(), item)
	if len(comments) != 1 || comments[0].Text != "兜底命中" {
		t.Fatalf("第二候选未生效: comments=%+v", comments)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{rawName, "爱情没有神话 S01E01.mp4"}
	if len(calls) != len(want) || calls[0] != want[0] || calls[1] != want[1] {
		t.Fatalf("match 候选顺序 = %v, want %v", calls, want)
	}
}

// 首个候选遇到源故障（failed）就收手，不把同一次请求继续打进故障源。
func TestFetchStopsOnSourceFailure(t *testing.T) {
	var matchCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		matchCalls.Add(1)
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer srv.Close()
	src := &Source{BaseURL: srv.URL, Timeout: 5 * time.Second}
	item := episodeItem()
	item.ID = 46
	rawName := "Show.S01E01.mkv"
	item.FilePath = &rawName
	if got := src.Fetch(context.Background(), item); len(got) != 0 {
		t.Fatalf("源故障应降级为空, got %+v", got)
	}
	if matchCalls.Load() != 1 {
		t.Fatalf("源故障不应继续试下一候选: match 调用 %d 次", matchCalls.Load())
	}
}
