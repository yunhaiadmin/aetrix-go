package episodestill

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSeekSeconds(t *testing.T) {
	cases := []struct {
		name string
		item *Item
		want float64
	}{
		{"no duration", &Item{}, 10.0},
		{"short 20s", &Item{DurationTicks: 20 * 10_000_000}, 10.0},
		{"exactly 30s", &Item{DurationTicks: 30 * 10_000_000}, 10.0},
		{"60s third", &Item{DurationTicks: 60 * 10_000_000}, 20.0},
		{"90s third", &Item{DurationTicks: 90 * 10_000_000}, 30.0},
		{"runtime fallback", &Item{MetadataRuntimeTicks: 120 * 10_000_000}, 40.0},
		{"duration wins over runtime", &Item{DurationTicks: 60 * 10_000_000, MetadataRuntimeTicks: 120 * 10_000_000}, 20.0},
	}
	for _, c := range cases {
		if got := seekSeconds(c.item); got != c.want {
			t.Errorf("%s: seekSeconds = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAttemptAllowed(t *testing.T) {
	day := time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local)
	yesterday := day.Add(-time.Hour)
	today := day.Add(2 * time.Hour)
	cases := []struct {
		name string
		att  *Attempt
		want bool
	}{
		{"never tried", nil, true},
		{"failed once yesterday", &Attempt{Status: "failed", Attempts: 1, LastAttemptAt: &yesterday}, true},
		{"failed once today", &Attempt{Status: "failed", Attempts: 1, LastAttemptAt: &today}, false},
		{"failed twice", &Attempt{Status: "failed", Attempts: 2, LastAttemptAt: &yesterday}, false},
		{"done", &Attempt{Status: "done", Attempts: 1, LastAttemptAt: &yesterday}, false},
		{"given up", &Attempt{Status: "given_up", Attempts: 2, LastAttemptAt: &yesterday}, false},
		{"failed no timestamp", &Attempt{Status: "failed", Attempts: 1}, true},
	}
	for _, c := range cases {
		if got := attemptAllowed(c.att, day); got != c.want {
			t.Errorf("%s: attemptAllowed = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestCandidateOK(t *testing.T) {
	base := &Item{ItemType: "episode", FilePath: "/x/e01.mkv", Container: "mkv"}
	cases := []struct {
		name string
		mut  func(*Item)
		want bool
	}{
		{"ok", func(*Item) {}, true},
		{"movie", func(it *Item) { it.ItemType = "movie" }, false},
		{"has poster", func(it *Item) { it.PosterPath = "/img/a.jpg" }, false},
		{"has primary url", func(it *Item) { it.PrimaryImageURL = "http://x/a.jpg" }, false},
		{"has backdrop", func(it *Item) { it.BackdropPath = "/img/b.jpg" }, false},
		{"has backdrop url", func(it *Item) { it.BackdropImageURL = "http://x/b.jpg" }, false},
		{"locked", func(it *Item) { it.MetadataLocked = true }, false},
		{"no file", func(it *Item) { it.FilePath = "  " }, false},
		{"iso", func(it *Item) { it.Container = "ISO" }, false},
		{"deleted", func(it *Item) { it.DeletedAt = ptrTime(time.Now()) }, false},
		{"merged", func(it *Item) { it.MergedIntoID = ptrInt64(7) }, false},
	}
	for _, c := range cases {
		it := *base
		c.mut(&it)
		if got := candidateOK(&it); got != c.want {
			t.Errorf("%s: candidateOK = %v, want %v", c.name, got, c.want)
		}
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
func ptrInt64(n int64) *int64        { return &n }

func TestDayStart(t *testing.T) {
	now := time.Date(2026, 11, 30, 15, 4, 5, 0, time.Local)
	if got := DayStart(now); !got.Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local)) {
		t.Errorf("DayStart = %v", got)
	}
}

func TestLandFramePath(t *testing.T) {
	dir := t.TempDir()
	item := &Item{GUID: "abc123"}
	p1, err := LandFrame(item, []byte("fake-jpeg-bytes"), dir)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := LandFrame(item, []byte("fake-jpeg-bytes"), dir)
	if err != nil {
		t.Fatal(err)
	}
	if p1 != p2 {
		t.Errorf("same guid must land same path: %q vs %q", p1, p2)
	}
	// digest = sha1("episode-still:abc123")[:24]，目录取前 2 位。
	if got := filepath.Base(filepath.Dir(p1)); len(got) != 2 {
		t.Errorf("shard dir = %q, want 2 chars", got)
	}
	if got := filepath.Base(p1); len(got) != 24+len(".jpg") || got[24:] != ".jpg" {
		t.Errorf("landed name = %q", got)
	}
	if _, err := os.Stat(p1); err != nil {
		t.Errorf("landed file missing: %v", err)
	}
	other, err := LandFrame(&Item{GUID: "different"}, []byte("x"), dir)
	if err != nil {
		t.Fatal(err)
	}
	if other == p1 {
		t.Errorf("different guid must land different path")
	}
}

func solidJPEG(t *testing.T, r, g, b uint8, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 0xFF})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFrameLuminance(t *testing.T) {
	cases := []struct {
		name    string
		r, g, b uint8
		wantMin float64
		wantMax float64
	}{
		{"black", 0, 0, 0, 0, 0.5},
		{"white", 255, 255, 255, 254, 255},
		{"mid gray 128", 128, 128, 128, 120, 136},
		{"red", 255, 0, 0, 70, 82},     // 255*0.299 ≈ 76
		{"green", 0, 255, 0, 144, 156}, // 255*0.587 ≈ 150
		{"blue", 0, 0, 255, 24, 34},    // 255*0.114 ≈ 29
	}
	for _, c := range cases {
		lum := frameLuminance(solidJPEG(t, c.r, c.g, c.b, 64, 36))
		if lum == nil {
			t.Fatalf("%s: luminance nil", c.name)
		}
		if *lum < c.wantMin || *lum > c.wantMax {
			t.Errorf("%s: luminance = %v, want [%v, %v]", c.name, *lum, c.wantMin, c.wantMax)
		}
	}
	if got := frameLuminance([]byte("not a jpeg")); got != nil {
		t.Errorf("corrupt frame: luminance = %v, want nil", *got)
	}
}

func TestFancyUpsampleH2V2(t *testing.T) {
	// 3x3 色度平面 → 6x6：libjpeg h2v2_fancy_upsample 的整数口径
	// （列和 3·近+远，偶列 +8、奇列 +7，>>4；上下边沿复制行）。
	// 期望值手算（列和法），并用 muse 上 Python 的 libjpeg 模拟核对过。
	plane := []uint8{
		0, 100, 200,
		50, 150, 250,
		200, 100, 50,
	}
	got := fancyUpsampleH2V2(plane, 3, 3, 3)
	want := []uint8{
		0, 25, 75, 125, 175, 200,
		13, 37, 88, 137, 188, 212,
		38, 62, 113, 162, 213, 237,
		88, 100, 125, 153, 184, 200,
		163, 150, 125, 109, 103, 100,
		200, 175, 125, 87, 63, 50,
	}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("res[%d] = %d, want %d", i, got[i], w)
		}
	}
}

func TestYccToRGB(t *testing.T) {
	// libjpeg jdcolor.c 查表口径：中性点恒等；彩色值由 Python 按
	// 同表算出（FIX 常数 91881/116130/46802/22554）。
	cases := []struct {
		y, cb, cr uint8
		r, g, b   uint8
	}{
		{128, 128, 128, 128, 128, 128},
		{100, 200, 50, 0, 131, 228},
		{200, 30, 230, 255, 161, 26},
		{0, 0, 0, 0, 135, 0},
		{255, 255, 255, 255, 121, 255},
	}
	for _, c := range cases {
		r, g, b := yccToRGB(c.y, c.cb, c.cr)
		if r != c.r || g != c.g || b != c.b {
			t.Errorf("yccToRGB(%d,%d,%d) = (%d,%d,%d), want (%d,%d,%d)",
				c.y, c.cb, c.cr, r, g, b, c.r, c.g, c.b)
		}
	}
}

func TestBlurHashMJPEGFrame(t *testing.T) {
	// 真实 MJPEG 落图帧（对拍 item 3/4 的落图字节）：Python PIL 算出
	// 的哈希。Go 的 image/jpeg 最近邻色度上采样会在此翻一位数字，
	// fancy 上采样须逐字一致。
	cases := []struct {
		file string
		want string
	}{
		{"testdata/frame3.jpg", "L~J[hk#yXMz6o#X2WWaPfzbIaxag"},
		{"testdata/frame4.jpg", "L~J[hn,$jYz6t7X3W.j0bIWCX5ah"},
	}
	for _, c := range cases {
		got := EncodeBlurHashFile(c.file)
		if got == nil {
			t.Fatalf("%s: EncodeBlurHashFile returned nil", c.file)
		}
		if *got != c.want {
			t.Errorf("%s: blurhash = %q, want %q", c.file, *got, c.want)
		}
	}
}

func TestBlurHashVector(t *testing.T) {
	// 向量由 muse 上 Python blurhash_util.encode_from_file 对同一张
	// testdata 图算出（见 tools/workers-parity/episodestill/README
	// 的向量生成办法）；Go 实现须逐字一致。PNG 是无损格式，两边
	// 解码像素逐字相同，只考 Lanczos 缩略＋DCT＋base83 三段。
	cases := []struct {
		file string
		want string
	}{
		{"testdata/gradient.png", "L#HVCs2jwzX5l?WGjue;gKfkfQfj"},
		{"testdata/noisy.png", "L2F6C6_Lt5}w}_O@-4tHVgMo#YI."},
	}
	for _, c := range cases {
		got := EncodeBlurHashFile(c.file)
		if got == nil {
			t.Fatalf("%s: EncodeBlurHashFile returned nil", c.file)
		}
		if *got != c.want {
			t.Errorf("%s: blurhash = %q, want %q", c.file, *got, c.want)
		}
	}
}

func TestThumbnailTargetSize(t *testing.T) {
	// 期望值由 muse 上 PIL Image.thumbnail((32,32)) 实测；
	// 1000x675 一例专验 floor/ceil 择优（PIL 取 22，简单截断得 21）。
	cases := []struct {
		w, h, wantW, wantH int
	}{
		{1000, 675, 32, 22},
		{640, 360, 32, 18},
		{1920, 1080, 32, 18},
		{1000, 1500, 21, 32},
		{64, 48, 32, 24},
		{20, 10, 20, 10},
		{40, 10, 32, 8},
		{1000, 600, 32, 19},
		{500, 333, 32, 21},
	}
	for _, c := range cases {
		gotW, gotH := thumbnailTargetSize(c.w, c.h, 32, 32)
		if gotW != c.wantW || gotH != c.wantH {
			t.Errorf("thumbnailTargetSize(%d,%d) = (%d,%d), want (%d,%d)",
				c.w, c.h, gotW, gotH, c.wantW, c.wantH)
		}
	}
}

func TestReduceAverage(t *testing.T) {
	// 期望值由 Pillow Reduce.c 的定点公式
	// (sum+divider/2)*floor(2^32/(256*divider))>>24 逐项算出；
	// 10x10 恰 .5 向下（5050→50）、2x2 恰 .5 向上（2→1）是同一公式
	// 的两面（乘数精确与否），见规格 §11.2。
	cases := []struct {
		sum, divider, want int
	}{
		{5050, 100, 50},
		{5051, 100, 51},
		{5049, 100, 50},
		{5150, 100, 51},
		{2, 4, 1},
		{6, 4, 2},
		{10, 4, 3},
		{18, 36, 0},
		{32, 64, 1},
		{72, 144, 0},
		{200, 400, 0},
	}
	for _, c := range cases {
		if got := reduceAverage(c.sum, c.divider); int(got) != c.want {
			t.Errorf("reduceAverage(%d, %d) = %d, want %d", c.sum, c.divider, got, c.want)
		}
	}
}

func TestReduceBox(t *testing.T) {
	// 期望值由 muse 上 PIL Image.reduce 实测：块均值半向上舍入，
	// 边缘块按实际像素数除。
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	vals := [4][4]uint8{{0, 0, 0, 0}, {0, 3, 1, 1}, {1, 1, 2, 2}, {1, 2, 2, 3}}
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			v := vals[y][x]
			img.SetRGBA(x, y, color.RGBA{R: v, G: v, B: v, A: 0xFF})
		}
	}
	got := reduceBox(img, 2, 2)
	want := [2][2]uint8{{1, 1}, {1, 2}}
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			r, _, _, _ := got.At(x, y).RGBA()
			if uint8(r>>8) != want[y][x] {
				t.Errorf("reduceBox(%d,%d) = %d, want %d", x, y, r>>8, want[y][x])
			}
		}
	}
	// 5x1 行 factor 2 → 3 列：[15, 35, 50]（末块只 1 像素）。
	row := image.NewRGBA(image.Rect(0, 0, 5, 1))
	for x, v := range []uint8{10, 20, 30, 40, 50} {
		row.SetRGBA(x, 0, color.RGBA{R: v, G: v, B: v, A: 0xFF})
	}
	gotRow := reduceBox(row, 2, 2)
	for x, w := range []uint8{15, 35, 50} {
		r, _, _, _ := gotRow.At(x, 0).RGBA()
		if uint8(r>>8) != w {
			t.Errorf("reduceBox row %d = %d, want %d", x, r>>8, w)
		}
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := truncateRunes("abc", 255); got != "abc" {
		t.Errorf("short: %q", got)
	}
	long := ""
	for i := 0; i < 300; i++ {
		long += "中"
	}
	if got := truncateRunes(long, 255); len([]rune(got)) != 255 {
		t.Errorf("long: %d runes, want 255", len([]rune(got)))
	}
}
