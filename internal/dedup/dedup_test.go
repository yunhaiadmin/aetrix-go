package dedup

import "testing"

func strp(s string) *string { return &s }
func intp(n int64) *int64   { return &n }

func TestKeyFor(t *testing.T) {
	lib := int64(2)
	cases := []struct {
		name     string
		typ      string
		tmdb, nm *string
		year     *int64
		want     string
		wantOK   bool
	}{
		{"tmdb 优先", "movie", strp(" 278 "), strp("肖申克"), intp(1994), "lib2|movie|tmdb|278", true},
		{"归一化名＋年", "series", nil, strp("狂飙"), intp(2023), "lib2|series|name|狂飙|2023", true},
		{"年空按 0", "series", nil, strp("狂飙"), nil, "lib2|series|name|狂飙|0", true},
		{"名空无键", "movie", nil, strp("   "), intp(2020), "", false},
		{"名全符号无键", "movie", nil, strp("!!!"), intp(2020), "", false},
		{"非 movie/series 无键", "episode", strp("1"), strp("第1集"), intp(2023), "", false},
	}
	for _, c := range cases {
		got, ok := KeyFor(&lib, c.typ, c.tmdb, c.nm, c.year)
		if got != c.want || ok != c.wantOK {
			t.Errorf("%s: KeyFor = %q,%v want %q,%v", c.name, got, ok, c.want, c.wantOK)
		}
	}
	// 库 id 空按 0（与 readapi intVal 同口径）。
	got, ok := KeyFor(nil, "movie", strp("7"), nil, nil)
	if got != "lib0|movie|tmdb|7" || !ok {
		t.Errorf("lib nil: KeyFor = %q,%v", got, ok)
	}
	if got := RawKey(101); got != "__raw__|101" {
		t.Errorf("RawKey = %q", got)
	}
}

func TestNormalizeName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"狂飙", "狂飙"},
		{"The Shawshank Redemption", "theshawshankredemption"},
		{"  剧名 (2023", "剧名"},
		{"A-B_C.D", "abcd"},
		{"", ""},
	}
	for _, c := range cases {
		if got := NormalizeName(c.in); got != c.want {
			t.Errorf("NormalizeName(%q) = %q want %q", c.in, got, c.want)
		}
	}
}

// TestMemberLessFileDivergence 是文件分歧探针的纯函数版：A 有文件
// 无海报、B 无文件有海报——Member 没有文件字段，选主只看海报＞
// tmdb＞简介＞id 小，B 必胜；pickPrimary（文件优先）会选 A。
func TestMemberLessFileDivergence(t *testing.T) {
	a := Member{ID: 100, Poster: false, Tmdb: true, Overview: true} // A：有文件（不在比较里）、无海报
	b := Member{ID: 101, Poster: true, Tmdb: true, Overview: false} // B：无文件、有海报
	if !MemberLess(b, a) {
		t.Fatalf("MemberLess(B 海报, A 无海报) = false，want true（应选 101）")
	}
	if MemberLess(a, b) {
		t.Fatalf("MemberLess(A, B) = true，want false")
	}
	w, ok := SelectWinner([]Member{a, b})
	if !ok || w.ID != 101 {
		t.Fatalf("SelectWinner = %v,%v want id 101", w, ok)
	}
}

func TestMemberLessOrder(t *testing.T) {
	// 海报＞tmdb＞简介＞id 小，逐级验证。
	poster := Member{ID: 9, Poster: true}
	tmdb := Member{ID: 1, Tmdb: true}
	overview := Member{ID: 1, Overview: true}
	plain := Member{ID: 1}
	lowID := Member{ID: 1}
	highID := Member{ID: 2}
	for _, c := range []struct {
		a, b Member
		want bool
	}{
		{poster, tmdb, true},
		{tmdb, overview, true},
		{overview, plain, true},
		{lowID, highID, true},
		{highID, lowID, false},
	} {
		if got := MemberLess(c.a, c.b); got != c.want {
			t.Errorf("MemberLess(%+v, %+v) = %v want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestIsBound(t *testing.T) {
	cases := []struct {
		name     string
		tmdb     *string
		imdb     *string
		external *string
		want     bool
	}{
		{"tmdb", strp("278"), nil, nil, true},
		{"tmdb 空白不算", strp("  "), nil, nil, false},
		{"imdb", nil, strp("tt0111161"), nil, true},
		{"external douban", nil, nil, strp(`{"douban": "123"}`), true},
		{"external 空值不算", nil, nil, strp(`{"douban": ""}`), false},
		{"external 数字按 str 非空", nil, nil, strp(`{"tmdb": 278}`), true},
		{"external 坏 JSON", nil, nil, strp(`{oops`), false},
		{"全空", nil, nil, nil, false},
		{"external 非目标键", nil, nil, strp(`{"other": "x"}`), false},
	}
	for _, c := range cases {
		if got := IsBound(c.tmdb, c.imdb, c.external); got != c.want {
			t.Errorf("%s: IsBound = %v want %v", c.name, got, c.want)
		}
	}
}
