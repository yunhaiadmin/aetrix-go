package tmdb

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func searchHandler(resultsByQuery map[string]string, calls *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/search/") {
			q := r.URL.Query().Get("query")
			if body, ok := resultsByQuery[q]; ok {
				fmt.Fprint(w, body)
				return
			}
			fmt.Fprint(w, `{"results":[]}`)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/find/") {
			fmt.Fprint(w, `{"movie_results":[],"tv_results":[{"id":55,"name":"Found Show","first_air_date":"2020-05-01"}]}`)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/tv/") || strings.HasPrefix(r.URL.Path, "/movie/") {
			fmt.Fprint(w, `{"id":55,"name":"Found Show","alternative_titles":{"results":[{"title":"别名标题"}]},"credits":{"cast":[]}}`)
			return
		}
		fmt.Fprint(w, `{}`)
	}
}

func TestSearchTier2Hit(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, map[string]string{}, searchHandler(map[string]string{
		"黑洞表面": `{"results":[{"id":9,"name":"黑洞表面","first_air_date":"2024-01-01"}]}`,
	}, &calls))
	year := 2024
	hit, err := c.Search(t.Context(), "黑洞表面", &year, "series", SearchOptions{})
	if err != nil {
		t.Fatalf("search err: %v", err)
	}
	if hit == nil || hit["id"] != float64(9) {
		t.Fatalf("hit = %v", hit)
	}
}

func TestSearchNoHit(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, map[string]string{}, searchHandler(map[string]string{}, &calls))
	hit, err := c.Search(t.Context(), "不存在的片子xyz", nil, "movie", SearchOptions{})
	if err != nil || hit != nil {
		t.Fatalf("hit=%v err=%v", hit, err)
	}
}

func TestSearchRawTransientOn401(t *testing.T) {
	c, _ := newTestClient(t, map[string]string{"TMDB_API_KEYS": "badkey"}, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"status_message":"Invalid API key"}`)
	})
	_, err := c.SearchRaw(t.Context(), "x", nil, "movie", "")
	if err == nil || !IsTransient(err) {
		t.Fatalf("expected transient, got %v", err)
	}
}

func TestBatchSearchAndDetails(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, map[string]string{}, searchHandler(map[string]string{
		"黑洞表面": `{"results":[{"id":9,"name":"黑洞表面","first_air_date":"2024-01-01"}]}`,
	}, &calls))
	year := 2024
	results, transient := c.BatchSearch(t.Context(), []BatchSearchQuery{
		{Name: "黑洞表面", Year: &year, Kind: "series"},
		{Name: "不存在的片子xyz", Kind: "movie"},
	})
	if len(results) != 2 {
		t.Fatalf("results len = %d", len(results))
	}
	if results[0] == nil || results[1] != nil {
		t.Fatalf("results = %v", results)
	}
	if len(transient) != 0 {
		t.Fatalf("transient = %v", transient)
	}
	details, dtransient := c.BatchDetails(t.Context(), []BatchDetailsQuery{{ID: "55", Kind: "series"}})
	if details[0] == nil || len(dtransient) != 0 {
		t.Fatalf("details = %v transient=%v", details, dtransient)
	}
}

func TestFindByImdb(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, map[string]string{}, searchHandler(map[string]string{}, &calls))
	found, err := c.FindByImdb(t.Context(), "tt1234567", "")
	if err != nil || found == nil {
		t.Fatalf("found=%v err=%v", found, err)
	}
	tv, _ := found["tv_results"].([]any)
	if len(tv) != 1 {
		t.Fatalf("tv_results = %v", found)
	}
	// L1 缓存：第二次不发请求
	before := calls.Load()
	_, _ = c.FindByImdb(t.Context(), "tt1234567", "")
	if calls.Load() != before {
		t.Fatal("find should be L1 cached")
	}
}

func TestSearchCandidatesRaw(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestClient(t, map[string]string{}, searchHandler(map[string]string{
		"黑洞表面": `{"results":[{"id":9,"name":"黑洞表面"},{"id":10,"name":"黑洞表面2"}]}`,
	}, &calls))
	out := c.SearchCandidates(t.Context(), "黑洞表面", "series", 1)
	if len(out) != 1 || out[0]["id"] != float64(9) {
		t.Fatalf("candidates = %v", out)
	}
}
