package libsettings

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 纯逻辑：片库 key 编解码。
func TestLibraryKeyRoundtrip(t *testing.T) {
	if got := LibraryKey(2); got != "library:2" {
		t.Fatalf("LibraryKey(2) = %q", got)
	}
	for _, tc := range []struct {
		key string
		id  int64
		ok  bool
	}{
		{"library:2", 2, true},
		{"library:123456", 123456, true},
		{"library:", 0, false},
		{"library:abc", 0, false},
		{"library:-1", 0, false},
		{"library:0", 0, false},
		{"continue_watching", 0, false},
		{"", 0, false},
	} {
		id, ok := ParseLibraryKey(tc.key)
		if id != tc.id || ok != tc.ok {
			t.Errorf("ParseLibraryKey(%q) = (%d, %v), want (%d, %v)",
				tc.key, id, ok, tc.id, tc.ok)
		}
	}
}

// 纯逻辑：canonical 排序（readapi Views 的 L4 库设序）。
func TestSortCanonical(t *testing.T) {
	// 全零：保持入参顺序。
	in := []LibraryRef{{ID: 5}, {ID: 3}, {ID: 9}}
	SortCanonical(in)
	if in[0].ID != 5 || in[1].ID != 3 || in[2].ID != 9 {
		t.Fatalf("all-zero order changed: %+v", in)
	}
	// 混合：非零者按 sort_order 在前（小者先），零者殿后按 id。
	in = []LibraryRef{
		{ID: 1, SortOrder: 0},
		{ID: 2, SortOrder: 5},
		{ID: 3, SortOrder: 3},
		{ID: 4, SortOrder: 0},
	}
	SortCanonical(in)
	want := []int64{3, 2, 1, 4}
	for i, id := range want {
		if in[i].ID != id {
			t.Fatalf("sorted[%d] = %d, want %d (%+v)", i, in[i].ID, id, in)
		}
	}
}
// 纯逻辑：有效设置取值。
func TestEffectivePref(t *testing.T) {
	prefs := []Pref{{Key: "library:2", Visible: false, Sort: 7}}
	if vis, srt := EffectivePref(prefs, "library:2", 3); vis || srt != 7 {
		t.Fatalf("stored pref = (%v, %d)", vis, srt)
	}
	if vis, srt := EffectivePref(prefs, "library:9", 3); !vis || srt != 3 {
		t.Fatalf("default pref = (%v, %d)", vis, srt)
	}
}

// 纯逻辑：sections 解析——新形态扁平数组直读；旧形态分主题
// 对象合并（片库并集、通用分区以当时 default_theme 那份为准）；
// 坏 JSON 按空清单。
func TestParseSections(t *testing.T) {
	flat := parseSections([]byte(
		`[{"key":"library:2","visible":false,"sort":3}]`), "film")
	if len(flat) != 1 || flat[0].Key != "library:2" || flat[0].Visible {
		t.Fatalf("flat = %+v", flat)
	}
	legacy := parseSections([]byte(`{
		"film":[{"key":"recently_updated","visible":true,"sort":0},
			{"key":"library:2","visible":false,"sort":5}],
		"anime":[{"key":"recently_updated","visible":false,"sort":0},
			{"key":"library:21","visible":false,"sort":1}]}`), "anime")
	byKey := map[string]Pref{}
	for _, p := range legacy {
		byKey[p.Key] = p
	}
	if len(legacy) != 3 {
		t.Fatalf("legacy merged = %+v", legacy)
	}
	// 用户当时默认动漫：recently_updated 以 anime 那份（隐藏）为准
	if byKey["recently_updated"].Visible {
		t.Fatalf("default theme pref must win: %+v", legacy)
	}
	// 两主题片库条目并集，隐藏都保留
	if byKey["library:2"].Visible || byKey["library:21"].Visible {
		t.Fatalf("library hides lost in merge: %+v", legacy)
	}
	if got := parseSections([]byte(`not json`), "film"); got != nil {
		t.Fatalf("bad json = %+v", got)
	}
	if got := parseSections(nil, "film"); got != nil {
		t.Fatalf("empty = %+v", got)
	}
}

// ---- 真库（MB_TEST_DATABASE_URL 门控） ----

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Load：表不存在 → Found=false 不报错；扁平数组与旧分主题
// 文档都读回合并清单。
func TestLoadSettings(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS user_library_settings`); err != nil {
		t.Fatal(err)
	}
	st, err := Load(ctx, pool, 42)
	if err != nil || st.Found {
		t.Fatalf("missing table Load = (%+v, %v)", st, err)
	}
	_, err = pool.Exec(ctx, `
		CREATE TABLE user_library_settings (
			user_id bigint PRIMARY KEY, default_theme text NOT NULL DEFAULT 'film',
			sections jsonb NOT NULL DEFAULT '[]'::jsonb,
			created_at timestamp NOT NULL DEFAULT now(),
			updated_at timestamp NOT NULL DEFAULT now());
		INSERT INTO user_library_settings (user_id, default_theme, sections)
		VALUES (42, 'anime', '{"anime":[{"key":"library:2","visible":false,"sort":3}]}'::jsonb),
			(43, 'film', '[{"key":"library:5","visible":true,"sort":1}]'::jsonb);`)
	if err != nil {
		t.Fatal(err)
	}
	st, err = Load(ctx, pool, 42)
	if err != nil || !st.Found || len(st.Prefs) != 1 ||
		st.Prefs[0].Key != "library:2" || st.Prefs[0].Visible || st.Prefs[0].Sort != 3 {
		t.Fatalf("legacy Load = (%+v, %v)", st, err)
	}
	st, err = Load(ctx, pool, 43)
	if err != nil || !st.Found || len(st.Prefs) != 1 || st.Prefs[0].Key != "library:5" {
		t.Fatalf("flat Load = (%+v, %v)", st, err)
	}
	st, err = Load(ctx, pool, 99)
	if err != nil || st.Found {
		t.Fatalf("no-row Load = (%+v, %v)", st, err)
	}
}
