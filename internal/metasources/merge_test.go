package metasources

import "testing"

func f64(v float64) *float64 { return &v }
func ip(v int) *int          { return &v }
func sp(v string) *string    { return &v }

func TestMergeFieldPriorityAndChinese(t *testing.T) {
	bgm := &Hit{Source: "bangumi", Title: "电锯人", OriginalTitle: "チェンソーマン",
		Poster: sp("http://img/bgm.jpg"), Lang: "zh", ExternalIDs: map[string]string{"bangumi": "7"}}
	maze := &Hit{Source: "tvmaze", Title: "Chainsaw Man", Overview: "EN overview",
		Rating: f64(8.5), Year: ip(2022), Lang: "en",
		ExternalIDs: map[string]string{"tvmaze": "99", "imdb": "tt13616990"}}
	result := &CollectResult{PreferChinese: true, Fields: map[string]any{}, ExternalIDs: map[string]string{}}
	Merge(result, []*Hit{bgm, maze})
	if result.Fields["title"] != "电锯人" {
		t.Errorf("title = %v", result.Fields["title"])
	}
	if result.Fields["overview"] != "EN overview" {
		t.Errorf("overview = %v", result.Fields["overview"])
	}
	if result.Fields["rating"] != 8.5 || result.Fields["year"] != 2022 {
		t.Errorf("rating/year = %v/%v", result.Fields["rating"], result.Fields["year"])
	}
	if result.Fields["poster"] != "http://img/bgm.jpg" {
		t.Errorf("poster = %v", result.Fields["poster"])
	}
	if result.ExternalIDs["bangumi"] != "7" || result.ExternalIDs["imdb"] != "tt13616990" {
		t.Errorf("external_ids = %v", result.ExternalIDs)
	}
}

func TestMergeNoChinesePref(t *testing.T) {
	en := &Hit{Source: "tvmaze", Title: "EN Title", Lang: "en"}
	zh := &Hit{Source: "bangumi", Title: "中文标题", Lang: "zh"}
	result := &CollectResult{PreferChinese: false, Fields: map[string]any{}, ExternalIDs: map[string]string{}}
	Merge(result, []*Hit{en, zh})
	if result.Fields["title"] != "EN Title" {
		t.Errorf("title = %v (prefer_chinese off must keep order)", result.Fields["title"])
	}
	result2 := &CollectResult{PreferChinese: true, Fields: map[string]any{}, ExternalIDs: map[string]string{}}
	Merge(result2, []*Hit{en, zh})
	if result2.Fields["title"] != "中文标题" {
		t.Errorf("title = %v (prefer_chinese on must prefer zh)", result2.Fields["title"])
	}
}

func TestMergeExternalIDsSetdefault(t *testing.T) {
	a := &Hit{Source: "a", ExternalIDs: map[string]string{"imdb": "tt1", "tmdb": ""}}
	b := &Hit{Source: "b", ExternalIDs: map[string]string{"imdb": "tt2", "tmdb": "55"}}
	result := &CollectResult{Fields: map[string]any{}, ExternalIDs: map[string]string{}}
	Merge(result, []*Hit{a, b})
	if result.ExternalIDs["imdb"] != "tt1" || result.ExternalIDs["tmdb"] != "55" {
		t.Errorf("ids = %v", result.ExternalIDs)
	}
}

func TestNumber(t *testing.T) {
	if v := Number(85.0); v == nil || *v != 8.5 {
		t.Errorf("Number(85) = %v", v)
	}
	if v := Number(8.567); v == nil || *v != 8.57 {
		t.Errorf("Number(8.567) = %v", v)
	}
	if v := Number("N/A"); v != nil {
		t.Errorf("Number(N/A) = %v", v)
	}
	if v := Number(-3.0); v != nil {
		t.Errorf("Number(-3) = %v", v)
	}
	if v := Number(0.0); v == nil || *v != 0 {
		t.Errorf("Number(0) = %v", v)
	}
}

func TestTitleConsistent(t *testing.T) {
	if !TitleConsistent("电锯人", "电锯人") {
		t.Error("equal titles must be consistent")
	}
	if TitleConsistent("", "x") || TitleConsistent("x", "") {
		t.Error("empty must be inconsistent")
	}
	if !TitleConsistent("彼得", "彼得58") {
		t.Error("prefix must be consistent")
	}
}

func TestHitHas(t *testing.T) {
	h := &Hit{Title: "  ", Overview: "x", Genres: []string{}, Rating: f64(0)}
	if h.Has("title") {
		t.Error("blank title must not count")
	}
	if !h.Has("overview") || h.Has("genres") || !h.Has("rating") {
		t.Error("has() mismatch")
	}
}
