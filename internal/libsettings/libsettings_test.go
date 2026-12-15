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

// 纯逻辑：分区主题归属与有效设置取值。
func TestSectionInThemeAndEffectivePref(t *testing.T) {
	if !SectionInTheme("recently_updated", "anime") ||
		!SectionInTheme("recently_updated", "film") {
		t.Fatal("generic sections belong to both themes")
	}
	// continue_watching 已删（2026-12-15 盘点）：不再是通用分区
	if SectionInTheme("continue_watching", "anime") {
		t.Fatal("continue_watching must not be a generic section anymore")
	}
	if SectionInTheme("some_custom_section", "anime") ||
		!SectionInTheme("some_custom_section", "film") {
		t.Fatal("custom sections belong to film only")
	}
	prefs := []Pref{{Key: "library:2", Visible: false, Sort: 7}}
	if vis, srt := EffectivePref(prefs, "library:2", 3); vis || srt != 7 {
		t.Fatalf("stored pref = (%v, %d)", vis, srt)
	}
	if vis, srt := EffectivePref(prefs, "library:9", 3); !vis || srt != 3 {
		t.Fatalf("default pref = (%v, %d)", vis, srt)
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

// Load：表不存在 → Found=false 不报错；有行 → 主题与 Doc 读回；
// 非法主题回落 film。
func TestLoadSettings(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS user_library_settings`); err != nil {
		t.Fatal(err)
	}
	st, err := Load(ctx, pool, 42)
	if err != nil || st.Found || st.DefaultTheme != "film" {
		t.Fatalf("missing table Load = (%+v, %v)", st, err)
	}
	_, err = pool.Exec(ctx, `
		CREATE TABLE user_library_settings (
			user_id bigint PRIMARY KEY, default_theme text NOT NULL DEFAULT 'film',
			sections jsonb NOT NULL DEFAULT '{}'::jsonb,
			created_at timestamp NOT NULL DEFAULT now(),
			updated_at timestamp NOT NULL DEFAULT now());
		INSERT INTO user_library_settings (user_id, default_theme, sections)
		VALUES (42, 'anime', '{"anime":[{"key":"library:2","visible":false,"sort":3}]}'::jsonb),
			(43, 'bogus', '{}'::jsonb);`)
	if err != nil {
		t.Fatal(err)
	}
	st, err = Load(ctx, pool, 42)
	if err != nil || !st.Found || st.DefaultTheme != "anime" {
		t.Fatalf("Load = (%+v, %v)", st, err)
	}
	prefs := st.Doc["anime"]
	if len(prefs) != 1 || prefs[0].Key != "library:2" || prefs[0].Visible || prefs[0].Sort != 3 {
		t.Fatalf("doc = %+v", st.Doc)
	}
	st, err = Load(ctx, pool, 43)
	if err != nil || !st.Found || st.DefaultTheme != "film" {
		t.Fatalf("bogus theme Load = (%+v, %v)", st, err)
	}
	st, err = Load(ctx, pool, 99)
	if err != nil || st.Found {
		t.Fatalf("no-row Load = (%+v, %v)", st, err)
	}
}

// Classifier：本地库按自有条目占比、动态库按当前代成员占比、
// virtual/空库归影视；阈值 50% 含界判动漫。
func TestClassifierThemes(t *testing.T) {
	pool := testPool(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS emby_items, emby_item_facets, emby_dynamic_library_items CASCADE;
		CREATE TABLE emby_items (id bigint PRIMARY KEY, library_id bigint,
			item_type text, deleted_at timestamp);
		CREATE TABLE emby_item_facets (id bigserial PRIMARY KEY,
			item_id bigint, kind text, value text);
		CREATE TABLE emby_dynamic_library_items (id bigserial PRIMARY KEY,
			library_id bigint, item_id bigint, generation bigint);
		INSERT INTO emby_items (id, library_id, item_type) VALUES
			(1, 1, 'series'), (2, 1, 'series'), (3, 1, 'series'), (4, 1, 'series'),
			(5, 2, 'series'), (6, 2, 'series'), (7, 2, 'series'), (8, 2, 'series'),
			(9, 3, 'movie'), (10, 3, 'movie'), (11, 3, 'movie'),
			(12, 6, 'movie');
		INSERT INTO emby_item_facets (item_id, kind, value) VALUES
			(1, 'genre', '动画'), (2, 'genre', 'Animation'),
			(3, 'genre', '剧情'), (4, 'genre', '剧情'),
			(5, 'genre', '动画'), (6, 'genre', '剧情'),
			(7, 'genre', '剧情'), (8, 'genre', '剧情'),
			(9, 'genre', '动画'), (10, 'genre', '动画'), (11, 'genre', 'Anime'),
			(12, 'genre', '剧情');
		INSERT INTO emby_dynamic_library_items (library_id, item_id, generation)
		VALUES (3, 9, 2), (3, 10, 2), (3, 11, 2), (3, 12, 1);`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	var c Classifier
	got, err := c.Themes(ctx, pool, []LibraryRef{
		{ID: 1, Kind: "local"},                  // 2/4 = 50% → anime（含界）
		{ID: 2, Kind: "local"},                  // 1/4 → film
		{ID: 3, Kind: "dynamic"},                // 当前代 3/3 动画 → anime
		{ID: 4, Kind: "local", IsVirtual: true}, // virtual → film
		{ID: 5, Kind: "local"},                  // 空库 → film
	})
	if err != nil {
		t.Fatalf("Themes: %v", err)
	}
	want := map[int64]string{1: "anime", 2: "film", 3: "anime", 4: "film", 5: "film"}
	for id, theme := range want {
		if got[id] != theme {
			t.Errorf("library %d = %q, want %q", id, got[id], theme)
		}
	}
	// 软删条目不计：把库 1 的两部动画剧软删后占比变 0 → film
	// （新分类器实例，避开进程内缓存）。
	if _, err := pool.Exec(ctx,
		`UPDATE emby_items SET deleted_at = now() WHERE id IN (1, 2)`); err != nil {
		t.Fatal(err)
	}
	var c2 Classifier
	got, err = c2.Themes(ctx, pool, []LibraryRef{{ID: 1, Kind: "local"}})
	if err != nil {
		t.Fatalf("Themes after soft delete: %v", err)
	}
	if got[1] != "film" {
		t.Fatalf("soft-deleted anime items still counted: %q", got[1])
	}
}
