package coverrotation

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/gen2brain/webp"
)

// repoFontDir 仓库内字体目录（assets/fonts，与 Dockerfile 打进镜像
// 的是同一份）。渲染类测试一律用它，不再依赖机器上有没有装字体。
func repoFontDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "assets", "fonts")
	if _, err := os.Stat(filepath.Join(dir, "NotoSansSC-Bold.ttf")); err != nil {
		t.Fatalf("repo fonts missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "NotoSansSC-Regular.ttf")); err != nil {
		t.Fatalf("repo fonts missing: %v", err)
	}
	return dir
}

// TestRenderCoverMissingFontFailsLoudly 回归：模板带标题而字体缺失
// 时必须返回 ErrFontUnavailable 且不出图——2026-12-04 生产字体丢
// 失后静默生成三代无字封面的事故不许重演。
func TestRenderCoverMissingFontFailsLoudly(t *testing.T) {
	dir := t.TempDir()
	p1 := writeTestJPEG(t, dir, "p1.jpg", 500, 750, 1)
	store := &fakeStore{
		posters:  map[int64][]string{7: {p1}},
		backdrop: map[int64]string{},
	}
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: filepath.Join(dir, "empty-fonts")})
	ct := "movies"
	lib := Library{ID: 7, GUID: "g7", Name: "电影库", CollectionType: &ct,
		CoverTemplate: sp("poster"), CoverTitle: sp("{library}")}
	data, err := fr.RenderCover(context.Background(), store, lib)
	if !errors.Is(err, ErrFontUnavailable) {
		t.Fatalf("err = %v, want ErrFontUnavailable", err)
	}
	if data != nil {
		t.Fatal("missing font must not produce a cover image")
	}
	// 只有副标题（走常规体）同样必须响亮失败。
	data, err = fr.RenderCoverCustom(context.Background(), store, lib,
		"poster", "", "电影 · 2026")
	if !errors.Is(err, ErrFontUnavailable) {
		t.Fatalf("subtitle-only: err = %v, want ErrFontUnavailable", err)
	}
	if data != nil {
		t.Fatal("missing font must not produce a cover image (subtitle-only)")
	}
}

// TestRenderCoverWithRepoFonts 字体在位时正常出图，且图上真的有
// 字：与同素材的无字渲染逐像素比对，差异像素应成规模（标题＋
// 眉题＋副标题的笔画量级在数千以上）。
func TestRenderCoverWithRepoFonts(t *testing.T) {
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
	ct := "movies"
	lib := Library{ID: 7, GUID: "g7", Name: "电影库", CollectionType: &ct,
		CoverTemplate: sp("poster"), CoverTitle: sp("{library}"),
		CoverSubtitle: sp("{type}")}
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: repoFontDir(t)})
	data, err := fr.RenderCover(context.Background(), store, lib)
	if err != nil {
		t.Fatal(err)
	}
	if data == nil {
		t.Fatal("RenderCover returned nil with fonts present")
	}
	bare := NewFileRenderer(Config{ImageDir: dir, FontDir: filepath.Join(dir, "empty-fonts")})
	bareData := bare.renderCollage(context.Background(), posters, backdrop,
		"poster", "电影库", "电影")
	if bareData == nil {
		t.Fatal("textless comparison render returned nil")
	}
	if n := diffPixelCount(t, data, bareData); n < 1000 {
		t.Fatalf("only %d pixels differ from textless render; cover text missing?", n)
	}
}

// TestRenderCoverCustomEmptyTextNeedsNoFont 标题与副标题都为空是
// 既定的显式无字渲染口径：字体缺失也不许报错、出图照常。
func TestRenderCoverCustomEmptyTextNeedsNoFont(t *testing.T) {
	dir := t.TempDir()
	p1 := writeTestJPEG(t, dir, "p1.jpg", 500, 750, 1)
	store := &fakeStore{
		posters:  map[int64][]string{7: {p1}},
		backdrop: map[int64]string{},
	}
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: filepath.Join(dir, "empty-fonts")})
	ct := "movies"
	lib := Library{ID: 7, GUID: "g7", Name: "电影库", CollectionType: &ct,
		CoverTemplate: sp("poster")}
	data, err := fr.RenderCoverCustom(context.Background(), store, lib, "poster", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if data == nil {
		t.Fatal("empty-text render must still produce an image")
	}
}

// diffPixelCount 解码两张 WebP 并数出颜色差异明显的像素数。
func diffPixelCount(t *testing.T, a, b []byte) int {
	t.Helper()
	ia, err := webp.Decode(bytes.NewReader(a))
	if err != nil {
		t.Fatal(err)
	}
	ib, err := webp.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if ia.Bounds() != ib.Bounds() {
		t.Fatalf("bounds differ: %v vs %v", ia.Bounds(), ib.Bounds())
	}
	n := 0
	bd := ia.Bounds()
	for y := bd.Min.Y; y < bd.Max.Y; y++ {
		for x := bd.Min.X; x < bd.Max.X; x++ {
			r1, g1, b1, _ := ia.At(x, y).RGBA()
			r2, g2, b2, _ := ib.At(x, y).RGBA()
			if abs(int(r1>>8)-int(r2>>8)) > 8 ||
				abs(int(g1>>8)-int(g2>>8)) > 8 ||
				abs(int(b1>>8)-int(b2>>8)) > 8 {
				n++
			}
		}
	}
	return n
}
