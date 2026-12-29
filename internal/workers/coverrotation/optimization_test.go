package coverrotation

// optimization_test.go —— 2026-12-29 方案 B 回归：
//   - 拼贴固定框架图层缓存（命中复用、键变更失效、容量上限、并发安全、
//     框架像素跨渲染逐字节一致）；
//   - hero 指纹一致跳过（不写新文件、不改 cover_path、不动 mtime）、
//     指纹变化/封面文件丢失/标题变化重绘；
//   - 同轮批量去重（多库撞同一条目顺延）与极端小库回落；
//   - 手动强制生成（RenderCoverCustom）不受跳过逻辑影响。

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/draw"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordingRenderer 是记录每次 RenderCoverWithHero 所收 hero 的假渲染器
// （并发安全，供同轮去重/跳过用例断言）。
type recordingRenderer struct {
	mu     sync.Mutex
	nilFor map[int64]bool
	calls  map[int64][]HeroCandidate
	orders []int64
}

func (r *recordingRenderer) RenderCover(_ context.Context, _ Store, lib Library) ([]byte, error) {
	return []byte("webp-bytes"), nil
}

func (r *recordingRenderer) RenderCoverWithHero(_ context.Context, _ Store, lib Library, hero HeroCandidate) ([]byte, HeroCandidate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.calls == nil {
		r.calls = map[int64][]HeroCandidate{}
	}
	r.calls[lib.ID] = append(r.calls[lib.ID], hero)
	r.orders = append(r.orders, lib.ID)
	if r.nilFor[lib.ID] {
		return nil, HeroCandidate{}, nil
	}
	return []byte("webp-bytes"), hero, nil
}

func (r *recordingRenderer) HeroFingerprint(lib Library, hero HeroCandidate) string {
	return fmt.Sprintf("fp|%d|%s|%s|%s|%d|%s",
		lib.ID, strVal(lib.CoverTemplate), strVal(lib.CoverTitle), strVal(lib.CoverSubtitle),
		hero.ItemID, normalizeHeroSource(hero.Source))
}

func (r *recordingRenderer) lastHero(id int64) (HeroCandidate, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.calls[id]
	if len(c) == 0 {
		return HeroCandidate{}, false
	}
	return c[len(c)-1], true
}

func (r *recordingRenderer) count(id int64) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls[id])
}

// writeCoverDummy 在 imageDir 下写一个已存在的生成封面文件，返回其
// 相对路径（library-covers/<guid>.<ver>.webp）。
func writeCoverDummy(t *testing.T, imageDir, guid, ver, content string) string {
	t.Helper()
	rel := "library-covers/" + guid + "." + ver + ".webp"
	p := filepath.Join(imageDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return rel
}

// listCoverFiles 列出 imageDir/library-covers 下的文件名。
func listCoverFiles(t *testing.T, imageDir string) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(imageDir, "library-covers"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

// testConfigWithImageDir 是 testConfig 的 ImageDir 指定版。
func testConfigWithImageDir(t *testing.T, imageDir string) Config {
	t.Helper()
	cfg := testConfig(t)
	cfg.ImageDir = imageDir
	return cfg
}

// ---- 框架缓存 ----

// TestCollageFrameCacheHitAndStablePixels：同库同标题二次渲染命中框架
// 缓存（只画一次文字/蒙版），两次封面解码像素逐字节一致。
func TestCollageFrameCacheHitAndStablePixels(t *testing.T) {
	dir := t.TempDir()
	store := collageTestStore(t, dir, 7)
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: repoFontDir(t)})
	ct := "tvshows"
	lib := Library{ID: 7, GUID: "g7", Name: "热门剧集", CollectionType: &ct,
		CoverTemplate: sp("poster"), CoverTitle: sp("{library}")}
	hero := HeroCandidate{ItemID: 11, Kind: HeroKindBackdrop, Source: store.backdrop[7]}

	data1, used1, err := fr.RenderCoverWithHero(context.Background(), store, lib, hero)
	if err != nil || data1 == nil {
		t.Fatalf("first render: data=%v err=%v", data1 != nil, err)
	}
	if used1 != hero {
		t.Fatalf("used hero = %+v, want %+v", used1, hero)
	}
	hits, misses := fr.frameCache().stats()
	if misses != 1 || hits != 0 {
		t.Fatalf("after first render hits=%d misses=%d, want 0/1", hits, misses)
	}
	fg1 := fr.collageForeground(lib.frameOwner(), "热门剧集")

	data2, _, err := fr.RenderCoverWithHero(context.Background(), store, lib, hero)
	if err != nil || data2 == nil {
		t.Fatalf("second render: data=%v err=%v", data2 != nil, err)
	}
	hits, misses = fr.frameCache().stats()
	if hits < 2 || misses != 1 {
		t.Fatalf("after second render hits=%d misses=%d, want hits>=2 misses=1", hits, misses)
	}
	fg2 := fr.collageForeground(lib.frameOwner(), "热门剧集")
	if fg1 != fg2 {
		t.Fatal("second render did not reuse the cached frame image")
	}
	// 两次出图解码后逐像素一致。
	img1 := decodeCover(t, data1)
	img2 := decodeCover(t, data2)
	b1 := rgbaBytes(img1)
	b2 := rgbaBytes(img2)
	if !bytes.Equal(b1, b2) {
		t.Fatal("frame-cached render pixels differ between two identical renders")
	}
	// 框架像素与不走缓存的匿名渲染（另一渲染器自己建）一致：证明缓存
	// 没有改变任何框架像素。
	frBare := NewFileRenderer(Config{ImageDir: dir, FontDir: repoFontDir(t)})
	dataBare, _, err := frBare.RenderCoverWithHero(context.Background(), store, lib, hero)
	if err != nil || dataBare == nil {
		t.Fatalf("bare render failed: %v", err)
	}
	if !bytes.Equal(b1, rgbaBytes(decodeCover(t, dataBare))) {
		t.Fatal("cached frame render differs from a fresh renderer's output")
	}
}

// TestCollageFrameCacheKeyInvalidation：库标识、标题、字体版本任一变化
// 都必须换键失效（缓存未命中并重画文字层）。
func TestCollageFrameCacheKeyInvalidation(t *testing.T) {
	dir := t.TempDir()
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: repoFontDir(t)})

	k1, _ := fr.collageFrameKeyFor("guid:a", "热门剧集")
	k2, _ := fr.collageFrameKeyFor("guid:b", "热门剧集")
	if k1 == k2 {
		t.Fatal("different library owner must yield different frame key")
	}
	k3, _ := fr.collageFrameKeyFor("guid:a", "本周热门剧集")
	if k1 == k3 {
		t.Fatal("different rendered title must yield different frame key")
	}
	if k1.word != "Drama" || k3.word != "Drama" {
		t.Fatalf("word derivation = %q/%q, want Drama", k1.word, k3.word)
	}
	if k1.cx != collageTextCX {
		t.Fatalf("key cx = %d, want %d", k1.cx, collageTextCX)
	}
	if !strings.Contains(k1.ver, coverRenderVersion) {
		t.Fatalf("key ver = %q must include %q", k1.ver, coverRenderVersion)
	}

	owner := "guid:a"
	fg := fr.collageForeground(owner, "热门剧集")
	// 同键命中同一对象。
	if again := fr.collageForeground(owner, "热门剧集"); again != fg {
		t.Fatal("same key must hit cache")
	}
	// 标题变了 → 新对象。
	if other := fr.collageForeground(owner, "本周热门剧集"); other == fg {
		t.Fatal("changed title must miss cache and build a new frame")
	}
	// 库标识变了 → 新对象。
	if other := fr.collageForeground("guid:b", "热门剧集"); other == fg {
		t.Fatal("changed library owner must miss cache and build a new frame")
	}
	// 字体版本变了 → 新对象（模拟字体文件被替换后的版本串变化）。
	fr.fonts.mu.Lock()
	fr.fonts.version += "|replaced"
	fr.fonts.mu.Unlock()
	if other := fr.collageForeground(owner, "热门剧集"); other == fg {
		t.Fatal("changed font version must miss cache and build a new frame")
	}
}

// TestCollageFrameCacheCapacityAndConcurrency：容量上限按最早插入淘汰，
// 并发读写不 data race、不越上限。
func TestCollageFrameCacheCapacityAndConcurrency(t *testing.T) {
	entrySize := int64(CanvasW * CanvasH * 4)
	c := newCollageFrameCache(2 * entrySize)
	k1 := collageFrameKey{owner: "one", title: "t"}
	k2 := collageFrameKey{owner: "two", title: "t"}
	k3 := collageFrameKey{owner: "three", title: "t"}
	c.put(k1, image.NewRGBA(image.Rect(0, 0, CanvasW, CanvasH)))
	c.put(k2, image.NewRGBA(image.Rect(0, 0, CanvasW, CanvasH)))
	if c.get(k1) == nil || c.get(k2) == nil {
		t.Fatal("both entries should fit within capacity")
	}
	c.put(k3, image.NewRGBA(image.Rect(0, 0, CanvasW, CanvasH)))
	if c.get(k1) != nil {
		t.Fatal("oldest entry should be evicted once capacity is exceeded")
	}
	if c.get(k2) == nil || c.get(k3) == nil {
		t.Fatal("newer entries should remain after eviction")
	}
	if c.bytes > 2*entrySize {
		t.Fatalf("cache bytes = %d exceeds cap %d", c.bytes, 2*entrySize)
	}
	// 单项比上限还大：不缓存但返回原图。
	small := newCollageFrameCache(1)
	bigKey := collageFrameKey{owner: "big"}
	big := image.NewRGBA(image.Rect(0, 0, CanvasW, CanvasH))
	if got := small.put(bigKey, big); got != big {
		t.Fatal("oversized entry must be returned as-is")
	}

	// 并发读写。
	cc := newCollageFrameCache(3 * 1024) // 每项 16×16×4 = 1024 字节，上限 3 项
	var wg sync.WaitGroup
	keys := []collageFrameKey{{owner: "a"}, {owner: "b"}, {owner: "c"}, {owner: "d"}, {owner: "e"}, {owner: "f"}}
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				k := keys[(g+i)%len(keys)]
				if cc.get(k) == nil {
					cc.put(k, image.NewRGBA(image.Rect(0, 0, 16, 16)))
				}
			}
		}(g)
	}
	wg.Wait()
	cc.mu.Lock()
	n := len(cc.items)
	used := cc.bytes
	cc.mu.Unlock()
	if n > 3 || used > 3*1024 {
		t.Fatalf("concurrent cache grew past bounds: items=%d bytes=%d", n, used)
	}
}

// rgbaBytes 把任意解码图转成 *image.RGBA 的原始像素字节（逐字节比对用）。
func rgbaBytes(img image.Image) []byte {
	b := img.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(out, out.Bounds(), img, b.Min, draw.Src)
	return out.Pix
}

// ---- 指纹跳过与重绘 ----

func TestRotationSkipAndRedrawByFingerprint(t *testing.T) {
	dir := t.TempDir()
	coverRel := writeCoverDummy(t, dir, "g16", "00000001", "old-cover")
	lib := Library{
		ID: 16, GUID: "g16", Name: "热门剧集",
		CoverTemplate: sp("collage"), CoverTitle: sp("{library}"),
		CoverRefreshMode: sp("daily"),
		CoverPath:        sp(coverRel), CoverSource: sp("generated"),
	}
	hero := HeroCandidate{ItemID: 101, Kind: HeroKindBackdrop, Source: "/covers/hp.jpg"}
	rr := &recordingRenderer{}
	store := &fakeStore{
		lastRun: "2026-11-30",
		libs:    []Library{lib},
		heroes:  map[int64][]HeroCandidate{16: {hero}},
	}
	// 预置“上次成功出图”的指纹：与本轮候选一致。
	fp := rr.HeroFingerprint(lib, hero)
	store.libs[0].CoverHeroFingerprint = sp(fp)
	store.libs[0].CoverPath = sp(coverRel)

	r := New(testConfigWithImageDir(t, dir), store, rr, slog.Default())
	now := time.Date(2026, 12, 1, 6, 0, 0, 0, time.Local)

	// 轮 1：指纹一致 + 文件在 → skipped，不渲染、不写文件、不 SaveCover。
	coverBefore, _ := os.Stat(filepath.Join(dir, filepath.FromSlash(coverRel)))
	res, err := r.RunBatch(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != 1 || res.Rendered != 0 || res.Failed != 0 {
		t.Fatalf("res = %+v, want skipped=1 rendered=0 failed=0", res)
	}
	if rr.count(16) != 0 {
		t.Fatalf("renderer called %d times, want 0 on fingerprint skip", rr.count(16))
	}
	if len(store.saved) != 0 {
		t.Fatalf("SaveCover called on skip: %v", store.saved)
	}
	if got := strVal(store.libs[0].CoverPath); got != coverRel {
		t.Fatalf("cover_path changed on skip: %q", got)
	}
	if got := filesInDir(t, filepath.Join(dir, "library-covers")); len(got) != 1 || got[0] != filepath.Base(coverRel) {
		t.Fatalf("new files written on skip: %v", got)
	}
	coverAfter, _ := os.Stat(filepath.Join(dir, filepath.FromSlash(coverRel)))
	if !coverAfter.ModTime().Equal(coverBefore.ModTime()) {
		t.Fatal("cover file mtime changed on skip")
	}

	// 轮 2：指纹不变但封面文件丢了 → 重绘。
	store.lastRun = "2026-11-30"
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(coverRel))); err != nil {
		t.Fatal(err)
	}
	res, err = r.RunBatch(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != 1 || res.Skipped != 0 {
		t.Fatalf("missing file: res = %+v, want rendered=1", res)
	}
	if rr.count(16) != 1 {
		t.Fatalf("renderer calls = %d, want 1 after file loss", rr.count(16))
	}
	fpAfterRender := strVal(store.libs[0].CoverHeroFingerprint)
	if fpAfterRender != fp {
		t.Fatalf("saved fingerprint = %q, want %q", fpAfterRender, fp)
	}
	newRel := strVal(store.libs[0].CoverPath)
	if newRel == "" || newRel == coverRel {
		t.Fatalf("expected a fresh cover path after redraw, got %q", newRel)
	}

	// 轮 3：指纹一致 + 新文件在 → 再次 skipped。
	store.lastRun = "2026-11-30"
	res, err = r.RunBatch(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != 1 || rr.count(16) != 1 {
		t.Fatalf("after redraw: res=%+v calls=%d, want skipped=1 calls=1", res, rr.count(16))
	}

	// 轮 4：候选 hero 变了（同一条目但图源更新）→ 指纹变 → 重绘。
	hero2 := HeroCandidate{ItemID: 101, Kind: HeroKindBackdrop, Source: "/covers/hp-v2.jpg"}
	store.lastRun = "2026-11-30"
	store.heroes[16] = []HeroCandidate{hero2}
	res, err = r.RunBatch(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != 1 || rr.count(16) != 2 {
		t.Fatalf("hero change: res=%+v calls=%d, want rendered=1 calls=2", res, rr.count(16))
	}
	if got, want := strVal(store.libs[0].CoverHeroFingerprint), rr.HeroFingerprint(store.libs[0], hero2); got != want {
		t.Fatalf("fingerprint = %q, want %q", got, want)
	}

	// 轮 5：标题变了 → 指纹变 → 重绘。
	store.lastRun = "2026-11-30"
	store.libs[0].CoverTitle = sp("{library} · {type}")
	res, err = r.RunBatch(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != 1 || rr.count(16) != 3 {
		t.Fatalf("title change: res=%+v calls=%d, want rendered=1 calls=3", res, rr.count(16))
	}
}

// filesInDir 返回 dir 下的普通文件名（目录不存在返回 nil）。
func filesInDir(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

// TestRotationSkipRealRendererRoundTrip：真实 FileRenderer 端到端——
// 第二轮指纹一致直接 skipped、文件与 mtime 与 cover_path 完全不动、
// 不产生新文件、框架缓存命中；改动 hero 文件后（mtime/大小变）重绘
// 并清理旧文件。
func TestRotationSkipRealRendererRoundTrip(t *testing.T) {
	dir := t.TempDir()
	imgDir := t.TempDir()
	store := collageTestStore(t, dir, 16)
	ct := "tvshows"
	store.libs = []Library{{
		ID: 16, GUID: "g16", Name: "热门剧集", CollectionType: &ct,
		CoverTemplate: sp("poster"), CoverTitle: sp("{library}"),
		CoverRefreshMode: sp("daily"),
	}}
	cfg := testConfig(t)
	cfg.ImageDir = imgDir
	cfg.FontDir = repoFontDir(t)
	fr := NewFileRenderer(cfg)
	r := New(cfg, store, fr, slog.Default())
	now := time.Date(2026, 12, 1, 6, 0, 0, 0, time.Local)

	// 第 1 天：首次出图。
	res, err := r.RunBatch(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != 1 || res.Skipped != 0 {
		t.Fatalf("day1 res = %+v, want rendered=1", res)
	}
	rel1 := strVal(store.libs[0].CoverPath)
	if !strings.HasPrefix(rel1, "library-covers/g16.") {
		t.Fatalf("cover_path = %q", rel1)
	}
	p1 := filepath.Join(imgDir, filepath.FromSlash(rel1))
	st1, err := os.Stat(p1)
	if err != nil {
		t.Fatalf("cover file missing: %v", err)
	}
	bytes1, err := os.ReadFile(p1)
	if err != nil {
		t.Fatal(err)
	}
	fp1 := strVal(store.libs[0].CoverHeroFingerprint)
	if len(fp1) != 64 {
		t.Fatalf("stored fingerprint = %q, want 64-char sha256 hex", fp1)
	}

	// 第 2 天：hero 与标题不变 → skipped，文件/mtime/cover_path/内容全不动。
	store.lastRun = "2026-12-01"
	time.Sleep(10 * time.Millisecond) // 确保若重写文件 mtime 会变
	res, err = r.RunBatch(context.Background(), now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != 1 || res.Rendered != 0 || res.Failed != 0 {
		t.Fatalf("day2 res = %+v, want skipped=1 rendered=0", res)
	}
	if got := strVal(store.libs[0].CoverPath); got != rel1 {
		t.Fatalf("cover_path changed: %q -> %q", rel1, got)
	}
	st2, err := os.Stat(p1)
	if err != nil {
		t.Fatal(err)
	}
	if !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatalf("cover mtime changed on skip: %v -> %v", st1.ModTime(), st2.ModTime())
	}
	bytes2, _ := os.ReadFile(p1)
	if !bytes.Equal(bytes1, bytes2) {
		t.Fatal("cover bytes changed on skip")
	}
	if names := listCoverFiles(t, imgDir); len(names) != 1 {
		t.Fatalf("cover files after skip = %v, want exactly 1", names)
	}
	// 第二轮未调用渲染器文字层：框架缓存两次调用里只有 1 次 miss。
	if _, misses := fr.frameCache().stats(); misses != 1 {
		t.Fatalf("frame cache misses = %d, want 1 (second round should skip before render)", misses)
	}

	// 第 3 天：hero 横图文件被替换（内容/大小/mtime 变）→ 指纹变 → 重绘。
	bd := store.backdrop[16]
	writeTestJPEG(t, filepath.Dir(bd), filepath.Base(bd), 640, 360, 77)
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(bd, future, future); err != nil {
		t.Fatal(err)
	}
	store.lastRun = "2026-12-02"
	res, err = r.RunBatch(context.Background(), now.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != 1 || res.Skipped != 0 {
		t.Fatalf("day3 res = %+v, want rendered=1 after hero change", res)
	}
	rel3 := strVal(store.libs[0].CoverPath)
	if rel3 == rel1 {
		t.Fatal("day3 must write a new versioned cover file")
	}
	if names := listCoverFiles(t, imgDir); len(names) != 1 || names[0] != filepath.Base(rel3) {
		t.Fatalf("old cover not cleaned / extra files: %v", names)
	}
	if strVal(store.libs[0].CoverHeroFingerprint) == fp1 {
		t.Fatal("fingerprint did not change after hero file replacement")
	}
}

// TestManualRenderBypassesFingerprintSkip：管理端手动强制重新生成
// （hCoverPreview / hCoverRender / hCoverRegenerate 走 RenderCoverCustom）
// 不经过轮换跳过：即使库上指纹与候选一致且封面文件仍在，仍无条件出图。
func TestManualRenderBypassesFingerprintSkip(t *testing.T) {
	dir := t.TempDir()
	imgDir := t.TempDir()
	store := collageTestStore(t, dir, 16)
	ct := "tvshows"
	lib := Library{
		ID: 16, GUID: "g16", Name: "热门剧集", CollectionType: &ct,
		CoverTemplate: sp("poster"), CoverTitle: sp("{library}"),
		CoverRefreshMode: sp("daily"),
	}
	coverRel := writeCoverDummy(t, imgDir, "g16", "deadbeef", "existing-cover")
	lib.CoverPath = sp(coverRel)
	lib.CoverSource = sp(SourceGenerated)
	store.libs = []Library{lib}

	cfg := testConfigWithImageDir(t, imgDir)
	cfg.FontDir = repoFontDir(t)
	fr := NewFileRenderer(cfg)

	// 造出“指纹一致 + 封面文件在”的状态（轮换会跳过）。
	hero := HeroCandidate{ItemID: 101, Kind: HeroKindBackdrop, Source: store.backdrop[16]}
	store.heroes = map[int64][]HeroCandidate{16: {hero}}
	store.libs[0].CoverHeroFingerprint = sp(fr.HeroFingerprint(lib, hero))
	r := New(cfg, store, fr, slog.Default())
	res, err := r.RunBatch(context.Background(), time.Date(2026, 12, 1, 6, 0, 0, 0, time.Local))
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped != 1 || res.Rendered != 0 {
		t.Fatalf("precondition: rotation res = %+v, want skipped=1", res)
	}

	ctx := context.Background()
	// hCoverPreview / hCoverRender 形态：指定模板/标题/副标题。
	data, err := fr.RenderCoverCustom(ctx, store, store.libs[0], "poster", "手动标题", "副标题")
	if err != nil || len(data) == 0 {
		t.Fatalf("manual RenderCoverCustom blocked by fingerprint: data=%v err=%v", len(data), err)
	}
	// hCoverRegenerate 形态：用库上样式与标题。
	data, err = fr.RenderCoverCustom(ctx, store, store.libs[0], "visual", "热门剧集", "")
	if err != nil || len(data) == 0 {
		t.Fatalf("manual regenerate blocked by fingerprint: data=%v err=%v", len(data), err)
	}
	// 轮换渲染入口本身也不查指纹（跳过判定在 Runner，不在渲染器）。
	data, _, err = fr.RenderCoverWithHero(ctx, store, store.libs[0], hero)
	if err != nil || len(data) == 0 {
		t.Fatalf("RenderCoverWithHero returned nothing: %v", err)
	}
}

// ---- 同轮去重 ----

// TestRunBatchHeroDedupeAcrossLibraries：库 16「热门剧集」与库 17
// 「本周热门剧集」rank 0 都是同一条目（哈利·波特）——第一个库取它，
// 第二个库顺延到下一个不同条目的可用横图；图源相同（规范化后）但
// item_id 不同的候选也跳过。
func TestRunBatchHeroDedupeAcrossLibraries(t *testing.T) {
	hp := HeroCandidate{ItemID: 101, Kind: HeroKindBackdrop, Source: "/covers/hp.jpg"}
	lib16Next := HeroCandidate{ItemID: 202, Kind: HeroKindBackdrop, Source: "/covers/naruto.jpg"}
	lib17Dup := HeroCandidate{ItemID: 303, Kind: HeroKindBackdrop, Source: "/covers/./hp.jpg"} // 同图源（规范化后相同）
	lib17Next := HeroCandidate{ItemID: 404, Kind: HeroKindBackdrop, Source: "/covers/avatar.jpg"}

	store := &fakeStore{
		lastRun: "2026-11-30",
		libs: []Library{
			{ID: 16, GUID: "g16", Name: "热门剧集", CoverTemplate: sp("poster"), CoverRefreshMode: sp("daily")},
			{ID: 17, GUID: "g17", Name: "本周热门剧集", CoverTemplate: sp("poster"), CoverRefreshMode: sp("daily")},
		},
		heroes: map[int64][]HeroCandidate{
			16: {hp, lib16Next},
			17: {hp, lib17Dup, lib17Next},
		},
	}
	rr := &recordingRenderer{}
	r := New(testConfig(t), store, rr, slog.Default())
	res, err := r.RunBatch(context.Background(), time.Date(2026, 12, 1, 6, 0, 0, 0, time.Local))
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != 2 || res.Failed != 0 || res.Skipped != 0 {
		t.Fatalf("res = %+v, want rendered=2", res)
	}
	got16, _ := rr.lastHero(16)
	got17, _ := rr.lastHero(17)
	if got16 != hp {
		t.Fatalf("lib16 hero = %+v, want rank0 hp %+v", got16, hp)
	}
	if got17 != lib17Next {
		t.Fatalf("lib17 hero = %+v, want next distinct backdrop %+v", got17, lib17Next)
	}
	// 两个库都落盘并各自带回指纹。
	if store.saved[16] == "" || store.saved[17] == "" {
		t.Fatalf("saved = %v, want both libraries saved", store.saved)
	}
}

// TestRunBatchHeroDedupeBySourceMissingItemID：候选没有条目 id 时仍按
// 规范化图源去重。
func TestRunBatchHeroDedupeBySourceMissingItemID(t *testing.T) {
	a := HeroCandidate{Kind: HeroKindPoster, Source: "/covers/a.jpg"}
	b := HeroCandidate{Kind: HeroKindPoster, Source: "/covers/b.jpg"}
	store := &fakeStore{
		lastRun: "2026-11-30",
		libs: []Library{
			{ID: 1, GUID: "g1", Name: "库1", CoverTemplate: sp("poster"), CoverRefreshMode: sp("daily")},
			{ID: 2, GUID: "g2", Name: "库2", CoverTemplate: sp("poster"), CoverRefreshMode: sp("daily")},
		},
		heroes: map[int64][]HeroCandidate{
			1: {a},
			2: {a, b},
		},
	}
	rr := &recordingRenderer{}
	r := New(testConfig(t), store, rr, slog.Default())
	if _, err := r.RunBatch(context.Background(), time.Date(2026, 12, 1, 6, 0, 0, 0, time.Local)); err != nil {
		t.Fatal(err)
	}
	if got, _ := rr.lastHero(1); got != a {
		t.Fatalf("lib1 hero = %+v, want %+v", got, a)
	}
	if got, _ := rr.lastHero(2); got != b {
		t.Fatalf("lib2 hero = %+v, want %+v (same source excluded)", got, b)
	}
}

// TestRunBatchHeroDedupeExhaustedFallsBackToFirst：整个库的候选都被前
// 面的库用光（极端小库）→ 回落原始首选条目，绝不留空封面。
func TestRunBatchHeroDedupeExhaustedFallsBackToFirst(t *testing.T) {
	only := HeroCandidate{ItemID: 101, Kind: HeroKindBackdrop, Source: "/covers/only.jpg"}
	store := &fakeStore{
		lastRun: "2026-11-30",
		libs: []Library{
			{ID: 1, GUID: "g1", Name: "库1", CoverTemplate: sp("poster"), CoverRefreshMode: sp("daily")},
			{ID: 2, GUID: "g2", Name: "库2", CoverTemplate: sp("poster"), CoverRefreshMode: sp("daily")},
		},
		heroes: map[int64][]HeroCandidate{1: {only}, 2: {only}},
	}
	rr := &recordingRenderer{}
	r := New(testConfig(t), store, rr, slog.Default())
	res, err := r.RunBatch(context.Background(), time.Date(2026, 12, 1, 6, 0, 0, 0, time.Local))
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != 2 {
		t.Fatalf("res = %+v, want both rendered (fallback keeps cover non-empty)", res)
	}
	if got, _ := rr.lastHero(2); got != only {
		t.Fatalf("lib2 hero = %+v, want fallback to original first %+v", got, only)
	}
}

// TestRunBatchNoHeroCandidatesStillRenders：库没有可用 hero 候选（无图）
// 时仍交给渲染器走纯文字兜底，不留空、不 panic。
func TestRunBatchNoHeroCandidatesStillRenders(t *testing.T) {
	store := &fakeStore{
		lastRun: "2026-11-30",
		libs: []Library{
			{ID: 1, GUID: "g1", Name: "无图库", CoverTemplate: sp("poster"), CoverRefreshMode: sp("daily")},
		},
		heroes: map[int64][]HeroCandidate{1: nil},
	}
	rr := &recordingRenderer{}
	r := New(testConfig(t), store, rr, slog.Default())
	res, err := r.RunBatch(context.Background(), time.Date(2026, 12, 1, 6, 0, 0, 0, time.Local))
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendered != 1 {
		t.Fatalf("res = %+v, want rendered=1 (text fallback)", res)
	}
	if got, _ := rr.lastHero(1); got.Source != "" {
		t.Fatalf("hero = %+v, want zero candidate", got)
	}
}

// TestNormalizeHeroSource：去重规范化——本地路径 Clean、URL 只小写
// scheme/host（query 保留）。
func TestNormalizeHeroSource(t *testing.T) {
	cases := []struct{ in, want string }{
		{"  /a/b/../c.jpg ", "/a/c.jpg"},
		{"/a/./c.jpg", "/a/c.jpg"},
		{"https://EXAMPLE.com/Img/Poster.jpg?token=AbC", "https://example.com/Img/Poster.jpg?token=AbC"},
		{"HTTP://CDN.Example.com/x.jpg", "http://cdn.example.com/x.jpg"},
		{"", ""},
	}
	for _, c := range cases {
		if got := normalizeHeroSource(c.in); got != c.want {
			t.Errorf("normalizeHeroSource(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestCoverFileExists：只认 imageDir 下存在的 library-covers 相对路径。
func TestCoverFileExists(t *testing.T) {
	dir := t.TempDir()
	rel := writeCoverDummy(t, dir, "g1", "abcd1234", "x")
	if !coverFileExists(dir, rel) {
		t.Fatal("existing relative cover file should be reported present")
	}
	if coverFileExists(dir, "library-covers/g1.missing.webp") {
		t.Fatal("missing file must report absent")
	}
	// 目录同名不算文件。
	if err := os.MkdirAll(filepath.Join(dir, "library-covers", "dir.webp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if coverFileExists(dir, "library-covers/dir.webp") {
		t.Fatal("directory must not count as cover file")
	}
	for _, bad := range []string{
		"", "https://example.com/x.webp", "../outside.webp",
		"library-covers/../../outside.webp", "/abs/library-covers/a.webp",
	} {
		if coverFileExists(dir, bad) {
			t.Errorf("coverFileExists(%q) = true, want false", bad)
		}
	}
}

// TestHeroFingerprintFields：指纹对 hero 图源/条目/标题/文件变化敏感、
// 对同一输入稳定（sha256 十六进制）。
func TestHeroFingerprintFields(t *testing.T) {
	dir := t.TempDir()
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: repoFontDir(t)})
	img := writeTestJPEG(t, dir, "bd.jpg", 320, 180, 3)
	ct := "tvshows"
	lib := Library{ID: 16, GUID: "g16", Name: "热门剧集", CollectionType: &ct,
		CoverTemplate: sp("poster"), CoverTitle: sp("{library}")}
	hero := HeroCandidate{ItemID: 101, Kind: HeroKindBackdrop, Source: img}
	fp := fr.HeroFingerprint(lib, hero)
	if fp != fr.HeroFingerprint(lib, hero) {
		t.Fatal("fingerprint must be deterministic for identical inputs")
	}
	if len(fp) != 64 {
		t.Fatalf("fingerprint length = %d, want 64 hex chars", len(fp))
	}
	// 文件 mtime 变 → 指纹变。
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(img, future, future); err != nil {
		t.Fatal(err)
	}
	fp2 := fr.HeroFingerprint(lib, hero)
	if fp2 == fp {
		t.Fatal("fingerprint must change when hero file mtime changes")
	}
	// item_id 变 → 指纹变。
	heroOther := hero
	heroOther.ItemID = 102
	if fr.HeroFingerprint(lib, heroOther) == fp2 {
		t.Fatal("fingerprint must change when hero item id changes")
	}
	// 标题变 → 指纹变。
	libTitle := lib
	libTitle.CoverTitle = sp("精选 · {library}")
	if fr.HeroFingerprint(libTitle, hero) == fp2 {
		t.Fatal("fingerprint must change when rendered title changes")
	}
	// 副标题变 → 指纹不变：拼贴模板不渲染副标题（templateCollage /
	// composeCollage / renderTextFallback 只吃 titleText），不应触发
	// 像素不变的重绘。
	libSub := lib
	libSub.CoverSubtitle = sp("{type}")
	if fr.HeroFingerprint(libSub, hero) != fp2 {
		t.Fatal("fingerprint must not change when subtitle changes (collage does not render subtitle)")
	}
}

// TestRenderCollageRotationForcedHeroFallbackKeepsItemID：强制 hero 打
// 不开回退第一张海报时，实际用上的候选必须保留真实 ItemID（不是 0），
// 否则落库指纹 hero_item=0，与下一轮候选的指纹必然失配、每天重复
// 渲染换 ETag。
func TestRenderCollageRotationForcedHeroFallbackKeepsItemID(t *testing.T) {
	dir := t.TempDir()
	poster := writeTestJPEG(t, dir, "p1.jpg", 500, 750, 5)
	store := &fakeStore{
		posterCandidates: map[int64][]HeroCandidate{
			16: {{ItemID: 4242, Kind: HeroKindPoster, Source: poster}},
		},
	}
	ct := "tvshows"
	lib := Library{ID: 16, GUID: "g16", Name: "热门剧集", CollectionType: &ct,
		CoverTemplate: sp("collage"), CoverTitle: sp("{library}")}
	cfg := testConfig(t)
	cfg.ImageDir = t.TempDir()
	cfg.FontDir = repoFontDir(t)
	fr := NewFileRenderer(cfg)
	broken := HeroCandidate{ItemID: 101, Kind: HeroKindBackdrop, Source: filepath.Join(dir, "missing-backdrop.jpg")}
	data, used, err := fr.RenderCoverWithHero(context.Background(), store, lib, broken)
	if err != nil || len(data) == 0 {
		t.Fatalf("RenderCoverWithHero fallback: data=%d err=%v", len(data), err)
	}
	if used.ItemID != 4242 || used.Kind != HeroKindPoster || used.Source != poster {
		t.Fatalf("used hero = %+v, want poster candidate item=4242 source=%q", used, poster)
	}
	// 同一张海报带/不带 ItemID 的指纹必须不同（证明 hero_item 真的进了
	// 指纹输入）：保留真实 ItemID 才能与下一轮候选指纹对齐。
	withoutID := HeroCandidate{Kind: HeroKindPoster, Source: poster}
	if fr.HeroFingerprint(lib, used) == fr.HeroFingerprint(lib, withoutID) {
		t.Fatal("fallback fingerprint must include real hero item id")
	}
}
