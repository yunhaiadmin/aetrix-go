package douban

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHasCJK(t *testing.T) {
	if !HasCJK("嘉羿") || HasCJK("Jia Yi") || HasCJK("") {
		t.Fatal("HasCJK wrong")
	}
	if HasCJK("〇") {
		t.Fatal("〇 (U+3007) is outside the CJK ranges, should not match")
	}
}

func TestClean(t *testing.T) {
	if clean("三 体：第二部") != clean("三体第二部") {
		t.Fatalf("clean: %q", clean("三 体：第二部"))
	}
	if clean("A-B_C") != "abc" {
		t.Fatalf("clean: %q", clean("A-B_C"))
	}
}

func TestSearchMatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/j/subject_suggest" {
			t.Errorf("path: %s", r.URL.Path)
		}
		fmt.Fprint(w, `[{"id":"123","title":"三体","year":"2023","img":"x","type":"tv","url":"u"}]`)
	}))
	defer srv.Close()
	c := New(0, srv.URL)
	year := 2023
	hit, err := c.Search(t.Context(), "三体", &year, "series")
	if err != nil || hit == nil || hit.ID != "123" {
		t.Fatalf("search: %v %v", hit, err)
	}
}

func TestSearchTitleMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":"1","title":"三体2","year":"2023","img":"","type":"tv","url":""}]`)
	}))
	defer srv.Close()
	c := New(0, srv.URL)
	// "三体" vs "三体2"：一方是另一方前缀 → 命中（与 Python 同口径）。
	year := 2023
	hit, _ := c.Search(t.Context(), "三体", &year, "series")
	if hit == nil {
		t.Fatal("prefix should match")
	}
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":"1","title":"流浪地球","year":"2023","img":"","type":"tv","url":""}]`)
	}))
	defer srv2.Close()
	c2 := New(0, srv2.URL)
	hit, _ = c2.Search(t.Context(), "三体", &year, "series")
	if hit != nil {
		t.Fatalf("unrelated title should not match: %v", hit)
	}
}

func TestSearchYearMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":"1","title":"三体","year":"2024","img":"","type":"tv","url":""}]`)
	}))
	defer srv.Close()
	c := New(0, srv.URL)
	year := 2023
	hit, _ := c.Search(t.Context(), "三体", &year, "series")
	if hit != nil {
		t.Fatalf("year mismatch should reject: %v", hit)
	}
}

func TestSearchMovieTypeRejectedForSeries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":"1","title":"三体","year":"2023","img":"","type":"movie","url":""}]`)
	}))
	defer srv.Close()
	c := New(0, srv.URL)
	year := 2023
	hit, _ := c.Search(t.Context(), "三体", &year, "series")
	if hit != nil {
		t.Fatalf("movie type should be rejected for series: %v", hit)
	}
}

func TestBanOn403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		fmt.Fprint(w, "forbidden")
	}))
	defer srv.Close()
	c := New(0, srv.URL)
	_, err := c.Search(t.Context(), "三体", nil, "series")
	if !IsBanned(err) {
		t.Fatalf("expected banned, got %v", err)
	}
	if c.BanRemaining() <= 0 {
		t.Fatal("ban should be active")
	}
	if c.BanStrikes() != 1 {
		t.Fatalf("strikes: %d", c.BanStrikes())
	}
	// 冷却期内再调直接抛，不发请求。
	_, err = c.Search(t.Context(), "三体", nil, "series")
	if !IsBanned(err) {
		t.Fatalf("expected banned during cooldown, got %v", err)
	}
}

func TestParseCelebrities(t *testing.T) {
	html := `<ul>
<li class="celebrity"><a class="name">嘉羿 Jia Yi</a>
<span class="role">演员 Actor (饰 展望)</span>
<div style="background-image: url(https://img.example.com/a.jpg)"></div></li>
<li class="celebrity"><a class="name">张三</a>
<span class="role">导演 Director</span></li>
<li class="celebrity"><a title="李四 Li Si"></a>
<span class="role">演员 Actress (饰 小红)</span>
<div style="background-image: url(https://img.example.com/default.jpg)"></div></li>
</ul>`
	celebs := ParseCelebrities(html)
	if len(celebs) != 2 {
		t.Fatalf("expected 2 actors, got %v", celebs)
	}
	if celebs[0].Name != "嘉羿 Jia Yi" || celebs[0].Image != "https://img.example.com/a.jpg" || celebs[0].Role != "展望" {
		t.Fatalf("first: %+v", celebs[0])
	}
	if celebs[1].Name != "李四 Li Si" || celebs[1].Image != "" || celebs[1].Role != "小红" {
		t.Fatalf("second (default avatar dropped): %+v", celebs[1])
	}
}

func TestNameMatches(t *testing.T) {
	if !NameMatches("嘉羿", "嘉羿 Jia Yi") {
		t.Fatal("prefix with space should match")
	}
	if !NameMatches("Jia Yi", "嘉羿 Jia Yi") {
		t.Fatal("romanized suffix should match")
	}
	if NameMatches("张三", "李四 Li Si") {
		t.Fatal("different names should not match")
	}
}

func TestDisplayName(t *testing.T) {
	if DisplayName("嘉羿 Jia Yi") != "嘉羿" {
		t.Fatalf("got %q", DisplayName("嘉羿 Jia Yi"))
	}
	if DisplayName("Tom Hanks") != "Tom Hanks" {
		t.Fatalf("got %q", DisplayName("Tom Hanks"))
	}
}

func TestParseISODuration(t *testing.T) {
	if ParseISODuration("PT1H58M") != 118*60*10_000_000 {
		t.Fatalf("PT1H58M: %d", ParseISODuration("PT1H58M"))
	}
	if ParseISODuration("PT45M30S") != 2730*10_000_000 {
		t.Fatalf("PT45M30S: %d", ParseISODuration("PT45M30S"))
	}
	if ParseISODuration("garbage") != 0 {
		t.Fatal("garbage should be 0")
	}
}

func TestRateLimiterSpacing(t *testing.T) {
	c := New(100*time.Millisecond, "http://127.0.0.1:1")
	ctx := t.Context()
	start := time.Now()
	c.acquire(ctx)
	c.acquire(ctx)
	if time.Since(start) < 90*time.Millisecond {
		t.Fatalf("limiter did not space calls: %v", time.Since(start))
	}
}
