package proto

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// 本文件的单测只覆盖 S2 的纯函数口径（端点级行为由
// tools/proto-parity 的 s2 对拍用例逐字段核验）。

func TestNormalizeIncludeTypes(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		{"", []string{}},
		{"Intro", []string{"intro"}},
		{"intro,outro", []string{"intro", "outro"}},
		{" Intro , Credits ", []string{"intro"}}, // Credits 不在 _TYPE_IN 接受集
		{"IntroStart", []string{}},
		{"Bogus", []string{}},
		{"intro,Intro,INTRO", []string{"intro"}},
		{"commercial,preview,recap", []string{"commercial", "preview", "recap"}},
	}
	for _, c := range cases {
		if got := normalizeIncludeTypes(c.raw); !reflect.DeepEqual(got, c.want) {
			t.Errorf("normalizeIncludeTypes(%q) = %v, want %v", c.raw, got, c.want)
		}
	}
}

func TestGUIDOf(t *testing.T) {
	// 期望值由 Python hashlib.md5("kind:name".encode()).hexdigest() 生成。
	if got := guidOf("Genre", "动作"); got != "8c39ada87693009a70c1c858bf201819" {
		t.Errorf("guidOf Genre = %s", got)
	}
	if got := guidOf("Year", "2024"); got != "414a583fad670d52f77dd082ffd2bd41" {
		t.Errorf("guidOf Year = %s", got)
	}
}

func TestPyFloatMarshal(t *testing.T) {
	for v, want := range map[pyFloat]string{0: "0.0", 1.5: "1.5", 100: "100.0"} {
		b, err := json.Marshal(v)
		if err != nil || string(b) != want {
			t.Errorf("pyFloat(%v) = %s, %v; want %s", float64(v), b, err, want)
		}
	}
}

func TestQInt(t *testing.T) {
	mk := func(q string) *http.Request {
		r, _ := http.NewRequest("GET", "/x?"+q, nil)
		return r
	}
	if got := qint(mk(""), "Limit", 12, 1, 200); got != 12 {
		t.Errorf("missing = %d", got)
	}
	if got := qint(mk("Limit=abc"), "Limit", 12, 1, 200); got != 12 {
		t.Errorf("junk = %d", got)
	}
	if got := qint(mk("Limit=0"), "Limit", 12, 1, 200); got != 1 {
		t.Errorf("clamp lo = %d", got)
	}
	if got := qint(mk("Limit=9999"), "Limit", 12, 1, 200); got != 200 {
		t.Errorf("clamp hi = %d", got)
	}
	if got := qint(mk("Limit=%2050%20"), "Limit", 12, 1, 200); got != 50 {
		t.Errorf("spaces = %d", got)
	}
	if got := qint(mk("Limit=-5"), "Limit", 5000, 0, 5000); got != 0 {
		t.Errorf("negative clamp = %d", got)
	}
}

func TestPyIntVariants(t *testing.T) {
	if pyInt(nil) != 0 || pyInt(float64(3.9)) != 3 || pyInt("42") != 42 || pyInt("x") != 0 || pyInt(true) != 1 {
		t.Error("pyInt mismatch")
	}
	if pyStr(nil) != "" || pyStr("a") != "a" || pyStr(float64(7)) != "7" {
		t.Error("pyStr mismatch")
	}
	if v, ok := pyIntOK(nil); !ok || v != 0 {
		t.Error("pyIntOK nil")
	}
	if _, ok := pyIntOK("abc"); ok {
		t.Error("pyIntOK junk should fail")
	}
	if v, ok := pyIntOrOK(nil, 1); !ok || v != 1 {
		t.Error("pyIntOrOK nil")
	}
	if v, ok := pyIntOrOK(float64(0), 1); !ok || v != 1 {
		t.Error("pyIntOrOK zero -> def")
	}
	if v, ok := pyIntOrOK("0", 1); !ok || v != 0 {
		t.Error("pyIntOrOK string zero is truthy")
	}
	if _, ok := pyIntOrOK("abc", 1); ok {
		t.Error("pyIntOrOK junk should fail")
	}
	if _, ok := pyIntStrict(nil); ok {
		t.Error("pyIntStrict nil should fail")
	}
}

func TestNormalizeGroupEntries(t *testing.T) {
	in := []any{
		map[string]any{"id": "g1", "name": "DVD 顺序", "type": "DVD", "episode_count": float64(3)},
		map[string]any{"id": "", "name": "skip"},
		"junk",
		map[string]any{"id": "g2"},
	}
	got := normalizeGroupEntries(in)
	want := []episodeGroupEntry{
		{ID: "g1", Name: "DVD 顺序", Type: "DVD", EpisodeCount: 3},
		{ID: "g2", Name: "", Type: "", EpisodeCount: 0},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("normalizeGroupEntries = %+v, want %+v", got, want)
	}
}

func TestBuildMissing(t *testing.T) {
	series := &readapi.Item{GUID: "guid-s1", Name: strPtr("剧一")}
	expected := map[int]map[int]bool{1: {1: true, 2: true, 3: true}}
	local := map[int]map[int]bool{1: {1: true}}
	got := buildMissing(series, []int{1}, expected, local, "tmdb")
	if got.Source != "tmdb" || got.TotalMissing != 2 || len(got.Seasons) != 1 ||
		got.Seasons[0].ExpectedCount != 3 || got.Seasons[0].HaveCount != 1 ||
		!reflect.DeepEqual(got.Seasons[0].Missing, []int{2, 3}) {
		t.Errorf("buildMissing = %+v", got)
	}
	empty := buildMissing(series, nil, nil, local, "none")
	if len(empty.Seasons) != 0 || empty.TotalMissing != 0 || empty.Source != "none" {
		t.Errorf("buildMissing none = %+v", empty)
	}
}

func strPtr(s string) *string { return &s }
