package coverrotation

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeSolidPNG(t *testing.T, path string, c color.NRGBA) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 40, 30))
	for y := 0; y < 30; y++ {
		for x := 0; x < 40; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		t.Fatal(err)
	}
}

// 本地来源图解码缓存：同文件同 mtime 命中同一解码结果（指针同
// 一）；文件内容与 mtime 变了必须失效、读到新图。
func TestOpenSourceLocalCache(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "poster.png")
	writeSolidPNG(t, p, color.NRGBA{200, 30, 30, 255})
	fr := NewFileRenderer(Config{})
	ctx := context.Background()

	first := fr.openSource(ctx, p)
	if first == nil {
		t.Fatal("first open returned nil")
	}
	second := fr.openSource(ctx, p)
	if second != first {
		t.Fatal("expected cache hit (identical decoded image)")
	}

	writeSolidPNG(t, p, color.NRGBA{30, 30, 200, 255})
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(p, future, future); err != nil {
		t.Fatal(err)
	}
	third := fr.openSource(ctx, p)
	if third == nil {
		t.Fatal("third open returned nil")
	}
	if third == first {
		t.Fatal("cache did not invalidate after file change")
	}
	r, _, _, _ := third.At(5, 5).RGBA()
	if int(r>>8) != 30 {
		t.Fatalf("expected new image content, got r=%d", r>>8)
	}
}
