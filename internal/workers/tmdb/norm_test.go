package tmdb

import "testing"

func TestNormText(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"青云志篇", "青云志"},
		{"某某之", "某某"},
		{"機動戰士高達", "机动战士高达"},
		{"高达００７９", "高达0079"},
		{"黑洞表面：终极", "黑洞表面终极"},
		{"Wonder Woman 1984", "wonderwoman1984"},
		{"第十二夜", "第12夜"},
		{"二十三号", "23号"},
		{"百鸟朝凤", "百鸟朝凤"},
		{"罗马Ⅱ", "罗马2"},
		{"Ｆａｔｅ", "fate"},
	}
	for _, c := range cases {
		if got := NormText(c.in); got != c.want {
			t.Errorf("NormText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestNormTextBaseNoFold(t *testing.T) {
	// 基底不做繁简折叠（缓存键口径）：繁体与简体必须不同键。
	if normTextBase("機動") == normTextBase("机动") {
		t.Error("normTextBase must not fold traditional to simplified")
	}
	if got := normTextBase("A B：C"); got != "abc" {
		t.Errorf("normTextBase = %q", got)
	}
}

func TestCleanQuery(t *testing.T) {
	cases := []struct{ in, want string }{
		{"机动战士高达0079 BluRay 1080p", "机动战士高达0079"},
		{"Some Show S01E02 WEB-DL", "Some Show"},
		{"片名：副标题 中字", "片名:副标题"},
		{"B-PROJECT", "B PROJECT"},
	}
	for _, c := range cases {
		if got := CleanQuery(c.in); got != c.want {
			t.Errorf("CleanQuery(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSearchCandidatesQueries(t *testing.T) {
	year := 2009
	cands := SearchCandidatesQueries("Schlag den Star (2009)", &year)
	var qs []string
	for _, c := range cands {
		qs = append(qs, c.Query)
	}
	found := false
	for _, q := range qs {
		if q == "Schlag den Star" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected year-stripped candidate, got %v", qs)
	}
}

func TestNormalizeNameLoose(t *testing.T) {
	if got := NormalizeNameLoose("青云志之战 (2023"); got != "青云志战" {
		t.Errorf("loose = %q", got)
	}
	if got := NormalizeNameLoose("19号消防局"); got != "19号消防局" {
		t.Errorf("loose = %q", got)
	}
}

func hitOf(m map[string]any) map[string]any { return m }

func TestHitScoreTier2(t *testing.T) {
	hit := hitOf(map[string]any{"name": "机动战士高达0079", "first_air_date": "1979-04-07"})
	year := 1979
	sc := HitScore("机动战士高达0079", "机动战士高达0079", hit, true, &year)
	if sc == nil || sc.Tier != 2 {
		t.Fatalf("tier2 expected, got %+v", sc)
	}
	// 年份对不上降 rank 不否决
	year2 := 2000
	sc2 := HitScore("机动战士高达0079", "机动战士高达0079", hit, true, &year2)
	if sc2 == nil || sc2.Tier != 2 || sc2.Rank != sc.Rank-1 {
		t.Fatalf("year mismatch should demote rank: %+v vs %+v", sc2, sc)
	}
}

func TestHitScoreRejectsFuzzyWhenNotAllowed(t *testing.T) {
	hit := hitOf(map[string]any{"name": "容祖儿1314演唱会"})
	sc := HitScore("容祖儿 演唱会", "容祖儿", hit, false, nil)
	if sc != nil {
		t.Fatalf("fuzzy_ok=false must reject, got %+v", sc)
	}
}

func TestHitScoreTier15ShortCJK(t *testing.T) {
	hit := hitOf(map[string]any{
		"name": "虎子传奇", "original_language": "zh", "first_air_date": "2020-01-01",
	})
	sc := HitScore("虎子传奇", "虎子传奇", hit, true, nil)
	if sc == nil {
		t.Fatal("expected a hit")
	}
	if sc.Tier != 2 { // 全等先走 Tier 2
		t.Fatalf("tier = %v", sc.Tier)
	}
	hit2 := hitOf(map[string]any{
		"name": "猫和老虎", "original_language": "zh",
	})
	sc2 := HitScore("老虎", "老虎", hit2, true, nil)
	// 两字查询 <3 字：Tier 1.5 不启用，应拒绝
	if sc2 != nil {
		t.Fatalf("2-char query must not tier1.5-match, got %+v", sc2)
	}
}

func TestHitScoreTier12Alias(t *testing.T) {
	hit := hitOf(map[string]any{
		"name": "Percy Jackson and the Olympians", "first_air_date": "2023-12-20",
		"popularity": 123.9,
	})
	year := 2023
	sc := HitScore("波西杰克逊与奥林匹斯众神", "波西杰克逊与奥林匹斯众神", hit, true, &year)
	if sc == nil || sc.Tier != 1.2 || sc.Rank != 123 {
		t.Fatalf("tier1.2 expected rank 123, got %+v", sc)
	}
	// 年份不对：硬门拦下
	year2 := 2024
	if sc := HitScore("波西杰克逊与奥林匹斯众神", "波西杰克逊与奥林匹斯众神", hit, true, &year2); sc != nil {
		t.Fatalf("year gate must reject, got %+v", sc)
	}
}

func TestHitScoreLatinGate(t *testing.T) {
	hit := hitOf(map[string]any{"name": "蔡依林 安可场演唱会"})
	sc := HitScore("S.H.E 安可场", "S.H.E 安可场", hit, true, nil)
	if sc != nil {
		t.Fatalf("latin keyword gate must reject, got %+v", sc)
	}
}

func TestGenresFromDetails(t *testing.T) {
	data := map[string]any{"genres": []any{
		map[string]any{"id": float64(28), "name": "动作"},
		map[string]any{"id": float64(99)},
		map[string]any{"id": float64(18), "name": "剧情"},
		map[string]any{"id": float64(18), "name": "剧情"},
	}}
	got := GenresFromDetails(data)
	want := []string{"动作", "纪录片", "剧情"}
	if len(got) != len(want) {
		t.Fatalf("genres = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("genres = %v want %v", got, want)
		}
	}
}
