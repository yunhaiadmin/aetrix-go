package coverrotation

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHumanMediaType(t *testing.T) {
	if got := HumanMediaType("tvshows"); got != "剧集" {
		t.Errorf("tvshows = %q", got)
	}
	if got := HumanMediaType(" Movies "); got != "电影" {
		t.Errorf("' Movies ' = %q", got)
	}
	if got := HumanMediaType("books"); got != "books" {
		t.Errorf("unknown should pass through, got %q", got)
	}
	if got := HumanMediaType(""); got != "" {
		t.Errorf("empty = %q", got)
	}
}

func TestRenderText(t *testing.T) {
	if got := RenderText("{library} · {type}", "国产剧", "tvshows", 2026); got != "国产剧 · 剧集" {
		t.Errorf("got %q", got)
	}
	if got := RenderText("{year} 精选", "x", "movies", 2026); got != "2026 精选" {
		t.Errorf("got %q", got)
	}
	if got := RenderText("{bogus} 保留", "x", "movies", 2026); got != "{bogus} 保留" {
		t.Errorf("unknown placeholder must survive, got %q", got)
	}
	if got := RenderText("   ", "x", "movies", 2026); got != "" {
		t.Errorf("blank = %q", got)
	}
	if got := RenderText("", "x", "movies", 2026); got != "" {
		t.Errorf("empty = %q", got)
	}
}

// writeTestJPEG 在 dir 下写一张 w×h 的渐变 JPEG，返回路径。
func writeTestJPEG(t *testing.T, dir, name string, w, h int, seed int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				uint8((x*255/w + seed*7) % 256),
				uint8((y*255/h + seed*13) % 256),
				uint8(((x + y) + seed*29) % 256), 255})
		}
	}
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := jpeg.Encode(f, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRenderCoverCustomLegacyTemplatesRenderCollage 一致化回归
// （2027-01-01）：版式只剩 collage，RenderCoverCustom 传旧三样式名
// （poster/visual/filmstrip）或未知值都按 collage 渲染、不报错，
// 且与传 collage 逐字节同图（同素材同标题的确定性渲染）。
func TestRenderCoverCustomLegacyTemplatesRenderCollage(t *testing.T) {
	if len(Templates) != 1 || Templates[0] != CollageTemplate || DefaultTemplate != CollageTemplate {
		t.Fatalf("Templates=%v DefaultTemplate=%q, want only collage", Templates, DefaultTemplate)
	}
	dir := t.TempDir()
	posters := []string{
		writeTestJPEG(t, dir, "p1.jpg", 500, 750, 1),
		writeTestJPEG(t, dir, "p2.jpg", 500, 750, 2),
		writeTestJPEG(t, dir, "p3.jpg", 500, 750, 3),
	}
	backdrop := writeTestJPEG(t, dir, "bd.jpg", 1280, 720, 9)
	store := &fakeStore{
		posters:  map[int64][]string{7: posters},
		backdrop: map[int64]string{7: backdrop},
	}
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: repoFontDir(t)})
	ct := "movies"
	lib := Library{ID: 7, GUID: "g7", Name: "电影库", CollectionType: &ct,
		CoverTemplate: sp("poster")}
	var want []byte
	for _, tpl := range []string{"collage", "poster", "visual", "filmstrip", "bogus", ""} {
		data, err := fr.RenderCoverCustom(context.Background(), store, lib, tpl, "电影库", "副标题")
		if err != nil {
			t.Fatalf("template %q: err = %v", tpl, err)
		}
		if data == nil {
			t.Fatalf("template %q: render returned nil", tpl)
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("template %q: decode config: %v", tpl, err)
		}
		if format != "webp" || cfg.Width != CanvasW || cfg.Height != CanvasH {
			t.Fatalf("template %q: format=%s size=%dx%d, want webp 1920x1080",
				tpl, format, cfg.Width, cfg.Height)
		}
		if want == nil {
			want = data
		} else if !bytes.Equal(data, want) {
			t.Fatalf("template %q: output differs from collage output", tpl)
		}
	}
}

// TestRenderCoverCustomNoPostersFallsBackToText 无图时任何模板名都
// 走拼贴纯文字兜底，不再返回 nil（旧模板失败保旧口径已删）。
func TestRenderCoverCustomNoPostersFallsBackToText(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{posters: map[int64][]string{}, backdrop: map[int64]string{}}
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: repoFontDir(t)})
	lib := Library{ID: 7, GUID: "g7", Name: "无图库", CoverTemplate: sp("visual")}
	for _, tpl := range []string{"collage", "poster", "visual", "filmstrip"} {
		data, err := fr.RenderCoverCustom(context.Background(), store, lib, tpl, "无图库", "")
		if err != nil {
			t.Fatalf("template %q: err = %v", tpl, err)
		}
		if data == nil {
			t.Fatalf("template %q: no posters must fall back to text cover, got nil", tpl)
		}
	}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func TestRenderCoverUsesSavedConfig(t *testing.T) {
	dir := t.TempDir()
	p1 := writeTestJPEG(t, dir, "p1.jpg", 500, 750, 1)
	p2 := writeTestJPEG(t, dir, "p2.jpg", 500, 750, 2)
	p3 := writeTestJPEG(t, dir, "p3.jpg", 500, 750, 3)
	bd := writeTestJPEG(t, dir, "bd.jpg", 1280, 720, 4)
	store := &fakeStore{
		posters:  map[int64][]string{7: {p1, p2, p3}},
		backdrop: map[int64]string{7: bd},
	}
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: repoFontDir(t)})
	ct := "movies"
	lib := Library{ID: 7, GUID: "g7", Name: "电影库", CollectionType: &ct,
		CoverTemplate: sp("poster"), CoverTitle: sp("{library} · {type}")}
	data, err := fr.RenderCover(context.Background(), store, lib)
	if err != nil {
		t.Fatal(err)
	}
	if data == nil {
		t.Fatal("RenderCover returned nil")
	}
	// 无海报 → 纯文字兜底，不返回 nil。
	store2 := &fakeStore{posters: map[int64][]string{}, backdrop: map[int64]string{}}
	data, err = fr.RenderCover(context.Background(), store2, lib)
	if err != nil {
		t.Fatal(err)
	}
	if data == nil {
		t.Fatal("no posters must fall back to a text cover, got nil")
	}
}

func TestWriteCoverFileAndCleanupSemantics(t *testing.T) {
	dir := t.TempDir()
	rel, err := writeCoverFile(dir, "guid-abc", []byte("webpdata"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(rel, "library-covers/guid-abc.") || !strings.HasSuffix(rel, ".webp") {
		t.Fatalf("rel = %q, want library-covers/guid-abc.<ver>.webp", rel)
	}
	if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
		t.Fatalf("written file missing: %v", err)
	}
	// 旧图清理（审计 M-4 修复）：生成封面的相对路径须直接定位到
	// imageDir/library-covers/... 并真删，不能再被哈希成不存在路径。
	oldRel := "library-covers/guid-abc.oldver00.webp"
	oldAbs := filepath.Join(dir, oldRel)
	if err := os.MkdirAll(filepath.Dir(oldAbs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldAbs, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	cleanupOldCover(dir, oldRel)
	if _, err := os.Stat(oldAbs); !os.IsNotExist(err) {
		t.Errorf("old generated cover should be deleted, stat err=%v", err)
	}
	// 路径穿越 / 绝对路径 / 非 library-covers 相对路径一律拒绝，
	// 不得删到 imageDir 之外的文件。
	outside := filepath.Join(filepath.Dir(dir), "outside-secret.webp")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(outside)
	for _, evil := range []string{
		"../" + filepath.Base(outside),
		"library-covers/../../" + filepath.Base(outside),
		"library-covers/../" + filepath.Base(outside),
		outside,
	} {
		if got := localPathForCleanup(dir, evil); got != "" && got == outside {
			t.Errorf("unsafe path %q resolved to %q", evil, got)
		}
		cleanupOldCover(dir, evil)
		if _, err := os.Stat(outside); err != nil {
			t.Fatalf("unsafe cleanup %q deleted file outside imageDir: %v", evil, err)
		}
	}
	// 若旧值算出的哈希路径上真有文件，则会被删（历史 URL 口径照走）。
	victim := localPathForCleanup(dir, "https://example.com/x.jpg")
	if err := os.MkdirAll(filepath.Dir(victim), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	cleanupOldCover(dir, "https://example.com/x.jpg")
	if _, err := os.Stat(victim); !os.IsNotExist(err) {
		t.Error("file at computed local_path should be removed")
	}
}
