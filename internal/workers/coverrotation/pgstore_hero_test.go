package coverrotation

// 真 PG 回归（MB_TEST_DATABASE_URL 门控，未设自动 skip）：hero 候选
// 查询（横图/海报/动态库 rank 序/两列口径）、指纹列幂等建列与
// SaveCover 指纹写回。

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

const heroPgSchema = `
	DROP TABLE IF EXISTS emby_dynamic_library_items;
	DROP TABLE IF EXISTS emby_items;
	DROP TABLE IF EXISTS emby_libraries;
	CREATE TABLE emby_libraries (
		id bigint PRIMARY KEY, guid text, name text,
		collection_type text, kind text, cover_path text,
		cover_template text, cover_title text, cover_subtitle text,
		cover_source text, cover_refresh_mode text,
		cover_auto_regen boolean);
	CREATE TABLE emby_items (
		id bigint PRIMARY KEY, library_id bigint,
		poster_path text, primary_image_url text,
		backdrop_path text, backdrop_image_url text,
		last_scraped_at timestamp);
	CREATE TABLE emby_dynamic_library_items (
		library_id bigint, item_id bigint, generation bigint, rank integer);
`

func heroTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, heroPgSchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

// TestPgEnsureSchemaAndSaveCoverFingerprint：EnsureSchema 幂等建列
// （旧表无列 → 建回；重复调用不报错）；SaveCover 写回指纹并返回旧
// cover_path；GetLibrary 读回指纹；空指纹写 NULL。
func TestPgEnsureSchemaAndSaveCoverFingerprint(t *testing.T) {
	ctx := context.Background()
	pool := heroTestPool(t)

	if _, err := pool.Exec(ctx, `INSERT INTO emby_libraries
		(id, guid, name, collection_type, kind, cover_template, cover_refresh_mode)
		VALUES (16, 'g16', '热门剧集', 'tvshows', 'normal', 'poster', 'daily')`); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	store := NewPgStore(pool)

	// 列还没建：EnsureSchema 第一次应建列，第二次应预检跳过且不报错。
	if present, err := dbx.ColumnsPresent(ctx, pool, "emby_libraries", []string{"cover_hero_fingerprint"}); err != nil || present {
		t.Fatalf("precondition: ColumnsPresent = %v, %v; want false", present, err)
	}
	if err := EnsureSchema(ctx, pool); err != nil {
		t.Fatalf("EnsureSchema #1: %v", err)
	}
	if err := EnsureSchema(ctx, pool); err != nil {
		t.Fatalf("EnsureSchema #2 (idempotent): %v", err)
	}
	if present, err := dbx.ColumnsPresent(ctx, pool, "emby_libraries", []string{"cover_hero_fingerprint"}); err != nil || !present {
		t.Fatalf("ColumnsPresent = %v, %v; want true", present, err)
	}

	// 新列为 NULL：读回 nil。
	lib, err := store.GetLibrary(ctx, 16)
	if err != nil || lib == nil {
		t.Fatalf("GetLibrary: lib=%v err=%v", lib, err)
	}
	if lib.CoverHeroFingerprint != nil {
		t.Fatalf("fresh row fingerprint = %q, want nil", *lib.CoverHeroFingerprint)
	}

	// SaveCover 写回指纹并返回旧 cover_path（期望旧值 = 读到的
	// NULL cover_path）。
	old, saved, err := store.SaveCover(ctx, 16, "library-covers/g16.aaaaaaaa.webp", "fp-first", nil)
	if err != nil || !saved {
		t.Fatalf("SaveCover #1: saved=%v err=%v", saved, err)
	}
	if old != "" {
		t.Fatalf("first SaveCover old = %q, want empty", old)
	}
	lib, err = store.GetLibrary(ctx, 16)
	if err != nil {
		t.Fatalf("GetLibrary after save: %v", err)
	}
	if strVal(lib.CoverPath) != "library-covers/g16.aaaaaaaa.webp" || strVal(lib.CoverSource) != SourceGenerated {
		t.Fatalf("cover_path/source = %q/%q", strVal(lib.CoverPath), strVal(lib.CoverSource))
	}
	if strVal(lib.CoverHeroFingerprint) != "fp-first" {
		t.Fatalf("fingerprint = %q, want fp-first", strVal(lib.CoverHeroFingerprint))
	}

	prev := "library-covers/g16.aaaaaaaa.webp"
	old, saved, err = store.SaveCover(ctx, 16, "library-covers/g16.bbbbbbbb.webp", "fp-second", &prev)
	if err != nil || !saved {
		t.Fatalf("SaveCover #2: saved=%v err=%v", saved, err)
	}
	if old != prev {
		t.Fatalf("second SaveCover old = %q, want previous cover path", old)
	}

	// 空指纹写 NULL。
	prev = "library-covers/g16.bbbbbbbb.webp"
	if _, saved, err := store.SaveCover(ctx, 16, "library-covers/g16.cccccccc.webp", "", &prev); err != nil || !saved {
		t.Fatalf("SaveCover with empty fingerprint: saved=%v err=%v", saved, err)
	}
	lib, _ = store.GetLibrary(ctx, 16)
	if lib.CoverHeroFingerprint != nil {
		t.Fatalf("empty fingerprint stored as %q, want NULL", *lib.CoverHeroFingerprint)
	}

	// 渲染窗口竞态：期望旧值已不是现值（管理员在窗口内换了封面）
	// → 0 行不写，现封面与来源原封不动。
	stale := "library-covers/g16.bbbbbbbb.webp"
	if _, saved, err := store.SaveCover(ctx, 16, "library-covers/g16.dddddddd.webp", "fp-stale", &stale); err != nil || saved {
		t.Fatalf("SaveCover with stale expectedOld: saved=%v err=%v, want saved=false", saved, err)
	}
	lib, _ = store.GetLibrary(ctx, 16)
	if strVal(lib.CoverPath) != "library-covers/g16.cccccccc.webp" {
		t.Fatalf("stale SaveCover overwrote cover_path = %q", strVal(lib.CoverPath))
	}

	// 窗口内手传同名封面：cover_path 与期望旧值相同、但来源已变
	// upload → 来源守卫挡下，绝不覆盖手传图。
	if _, err := pool.Exec(ctx, `UPDATE emby_libraries
		SET cover_source='upload' WHERE id=16`); err != nil {
		t.Fatalf("seed upload source: %v", err)
	}
	cur := "library-covers/g16.cccccccc.webp"
	if _, saved, err := store.SaveCover(ctx, 16, "library-covers/g16.eeeeeeee.webp", "fp-upload", &cur); err != nil || saved {
		t.Fatalf("SaveCover over manual upload: saved=%v err=%v, want saved=false", saved, err)
	}
	lib, _ = store.GetLibrary(ctx, 16)
	if strVal(lib.CoverPath) != cur || strVal(lib.CoverSource) != SourceUpload {
		t.Fatalf("manual upload clobbered: path=%q source=%q",
			strVal(lib.CoverPath), strVal(lib.CoverSource))
	}
}

// TestPgPickHeroCandidates：静态库按 last_scraped_at 倒序、两列口径
// （本地文件优先、其次 URL）、坏路径剔除；无横图回落海报；动态库按
// 当前代 rank 序。
func TestPgPickHeroCandidates(t *testing.T) {
	ctx := context.Background()
	pool := heroTestPool(t)
	dir := t.TempDir()

	// 可用的本地图片文件。
	fileA := filepath.Join(dir, "a.jpg")
	fileB := filepath.Join(dir, "b.jpg")
	posterA := filepath.Join(dir, "posterA.jpg")
	posterB := filepath.Join(dir, "posterB.jpg")
	for _, p := range []string{fileA, fileB, posterA, posterB} {
		if err := os.WriteFile(p, []byte("img"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	missing := filepath.Join(dir, "missing.jpg")

	now := time.Now()
	ts := func(minutesAgo int) time.Time { return now.Add(-time.Duration(minutesAgo) * time.Minute) }

	// 静态库 16：有横图。item 2 最新（backdrop_path 本地可用，优先于 URL）；
	// item 1（backdrop_path 是坏路径 → 取 URL）；item 3 无任何横图
	// （不参与）；item 4 只有海报（无横图库才回落）。
	for _, q := range []string{
		`INSERT INTO emby_libraries (id, guid, name, kind, cover_template, cover_refresh_mode) VALUES
			(16, 'g16', '热门剧集', 'normal', 'poster', 'daily'),
			(17, 'g17', '本周热门剧集', 'normal', 'poster', 'daily'),
			(30, 'g30', '动态库', 'dynamic', 'poster', 'daily')`,
		`INSERT INTO emby_items (id, library_id, poster_path, primary_image_url, backdrop_path, backdrop_image_url, last_scraped_at) VALUES
			(1, 16, NULL, NULL, '` + missing + `', 'https://img.example/1.jpg', '` + ts(2).Format(time.RFC3339) + `'),
			(2, 16, NULL, NULL, '` + fileA + `', 'https://img.example/2.jpg', '` + ts(1).Format(time.RFC3339) + `'),
			(3, 16, '` + posterA + `', NULL, NULL, NULL, '` + ts(3).Format(time.RFC3339) + `'),
			(4, 17, '` + posterA + `', NULL, NULL, NULL, '` + ts(1).Format(time.RFC3339) + `'),
			(5, 17, NULL, 'https://img.example/poster5.jpg', NULL, NULL, '` + ts(5).Format(time.RFC3339) + `'),
			(6, 17, '` + posterB + `', NULL, NULL, NULL, '` + ts(2).Format(time.RFC3339) + `'),
			(101, 30, NULL, NULL, '` + fileA + `', NULL, '` + ts(9).Format(time.RFC3339) + `'),
			(102, 30, NULL, NULL, NULL, 'https://img.example/102.jpg', '` + ts(1).Format(time.RFC3339) + `'),
			(103, 30, NULL, NULL, '` + fileB + `', NULL, '` + ts(1).Format(time.RFC3339) + `')`,
		`INSERT INTO emby_dynamic_library_items (library_id, item_id, generation, rank) VALUES
			(30, 101, 2, 0),
			(30, 102, 2, 1),
			(30, 103, 1, 0)`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	store := NewPgStore(pool)

	// ---- 静态库 16：横图候选按 last_scraped_at 倒序（item 2 最新）----
	lib16 := Library{ID: 16, Kind: sp("normal")}
	cands, err := store.PickHeroCandidates(ctx, lib16, 10)
	if err != nil {
		t.Fatalf("PickHeroCandidates(16): %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("lib16 candidates = %+v, want 2 (items 2 then 1)", cands)
	}
	if cands[0].ItemID != 2 || cands[0].Source != fileA || cands[0].Kind != HeroKindBackdrop {
		t.Fatalf("lib16[0] = %+v, want item 2 local backdrop %q", cands[0], fileA)
	}
	if cands[1].ItemID != 1 || cands[1].Source != "https://img.example/1.jpg" || cands[1].Kind != HeroKindBackdrop {
		t.Fatalf("lib16[1] = %+v, want item 1 URL backdrop", cands[1])
	}
	// 旧口子 PickBackdrop 取首个可用横图（与候选首项一致）。
	if bd, err := store.PickBackdrop(ctx, lib16); err != nil || bd != fileA {
		t.Fatalf("PickBackdrop(16) = %q, %v; want %q", bd, err, fileA)
	}
	// 旧口子 PickPosters 仍按 last_scraped_at 倒序取海报（含 item 3 海报）。
	posters, err := store.PickPosters(ctx, lib16, 3)
	if err != nil || len(posters) != 1 || posters[0] != posterA {
		t.Fatalf("PickPosters(16) = %v, %v; want [%s]", posters, err, posterA)
	}

	// ---- 静态库 17：无横图 → 回落海报候选（item 4 → item 6 → item 5 按时间倒序）----
	lib17 := Library{ID: 17, Kind: sp("normal")}
	cands, err = store.PickHeroCandidates(ctx, lib17, 10)
	if err != nil {
		t.Fatalf("PickHeroCandidates(17): %v", err)
	}
	if len(cands) != 3 {
		t.Fatalf("lib17 candidates = %+v, want 3 poster fallbacks", cands)
	}
	want17 := []struct {
		item int64
		src  string
	}{
		{4, posterA}, {6, posterB}, {5, "https://img.example/poster5.jpg"},
	}
	for i, w := range want17 {
		if cands[i].ItemID != w.item || cands[i].Source != w.src || cands[i].Kind != HeroKindPoster {
			t.Errorf("lib17[%d] = %+v, want item %d %s %q", i, cands[i], w.item, HeroKindPoster, w.src)
		}
	}
	if bd, err := store.PickBackdrop(ctx, lib17); err != nil || bd != "" {
		t.Fatalf("PickBackdrop(17) = %q, %v; want empty (no backdrops)", bd, err)
	}

	// ---- 动态库 30：当前代（gen 2）按 rank 序，不混入旧代 ----
	lib30 := Library{ID: 30, Kind: sp("dynamic")}
	cands, err = store.PickHeroCandidates(ctx, lib30, 10)
	if err != nil {
		t.Fatalf("PickHeroCandidates(30): %v", err)
	}
	if len(cands) != 2 || cands[0].ItemID != 101 || cands[1].ItemID != 102 {
		t.Fatalf("lib30 candidates = %+v, want rank order items 101,102 (gen 2 only)", cands)
	}
	if cands[0].Source != fileA || cands[1].Source != "https://img.example/102.jpg" ||
		cands[0].Kind != HeroKindBackdrop || cands[1].Kind != HeroKindBackdrop {
		t.Fatalf("lib30 sources/kinds = %+v", cands)
	}
	// 候选 limit 生效（窗口截断）。
	small, err := store.PickHeroCandidates(ctx, lib30, 1)
	if err != nil || len(small) != 1 || small[0].ItemID != 101 {
		t.Fatalf("lib30 limit=1 = %+v, %v; want only item 101", small, err)
	}
}

// TestPgPickCandidatesTieBreakByID：静态库 last_scraped_at 并列、动态库
// rank 并列时，排序以 id ASC 二级兜底，结果稳定不再抖动（hero 首选
// 与指纹跟着排序变化）。
func TestPgPickCandidatesTieBreakByID(t *testing.T) {
	ctx := context.Background()
	pool := heroTestPool(t)
	dir := t.TempDir()
	for _, name := range []string{"t301.jpg", "t302.jpg", "t303.jpg", "p501.jpg", "p502.jpg"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("img"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 插入顺序故意逆 id，且时间/rank 完全相同。
	same := time.Now().Add(-time.Hour).Format(time.RFC3339)
	stmts := []string{
		`INSERT INTO emby_libraries (id, guid, name, kind, cover_template, cover_refresh_mode) VALUES
			(40, 'g40', '静态并列横图', 'normal', 'poster', 'daily'),
			(41, 'g41', '动态并列 rank', 'dynamic', 'poster', 'daily'),
			(42, 'g42', '静态并列海报', 'normal', 'poster', 'daily')`,
		`INSERT INTO emby_items (id, library_id, poster_path, primary_image_url, backdrop_path, backdrop_image_url, last_scraped_at) VALUES
			(303, 40, NULL, NULL, '` + filepath.Join(dir, "t303.jpg") + `', NULL, '` + same + `'),
			(301, 40, NULL, NULL, '` + filepath.Join(dir, "t301.jpg") + `', NULL, '` + same + `'),
			(302, 40, NULL, NULL, '` + filepath.Join(dir, "t302.jpg") + `', NULL, '` + same + `'),
			(403, 41, NULL, NULL, '` + filepath.Join(dir, "t303.jpg") + `', NULL, '` + same + `'),
			(401, 41, NULL, NULL, '` + filepath.Join(dir, "t301.jpg") + `', NULL, '` + same + `'),
			(402, 41, NULL, NULL, '` + filepath.Join(dir, "t302.jpg") + `', NULL, '` + same + `'),
			(502, 42, '` + filepath.Join(dir, "p502.jpg") + `', NULL, NULL, NULL, '` + same + `'),
			(501, 42, '` + filepath.Join(dir, "p501.jpg") + `', NULL, NULL, NULL, '` + same + `')`,
		`INSERT INTO emby_dynamic_library_items (library_id, item_id, generation, rank) VALUES
			(41, 403, 1, 0), (41, 401, 1, 0), (41, 402, 1, 0)`,
	}
	for _, q := range stmts {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	store := NewPgStore(pool)

	// 静态库 40：横图候选按 id ASC 兜底 → 301,302,303（与插入顺序无关）。
	cands, err := store.PickBackdropCandidates(ctx, Library{ID: 40, Kind: sp("normal")}, 10)
	if err != nil {
		t.Fatalf("PickBackdropCandidates(40): %v", err)
	}
	if len(cands) != 3 || cands[0].ItemID != 301 || cands[1].ItemID != 302 || cands[2].ItemID != 303 {
		t.Fatalf("static tie-break order = %+v, want item ids 301,302,303", cands)
	}
	// 动态库 41：rank 并列时按 id ASC 兜底 → 401,402,403。
	cands, err = store.PickBackdropCandidates(ctx, Library{ID: 41, Kind: sp("dynamic")}, 10)
	if err != nil {
		t.Fatalf("PickBackdropCandidates(41): %v", err)
	}
	if len(cands) != 3 || cands[0].ItemID != 401 || cands[1].ItemID != 402 || cands[2].ItemID != 403 {
		t.Fatalf("dynamic tie-break order = %+v, want item ids 401,402,403", cands)
	}
	// 静态库 42：海报候选（PickPosterCandidates）同样 id ASC 兜底 → 501,502。
	pc, err := store.PickPosterCandidates(ctx, Library{ID: 42, Kind: sp("normal")}, 10)
	if err != nil {
		t.Fatalf("PickPosterCandidates(42): %v", err)
	}
	if len(pc) != 2 || pc[0].ItemID != 501 || pc[1].ItemID != 502 {
		t.Fatalf("poster tie-break order = %+v, want item ids 501,502", pc)
	}
}
