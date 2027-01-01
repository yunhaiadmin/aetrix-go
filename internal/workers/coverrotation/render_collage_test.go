package coverrotation

import (
	"bytes"
	"context"
	"image"
	"os"
	"path/filepath"
	"testing"

	"github.com/gen2brain/webp"
)

// 友站式撕纸拼贴模板（collage）回归：2026-12-10 用户拍板，15 个库
// 的封面全部切到该模板；无图库走同设计语言的纯文字兜底。
// 样张真源：goals/aetrix-go/hidden_files/library-cover-redesign/
// friend-style/index.html（量测值表）与 gen_friend.py。

// decodeCover 解码一张封面 WebP（测试探针用）。
func decodeCover(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := webp.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("webp decode: %v", err)
	}
	return img
}

// px8 取像素的 8 位 RGB。
func px8(img image.Image, x, y int) (int, int, int) {
	r, g, b, _ := img.At(x, y).RGBA()
	return int(r >> 8), int(g >> 8), int(b >> 8)
}

// isCream 判奶油色：奶油 (233,226,210) 的 R-B 差约 23；白字抗锯
// 齿边缘（白与深色底混合）R≈G≈B、R-B<12，须排除，否则兜底图
// 的手写体边缘会被误数成奶油。
func isCream(r, g, b int) bool {
	return r >= 210 && r <= 253 && g >= 200 && g <= 246 &&
		b >= 185 && b <= 230 && r-b >= 12 && r-g >= 0 && r-g <= 15
}

// nearColor 逐通道容差比较（webp 有损＋纯 Go 解码器暗色提亮，
// 容差放宽到 16/20：纯 Go webp 解码器对暗色有提亮）。
func nearColor(r, g, b int, want [3]int, tol int) bool {
	return abs(r-want[0]) <= tol && abs(g-want[1]) <= tol && abs(b-want[2]) <= tol
}

func TestCollageWordMapping(t *testing.T) {
	rose := [3]int{217, 79, 122}
	orangeRed := [3]int{191, 77, 43}
	amber := [3]int{232, 145, 46}
	cases := []struct {
		name string
		word string
		end  [3]int
	}{
		{"动漫", "Anime", rose},        // 样张实测映射
		{"欧美剧", "Drama", amber},      // 样张实测映射
		{"华语电影", "Movie", orangeRed}, // 样张实测映射
		{"动画电影", "Anime", rose},
		{"国产剧", "Drama", amber},
		{"日韩剧", "Drama", amber},
		{"综艺", "Show", amber},
		{"纪录片", "Docu", amber},
		{"儿童", "Kids", rose},
		{"演唱会", "Live", amber},
		{"影库", "Movie", orangeRed},
		{"热门剧集", "Drama", amber},
		{"本周热门剧集", "Drama", amber},
		{"外语电影", "Movie", orangeRed},
		{"高分电影", "Movie", orangeRed},
		{"未知库", "Movie", orangeRed},
	}
	for _, c := range cases {
		word, end := collageWord(c.name)
		if word != c.word {
			t.Errorf("collageWord(%q) = %q, want %q", c.name, word, c.word)
		}
		if [3]int{int(end.R), int(end.G), int(end.B)} != c.end {
			t.Errorf("collageWord(%q) end = %v, want %v", c.name, end, c.end)
		}
	}
}

// collageTestStore 造一个带横图的库：海报 3 张＋1280×720 横图。
func collageTestStore(t *testing.T, dir string, id int64) *fakeStore {
	t.Helper()
	posters := []string{
		writeTestJPEG(t, dir, "p1.jpg", 500, 750, 1),
		writeTestJPEG(t, dir, "p2.jpg", 500, 750, 2),
		writeTestJPEG(t, dir, "p3.jpg", 500, 750, 3),
	}
	backdrop := writeTestJPEG(t, dir, "bd.jpg", 1280, 720, 9)
	return &fakeStore{
		posters:  map[int64][]string{id: posters},
		backdrop: map[int64]string{id: backdrop},
	}
}

func TestTemplateCollageElements(t *testing.T) {
	dir := t.TempDir()
	store := collageTestStore(t, dir, 7)
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: repoFontDir(t)})
	lib := Library{ID: 7, GUID: "g7", Name: "动漫", CoverTemplate: sp("collage")}
	data, err := fr.RenderCoverCustom(context.Background(), store, lib, "collage", "动漫", "")
	if err != nil {
		t.Fatal(err)
	}
	if data == nil {
		t.Fatal("collage render returned nil")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if format != "webp" || cfg.Width != CanvasW || cfg.Height != CanvasH {
		t.Fatalf("format=%s size=%dx%d, want webp 1920x1080", format, cfg.Width, cfg.Height)
	}
	img := decodeCover(t, data)

	// 底色：右下角空白区是友站实测 #171D37。
	if r, g, b := px8(img, 1700, 1000); !nearColor(r, g, b, [3]int{23, 29, 55}, 16) {
		t.Errorf("navy pixel = (%d,%d,%d), want ~(23,29,55)", r, g, b)
	}
	// 撕边奶油带：右撕边带与底撕边带各扫一个区域、数奶油像素——
	// 锯齿边带抖动（±9~11px），单点探针不稳；带子连续穿过该区，
	// 区域计数才可靠。奶油色 (233,226,210) 容差 20。
	creamIn := func(x0, x1, y0, y1 int) int {
		n := 0
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				r, g, b := px8(img, x, y)
				if isCream(r, g, b) {
					n++
				}
			}
		}
		return n
	}
	if n := creamIn(940, 1070, 380, 420); n < 50 {
		t.Errorf("right torn-edge cream pixels = %d, want 50+", n)
	}
	if n := creamIn(0, 300, 1000, 1050); n < 100 {
		t.Errorf("bottom torn-edge cream pixels = %d, want 100+", n)
	}
	// 左图区是横图内容，不是底色。
	if r, g, b := px8(img, 500, 500); nearColor(r, g, b, [3]int{23, 29, 55}, 16) {
		t.Errorf("photo pixel = (%d,%d,%d), want hero content, not navy", r, g, b)
	}
	// 胶带：带内像素比带外同区邻点明显更亮（半透明灰白 112/255）。
	lum := func(x, y int) int {
		r, g, b := px8(img, x, y)
		return (r + g + b) / 3
	}
	if got, want := lum(193, 140), lum(241, 140); got < want+25 {
		t.Errorf("tape luminance = %d, neighbor = %d, want tape brighter by 25+", got, want)
	}
	// 渐变大写：caps 区内应有成规模的渐变色墨迹，且左紫右暖。
	gradCount := 0
	leftR, leftN, rightR, rightN := 0, 0, 0, 0
	for y := 515; y < 610; y++ {
		for x := 1150; x < 1850; x++ {
			r, g, b := px8(img, x, y)
			if r >= 90 && r <= 220 && g >= 60 && g <= 150 && b >= 100 && b <= 160 {
				gradCount++
				if x < 1380 {
					leftR += r
					leftN++
				} else if x > 1620 {
					rightR += r
					rightN++
				}
			}
		}
	}
	if gradCount < 150 {
		t.Errorf("gradient caps ink pixels = %d, want 150+", gradCount)
	}
	if leftN > 0 && rightN > 0 && rightR/rightN < leftR/leftN+20 {
		t.Errorf("gradient direction: left mean R = %d, right mean R = %d, want right redder by 20+",
			leftR/leftN, rightR/rightN)
	}
	// 手写体：script 区应有成规模的白墨。
	scriptCount := 0
	for y := 280; y < 440; y++ {
		for x := 1100; x < 1900; x++ {
			r, g, b := px8(img, x, y)
			if r > 200 && g > 200 && b > 200 {
				scriptCount++
			}
		}
	}
	if scriptCount < 100 {
		t.Errorf("script white pixels = %d, want 100+", scriptCount)
	}
	// 中文库名：48px 白字应有墨迹。
	nameCount := 0
	for y := 679; y < 740; y++ {
		for x := 1300; x < 1700; x++ {
			r, g, b := px8(img, x, y)
			if r > 200 && g > 200 && b > 200 {
				nameCount++
			}
		}
	}
	if nameCount < 50 {
		t.Errorf("library name white pixels = %d, want 50+", nameCount)
	}
}

// TestRenderCoverAllLibrariesUseCollage 生产 15 个库的已存模板是
// poster/visual 各半，RenderCover 必须全部出拼贴图（底色＋奶油
// 带探针），不再按已存模板出旧版式。
func TestRenderCoverAllLibrariesUseCollage(t *testing.T) {
	dir := t.TempDir()
	libs := []struct {
		name, tpl string
	}{
		{"动漫", "poster"}, {"国产剧", "poster"}, {"欧美剧", "poster"},
		{"日韩剧", "poster"}, {"综艺", "poster"}, {"纪录片", "poster"},
		{"儿童", "poster"}, {"华语电影", "visual"}, {"外语电影", "visual"},
		{"动画电影", "visual"}, {"演唱会", "visual"}, {"影库", "visual"},
		{"高分电影", "visual"}, {"热门剧集", "poster"}, {"本周热门剧集", "poster"},
	}
	store := &fakeStore{
		posters:  map[int64][]string{},
		backdrop: map[int64]string{},
	}
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: repoFontDir(t)})
	for i, lb := range libs {
		id := int64(i + 1)
		posters := []string{
			writeTestJPEG(t, dir, "p1.jpg", 500, 750, 1),
			writeTestJPEG(t, dir, "p2.jpg", 500, 750, 2),
			writeTestJPEG(t, dir, "p3.jpg", 500, 750, 3),
		}
		backdrop := writeTestJPEG(t, dir, "bd.jpg", 1280, 720, 9)
		store.posters[id] = posters
		store.backdrop[id] = backdrop
		ct := "tvshows"
		if lb.tpl == "visual" {
			ct = "movies"
		}
		lib := Library{ID: id, GUID: "g", Name: lb.name, CollectionType: &ct,
			CoverTemplate: sp(lb.tpl), CoverTitle: sp("{library}")}
		data, err := fr.RenderCover(context.Background(), store, lib)
		if err != nil {
			t.Fatalf("%s: RenderCover err = %v", lb.name, err)
		}
		if data == nil {
			t.Fatalf("%s: RenderCover returned nil", lb.name)
		}
		img := decodeCover(t, data)
		if r, g, b := px8(img, 1700, 1000); !nearColor(r, g, b, [3]int{23, 29, 55}, 16) {
			t.Errorf("%s: navy pixel = (%d,%d,%d), want collage bg", lb.name, r, g, b)
		}
		// 撕边奶油带：区域计数（见 TestTemplateCollageElements 注释，
		// 单点探针扛不住锯齿抖动）。
		creamCount := 0
		for y := 380; y < 420; y++ {
			for x := 940; x < 1070; x++ {
				r, g, b := px8(img, x, y)
				if isCream(r, g, b) {
					creamCount++
				}
			}
		}
		if creamCount < 50 {
			t.Errorf("%s: right torn-edge cream pixels = %d, want 50+", lb.name, creamCount)
		}
	}
}

// TestRenderCoverNoPostersFallsBackToText 无图库不再返回 nil（失败
// 保旧），而是出同设计语言的纯文字兜底：深色底＋三行字、无照片、
// 无撕边奶油带。
func TestRenderCoverNoPostersFallsBackToText(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{posters: map[int64][]string{}, backdrop: map[int64]string{}}
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: repoFontDir(t)})
	ct := "tvshows"
	lib := Library{ID: 7, GUID: "g7", Name: "无图库", CollectionType: &ct,
		CoverTemplate: sp("poster"), CoverTitle: sp("{library}")}
	data, err := fr.RenderCover(context.Background(), store, lib)
	if err != nil {
		t.Fatal(err)
	}
	if data == nil {
		t.Fatal("no-poster library must fall back to text cover, got nil")
	}
	img := decodeCover(t, data)
	// 左图区是底色（无照片）。
	if r, g, b := px8(img, 500, 500); !nearColor(r, g, b, [3]int{23, 29, 55}, 16) {
		t.Errorf("fallback photo area = (%d,%d,%d), want navy", r, g, b)
	}
	// 左下角无奶油带（区域计数，兜底图全程无撕边）。
	creamCount := 0
	for y := 380; y < 420; y++ {
		for x := 940; x < 1070; x++ {
			r, g, b := px8(img, x, y)
			if isCream(r, g, b) {
				creamCount++
			}
		}
	}
	if creamCount > 5 {
		t.Errorf("fallback cream pixels = %d, want ~0", creamCount)
	}
	// 三行字在位（居中版式，x 居中 960 附近；caps 区放宽到全宽扫）。
	whiteIn := func(x0, x1, y0, y1 int) int {
		n := 0
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				r, g, b := px8(img, x, y)
				if r > 200 && g > 200 && b > 200 {
					n++
				}
			}
		}
		return n
	}
	if n := whiteIn(700, 1250, 280, 440); n < 100 {
		t.Errorf("fallback script white pixels = %d, want 100+", n)
	}
	if n := whiteIn(700, 1250, 679, 740); n < 50 {
		t.Errorf("fallback name white pixels = %d, want 50+", n)
	}
	gradCount := 0
	for y := 515; y < 610; y++ {
		for x := 500; x < 1450; x++ {
			r, g, b := px8(img, x, y)
			if r >= 90 && r <= 220 && g >= 60 && g <= 150 && b >= 100 && b <= 160 {
				gradCount++
			}
		}
	}
	if gradCount < 150 {
		t.Errorf("fallback gradient caps ink pixels = %d, want 150+", gradCount)
	}
}

// TestRenderCoverCustomLegacyTemplateNoPostersFallsBackToText 旧样式
// 名 + 无海报：与 collage 一样走纯文字兜底，不再返回 nil。
func TestRenderCoverCustomLegacyTemplateNoPostersFallsBackToText(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{posters: map[int64][]string{}, backdrop: map[int64]string{}}
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: repoFontDir(t)})
	ct := "tvshows"
	lib := Library{ID: 7, GUID: "g7", Name: "无图库", CollectionType: &ct,
		CoverTemplate: sp("poster")}
	data, err := fr.RenderCoverCustom(context.Background(), store, lib, "poster", "无图库", "")
	if err != nil {
		t.Fatal(err)
	}
	if data == nil {
		t.Error("legacy template with no posters must fall back to text cover, got nil")
	}
}

// TestCollageScriptFontRequired 拼贴模板带标题时手写体缺失必须响亮
// 失败（ErrFontUnavailable），不许出缺手写体的半成品图。
func TestCollageScriptFontRequired(t *testing.T) {
	dir := t.TempDir()
	// 只放 Noto 两档、不放 GreatVibes 的字体目录。
	fontDir := filepath.Join(dir, "noto-only")
	if err := os.MkdirAll(fontDir, 0o755); err != nil {
		t.Fatal(err)
	}
	repo, err := filepath.Abs(repoFontDir(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"NotoSansSC-Bold.ttf", "NotoSansSC-Regular.ttf"} {
		if err := os.Symlink(filepath.Join(repo, name), filepath.Join(fontDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	store := collageTestStore(t, dir, 7)
	fr := NewFileRenderer(Config{ImageDir: dir, FontDir: fontDir})
	ct := "movies"
	lib := Library{ID: 7, GUID: "g7", Name: "电影库", CollectionType: &ct,
		CoverTemplate: sp("poster"), CoverTitle: sp("{library}")}
	if _, err := fr.RenderCover(context.Background(), store, lib); err == nil {
		t.Fatal("missing script font must fail loudly, got nil error")
	} else if !isErrFontUnavailable(err) {
		t.Fatalf("err = %v, want ErrFontUnavailable", err)
	}
}

func isErrFontUnavailable(err error) bool {
	for err != nil {
		if err == ErrFontUnavailable {
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
