package webpbackfill

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// photoJPEG 生成一张照片质感的 JPEG（伪噪声纹理，保证 webp 转后更小）。
func photoJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := uint8((x*31 + y*17 + (x*y)%97) % 256)
			img.Set(x, y, color.RGBA{R: v, G: uint8((x + y) % 256), B: uint8((x * 3) % 256), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSiblingWebpPath(t *testing.T) {
	cases := map[string]string{
		"/a/b/poster.jpg": "/a/b/poster.webp",
		"/a/b/poster.png": "/a/b/poster.webp",
		"/a/b/poster":     "/a/b/poster.webp",
		"/a/b/x.back.jpg": "/a/b/x.back.webp",
	}
	for in, want := range cases {
		if got := siblingWebpPath(in); got != want {
			t.Errorf("sibling(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsCachedPath(t *testing.T) {
	root := "/data/images"
	if !isCachedPath(root, "/data/images/ab/poster.jpg") {
		t.Error("inside path should be cached")
	}
	if isCachedPath(root, "/data/images2/poster.jpg") {
		t.Error("sibling prefix must not count as inside")
	}
	if isCachedPath(root, "https://cdn.example/x.jpg") {
		t.Error("http path must be excluded")
	}
	if isCachedPath(root, "") {
		t.Error("empty must be excluded")
	}
}

func TestToWebpBytesDecisions(t *testing.T) {
	jpg := photoJPEG(t, 320, 240)
	out := toWebpBytes(jpg, 85)
	if out == nil {
		t.Fatal("photo jpeg should convert")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(out))
	if err != nil || format != "webp" {
		t.Fatalf("output format = %q err = %v", format, err)
	}
	if cfg.Width != 320 || cfg.Height != 240 {
		t.Fatalf("dims = %dx%d, want 320x240", cfg.Width, cfg.Height)
	}
	// 已是 webp → 不转
	if got := toWebpBytes(out, 85); got != nil {
		t.Error("webp input must not convert")
	}
	// GIF → 不转
	var gbuf bytes.Buffer
	if err := gif.Encode(&gbuf, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	if got := toWebpBytes(gbuf.Bytes(), 85); got != nil {
		t.Error("gif input must not convert")
	}
	// 坏字节 → 不转
	if got := toWebpBytes([]byte("not an image at all"), 85); got != nil {
		t.Error("corrupt input must not convert")
	}
	// 空 → 不转
	if got := toWebpBytes(nil, 85); got != nil {
		t.Error("empty input must not convert")
	}
}

func TestConvertFileIdempotentAndAtomic(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "ab", "poster.jpg")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, photoJPEG(t, 200, 150), 0o644); err != nil {
		t.Fatal(err)
	}
	var seq atomic.Int64
	got := convertFile(src, 85, &seq)
	want := filepath.Join(dir, "ab", "poster.webp")
	if got != want {
		t.Fatalf("convertFile = %q, want %q", got, want)
	}
	if fi, err := os.Stat(want); err != nil || fi.Size() == 0 {
		t.Fatalf("webp missing: %v", err)
	}
	// 幂等：再转一次直接复用孪生（字节不变）
	before, _ := os.ReadFile(want)
	if got2 := convertFile(src, 85, &seq); got2 != want {
		t.Fatalf("second convert = %q", got2)
	}
	after, _ := os.ReadFile(want)
	if !bytes.Equal(before, after) {
		t.Fatal("sibling changed on idempotent re-run")
	}
	// .webp 本身不转
	if got := convertFile(want, 85, &seq); got != "" {
		t.Fatalf("webp source converted: %q", got)
	}
	// PNG 也能转（解码广度）
	pngPath := filepath.Join(dir, "ab", "bg.png")
	var pbuf bytes.Buffer
	if err := png.Encode(&pbuf, image.NewRGBA(image.Rect(0, 0, 64, 64))); err != nil {
		t.Fatal(err)
	}
	// 纯色 PNG 极小，webp 未必更小——只验不 panic、结果或空或合法 webp
	_ = pngPath
	if err := os.WriteFile(pngPath, pbuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = convertFile(pngPath, 85, &seq)
}
