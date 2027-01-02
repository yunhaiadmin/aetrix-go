package thumbbackfill

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gen2brain/webp"
	"golang.org/x/image/bmp"
	_ "golang.org/x/image/webp"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

// photoImage 生成一张确定性照片质感图（渐变＋纹理＋颗粒）。
func photoImage(w, h, seed int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r := (x*255/max(w-1, 1) + seed*13) % 256
			g := (y*255/max(h-1, 1) + seed*7) % 256
			b := ((x + y) * 255 / max(w+h-2, 1)) % 256
			n := ((x*1103515245+y*12345+seed*97)>>8)%17 - 8
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(max(0, min(255, r+n))),
				G: uint8(max(0, min(255, g+n))),
				B: uint8(max(0, min(255, b+n))),
				A: 255,
			})
		}
	}
	return img
}

func photoJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, photoImage(w, h, 3), &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func photoPNG(t *testing.T, w, h int, alpha bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	if alpha {
		img := image.NewNRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.SetNRGBA(x, y, color.NRGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: uint8(128 + (x+y)%127)})
			}
		}
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	if err := png.Encode(&buf, photoImage(w, h, 5)); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func decodeSize(t *testing.T, path string) (string, int, int) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cfg, format, err := image.DecodeConfig(f)
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return format, cfg.Width, cfg.Height
}

func TestThumbWidths(t *testing.T) {
	cases := []struct {
		raw  string
		want []int
	}{
		{"", []int{160, 240, 320, 400, 600, 640, 1280}},
		{"160,320,600,640,1280", []int{160, 320, 600, 640, 1280}},
		{"100,abc,0,-5,99999,100,320", []int{100, 320}}, // 非法/越界/重复被过滤
		{"abc", []int{320}},                             // 全非法回落 [320]
		{"4096", []int{4096}},
		{"4097", []int{320}}, // 超 maxDim 被滤掉
	}
	for _, c := range cases {
		got := thumbWidths(c.raw, 4096)
		if len(got) != len(c.want) {
			t.Fatalf("thumbWidths(%q) = %v, want %v", c.raw, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("thumbWidths(%q) = %v, want %v", c.raw, got, c.want)
			}
		}
	}
}

func TestSnapWidth(t *testing.T) {
	widths := []int{160, 320, 600, 640, 1280}
	cases := []struct {
		in   int
		want int // -1 表示 nil
	}{
		{160, 160}, {320, 320}, {200, 320}, {321, 600}, {1280, 1280},
		{2000, 1280}, {1, 160}, {0, -1}, {-3, -1},
	}
	for _, c := range cases {
		got := snapWidth(widths, c.in)
		if c.want == -1 {
			if got != nil {
				t.Fatalf("snapWidth(%d) = %v, want nil", c.in, *got)
			}
			continue
		}
		if got == nil || *got != c.want {
			t.Fatalf("snapWidth(%d) = %v, want %d", c.in, got, c.want)
		}
	}
}

func TestThumbVariantPath(t *testing.T) {
	dir := t.TempDir()
	// 图床内：沿用文件名去后缀当 digest
	p := filepath.Join(dir, "aa", "p1.jpg")
	writeFile(t, p, photoJPEG(t, 64, 48))
	got := thumbVariantPath(dir, p, 320)
	if want := filepath.Join(dir, "p1_w320.jpg"); got != want {
		t.Fatalf("cached variant path = %q, want %q", got, want)
	}
	// 图床外：sha1(绝对路径|mtime|大小)，同一文件两次一致、不同文件不同
	out1 := filepath.Join(os.TempDir(), "thumb-out-1.jpg")
	out2 := filepath.Join(os.TempDir(), "thumb-out-2.jpg")
	writeFile(t, out1, photoJPEG(t, 64, 48))
	writeFile(t, out2, photoJPEG(t, 64, 48))
	defer os.Remove(out1)
	defer os.Remove(out2)
	a := thumbVariantPath(dir, out1, 160)
	b := thumbVariantPath(dir, out1, 160)
	c := thumbVariantPath(dir, out2, 160)
	if a != b {
		t.Fatalf("outside variant path not stable: %q vs %q", a, b)
	}
	if a == c {
		t.Fatalf("outside variant path collides for different files: %q", a)
	}
	if filepath.Dir(a) != dir || filepath.Ext(a) != ".jpg" {
		t.Fatalf("outside variant path = %q", a)
	}
}

func TestIsCachedPath(t *testing.T) {
	dir := t.TempDir()
	if !isCachedPath(dir, filepath.Join(dir, "aa", "p1.jpg")) {
		t.Fatal("inside path should be cached")
	}
	if isCachedPath(dir, "https://img.example.test/x.jpg") {
		t.Fatal("http URL must not be cached")
	}
	if isCachedPath(dir, filepath.Join(os.TempDir(), "elsewhere.jpg")) {
		t.Fatal("outside path must not be cached")
	}
	// 前缀攻击：与图床根同前缀的兄弟目录不算图床内
	sibling := dir + "-evil"
	if isCachedPath(dir, filepath.Join(sibling, "x.jpg")) {
		t.Fatal("sibling dir with shared prefix must not be cached")
	}
	if isCachedPath(dir, "") {
		t.Fatal("empty path must not be cached")
	}
}

func TestGenerateThumbDims(t *testing.T) {
	dir := t.TempDir()
	r := New(testCfg(dir), nil, nil, nil)
	src := filepath.Join(dir, "aa", "big.jpg")
	writeFile(t, src, photoJPEG(t, 640, 424))
	// 640x424：w160→160x106，w320→320x212，w600→600x398（397.5 四舍五入）；w640/1280 已够小
	cases := []struct {
		w       int
		wantW   int
		wantH   int
		wantErr bool
	}{
		{160, 160, 106, false},
		{320, 320, 212, false},
		{600, 600, 398, false},
		{640, 0, 0, true},
		{1280, 0, 0, true},
	}
	for _, c := range cases {
		target := filepath.Join(dir, "t", "v"+strconv.Itoa(c.w)+".jpg")
		err := r.generateThumb(context.Background(), src, target, c.w)
		if c.wantErr {
			if err == nil {
				t.Fatalf("width %d: want error, got file", c.w)
			}
			continue
		}
		if err != nil {
			t.Fatalf("width %d: %v", c.w, err)
		}
		format, w, h := decodeSize(t, target)
		if format != "jpeg" || w != c.wantW || h != c.wantH {
			t.Fatalf("width %d: got %s %dx%d, want jpeg %dx%d", c.w, format, w, h, c.wantW, c.wantH)
		}
	}
}

func TestGenerateThumbFormats(t *testing.T) {
	dir := t.TempDir()
	r := New(testCfg(dir), nil, nil, nil)
	// PNG（含 alpha）→ JPEG 变体
	pngP := filepath.Join(dir, "aa", "a.png")
	writeFile(t, pngP, photoPNG(t, 320, 200, true))
	target := filepath.Join(dir, "a_w160.jpg")
	if err := r.generateThumb(context.Background(), pngP, target, 160); err != nil {
		t.Fatalf("alpha png: %v", err)
	}
	if format, w, h := decodeSize(t, target); format != "jpeg" || w != 160 || h != 100 {
		t.Fatalf("alpha png variant = %s %dx%d, want jpeg 160x100", format, w, h)
	}
	// GIF（首帧）→ JPEG 变体
	gifP := filepath.Join(dir, "aa", "g.gif")
	var gbuf bytes.Buffer
	if err := gif.Encode(&gbuf, photoImage(200, 120, 7), nil); err != nil {
		t.Fatal(err)
	}
	writeFile(t, gifP, gbuf.Bytes())
	target = filepath.Join(dir, "g_w160.jpg")
	if err := r.generateThumb(context.Background(), gifP, target, 160); err != nil {
		t.Fatalf("gif: %v", err)
	}
	if format, w, h := decodeSize(t, target); format != "jpeg" || w != 160 || h != 96 {
		t.Fatalf("gif variant = %s %dx%d, want jpeg 160x96", format, w, h)
	}
	// BMP 源 → JPEG 变体（解码广度对齐 Pillow）
	bmpP := filepath.Join(dir, "aa", "b.bmp")
	var bbuf bytes.Buffer
	if err := bmp.Encode(&bbuf, photoImage(320, 200, 9)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, bmpP, bbuf.Bytes())
	target = filepath.Join(dir, "b_w160.jpg")
	if err := r.generateThumb(context.Background(), bmpP, target, 160); err != nil {
		t.Fatalf("bmp: %v", err)
	}
	if format, w, h := decodeSize(t, target); format != "jpeg" || w != 160 || h != 100 {
		t.Fatalf("bmp variant = %s %dx%d, want jpeg 160x100", format, w, h)
	}
	// 坏字节 → 失败
	bad := filepath.Join(dir, "aa", "bad.jpg")
	writeFile(t, bad, []byte("this is not an image at all"))
	if err := r.generateThumb(context.Background(), bad, filepath.Join(dir, "bad_w160.jpg"), 160); err == nil {
		t.Fatal("corrupt file should fail")
	}
	// 极小图 → 已够小
	tiny := filepath.Join(dir, "aa", "tiny.png")
	writeFile(t, tiny, photoPNG(t, 16, 16, false))
	if err := r.generateThumb(context.Background(), tiny, filepath.Join(dir, "tiny_w160.jpg"), 160); err == nil {
		t.Fatal("tiny image should be already-small")
	}
}

func TestGenerateThumbMaxPixels(t *testing.T) {
	dir := t.TempDir()
	cfg := testCfg(dir)
	cfg.MaxPixels = 1000 // 人为压低：640x424=271360 像素超限
	r := New(cfg, nil, nil, nil)
	src := filepath.Join(dir, "aa", "big.jpg")
	writeFile(t, src, photoJPEG(t, 640, 424))
	if err := r.generateThumb(context.Background(), src, filepath.Join(dir, "x.jpg"), 160); err == nil {
		t.Fatal("over max pixels should fail")
	}
}

func TestResizedVariantIdempotent(t *testing.T) {
	dir := t.TempDir()
	r := New(testCfg(dir), nil, nil, nil)
	src := filepath.Join(dir, "aa", "p1.jpg")
	writeFile(t, src, photoJPEG(t, 480, 320))
	first := r.resizedVariant(context.Background(), src, 320)
	if first == "" {
		t.Fatal("first call should generate")
	}
	fi1, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	second := r.resizedVariant(context.Background(), src, 320)
	if second != first {
		t.Fatalf("second call = %q, want reuse %q", second, first)
	}
	fi2, err := os.Stat(first)
	if err != nil {
		t.Fatal(err)
	}
	if !fi1.ModTime().Equal(fi2.ModTime()) {
		t.Fatal("second call must not re-encode")
	}
	// 已够小 → 空串
	if got := r.resizedVariant(context.Background(), src, 640); got != "" {
		t.Fatalf("already-small width should return empty, got %q", got)
	}
	// 缺失文件 → 空串
	if got := r.resizedVariant(context.Background(), filepath.Join(dir, "no.jpg"), 160); got != "" {
		t.Fatalf("missing file should return empty, got %q", got)
	}
}

// encodeWebP 用纯 Go 编码器现场编一份 WebP（测试夹具用）。
func encodeWebP(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := webp.Encode(&buf, photoImage(w, h, 11), webp.Options{Quality: 85, Method: 4}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// mustConfig 从键值表建一个 config.Config（写临时 env 文件走 Load）。
func mustConfig(t *testing.T, kv map[string]string) *config.Config {
	t.Helper()
	f, err := os.CreateTemp("", "thumb-cfg-*.env")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	for k, v := range kv {
		if _, err := f.WriteString(k + "=" + v + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
