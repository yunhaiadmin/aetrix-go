package coverrotation

import (
	"fmt"
	"image"
	"image/color"
	imagedraw "image/draw"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/yunhaiadmin/aetrix-go/internal/errgroup"
	"golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

// renderBands 是渲染内部的行分带并行度（有界：min(8, GOMAXPROCS)）。
// 全画布逐像素效果（暗角/底影/微光/渐隐/混合）按行分带并发，数学
// 口径与串行逐行完全一致，只改调度不改结果。
func renderBands(n int) int {
	b := runtime.GOMAXPROCS(0)
	if b > 8 {
		b = 8
	}
	if b > n {
		b = n
	}
	if b < 1 {
		b = 1
	}
	return b
}

// parallelBands 把 [0,n) 切成若干连续带并发执行 fn(lo,hi)。
// fn 只许写自己带内的行（不同带写不相交的像素行，安全）。
func parallelBands(n int, fn func(lo, hi int)) {
	bands := renderBands(n)
	if bands <= 1 {
		fn(0, n)
		return
	}
	step := (n + bands - 1) / bands
	var g errgroup.Group
	for lo := 0; lo < n; lo += step {
		lo, hi := lo, min(lo+step, n)
		g.Go(func() error {
			fn(lo, hi)
			return nil
		})
	}
	_ = g.Wait()
}

// 本文件是拼贴渲染的底层工具：像素合成、cover-fit 裁切、字体加载
// 与排字（旧 poster/visual/filmstrip 模板专用的暗角/投影等效果已
// 随模板一并删除）。

// toOpaque 把任意解码图转成不透明 RGBA：取未预乘的 RGB 通道、丢弃
// alpha（与 PIL convert("RGB") 的语义一致）。
func toOpaque(src image.Image) *image.RGBA {
	b := src.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	parallelBands(b.Dy(), func(y0, y1 int) {
		for y := y0; y < y1; y++ {
			for x := 0; x < b.Dx(); x++ {
				c := color.NRGBAModel.Convert(src.At(b.Min.X+x, b.Min.Y+y)).(color.NRGBA)
				out.SetRGBA(x, y, color.RGBA{c.R, c.G, c.B, 255})
			}
		}
	})
	return out
}

// fillAll 把整个图填成一色。
func fillAll(img *image.RGBA, c color.RGBA) {
	draw.Draw(img, img.Bounds(), image.NewUniform(c), image.Point{}, draw.Src)
}

// coverFit 复刻 _cover_fit：等比缩放（max 填满）＋居中/锚点裁切。
// 缩放核用 CatmullRom（Python 为 Lanczos，核不同像素有差，尺寸与
// 取景逐项一致）；缩放后尺寸的 int() 截断口径与 Python 一致。
func coverFit(src image.Image, boxW, boxH int, anchor float64) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	scale := math.Max(float64(boxW)/float64(w), float64(boxH)/float64(h))
	nw := int(float64(w) * scale)
	nh := int(float64(h) * scale)
	if nw < boxW { // 浮点截断的边界保护（Python crop 会补黑边，差异 ≤1px）
		nw = boxW
	}
	if nh < boxH {
		nh = boxH
	}
	big := image.NewRGBA(image.Rect(0, 0, nw, nh))
	draw.CatmullRom.Scale(big, big.Bounds(), src, b, draw.Src, nil)
	left := (nw - boxW) / 2
	top := int(float64(nh-boxH) * anchor)
	out := image.NewRGBA(image.Rect(0, 0, boxW, boxH))
	draw.Draw(out, out.Bounds(), big, image.Pt(left, top), draw.Src)
	return out
}

// ---- 字体 ----

// fontLoader 按 Python _font 的口径加载 NotoSansSC：找得到就缓存，
// 找不到返回 nil。注意：nil 只供「显式无字渲染」时省略文字；带标题
// 的渲染入口（renderWith）会先用 available 校验，缺字体直接报错，
// 不许再静默出无字图（2026-12-04 字体随阶段目录重建丢失、三天无字
// 封面无人察觉的教训——此处刻意偏离 Python 的静默省略口径）。
type fontLoader struct {
	dirs []string

	mu    sync.Mutex
	fonts map[bool]*sfnt.Font
	faces map[faceKey]font.Face

	// script 是拼贴模板的手写体 GreatVibes（第三档，2026-12-10
	// 引入）；与 Noto 两档同口径，nil 也缓存。
	scriptFont   *sfnt.Font
	scriptLoaded bool
	scriptFaces  map[int]font.Face

	// version / verLoaded：三档字体文件的版本串（size＋mtime），进
	// 拼贴框架缓存键与 hero 指纹；懒算一次，字体文件被替换时自动
	// 让缓存/指纹失配。
	version   string
	verLoaded bool
}

type faceKey struct {
	size int
	bold bool
}

func newFontLoader(cfg Config) *fontLoader {
	var dirs []string
	if cfg.FontDir != "" {
		dirs = []string{cfg.FontDir}
	} else {
		dirs = []string{"/usr/local/share/aetrix/fonts", "assets/fonts"}
		if exe, err := os.Executable(); err == nil {
			dirs = append(dirs, filepath.Join(filepath.Dir(exe), "assets", "fonts"))
		}
	}
	return &fontLoader{
		dirs:        dirs,
		fonts:       make(map[bool]*sfnt.Font),
		faces:       make(map[faceKey]font.Face),
		scriptFaces: make(map[int]font.Face),
	}
}

func (l *fontLoader) fontLocked(bold bool) *sfnt.Font {
	if f, ok := l.fonts[bold]; ok {
		return f
	}
	name := "NotoSansSC-Regular.ttf"
	if bold {
		name = "NotoSansSC-Bold.ttf"
	}
	var parsed *sfnt.Font
	for _, dir := range l.dirs {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		if f, err := opentype.Parse(data); err == nil {
			parsed = f
			break
		}
	}
	l.fonts[bold] = parsed // nil 也缓存：与 Python _font_cache 同口径
	return parsed
}

// available 报告指定粗细的字体是否成功加载（缺失/解析失败为
// false）。渲染入口据此在排字前响亮失败，而不是画完才发现没字。
func (l *fontLoader) available(bold bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fontLocked(bold) != nil
}

// face 取一个指定字号的 Face；字体不可用返回 nil。
func (l *fontLoader) face(size int, bold bool) font.Face {
	key := faceKey{size: size, bold: bold}
	l.mu.Lock()
	defer l.mu.Unlock()
	if f, ok := l.faces[key]; ok {
		return f
	}
	f := l.fontLocked(bold)
	var face font.Face
	if f != nil {
		if fc, err := opentype.NewFace(f, &opentype.FaceOptions{
			Size: float64(size), DPI: 72, Hinting: font.HintingFull,
		}); err == nil {
			face = fc
		}
	}
	l.faces[key] = face
	return face
}

// fontScriptLocked 取手写体 GreatVibes（拼贴模板用）；nil 也缓存，
// 与 fontLocked 同口径。
func (l *fontLoader) fontScriptLocked() *sfnt.Font {
	if l.scriptLoaded {
		return l.scriptFont
	}
	l.scriptLoaded = true
	var parsed *sfnt.Font
	for _, dir := range l.dirs {
		data, err := os.ReadFile(filepath.Join(dir, "GreatVibes-Regular.ttf"))
		if err != nil {
			continue
		}
		if f, err := opentype.Parse(data); err == nil {
			parsed = f
			break
		}
	}
	l.scriptFont = parsed
	return parsed
}

// availableScript 报告手写体是否成功加载（缺失/解析失败为 false）。
func (l *fontLoader) availableScript() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fontScriptLocked() != nil
}

// versionKey 返回当前三档字体文件的版本串（按查找目录顺序取首个存在
// 的文件，记 name@size:mtimeUnixNano；缺失记 none）。字体文件被替换
// 后版本串变，框架缓存键与 hero 指纹随之失效、重新出图。结果懒算
// 一次（字体解析本身也只做一次，运行中换字体需重启才生效，同口径）。
func (l *fontLoader) versionKey() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.verLoaded {
		return l.version
	}
	l.verLoaded = true
	parts := make([]string, 0, 3)
	for _, name := range []string{"NotoSansSC-Bold.ttf", "NotoSansSC-Regular.ttf", "GreatVibes-Regular.ttf"} {
		id := name + "@none"
		for _, dir := range l.dirs {
			p := filepath.Join(dir, name)
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
				id = fmt.Sprintf("%s@%d:%d", name, fi.Size(), fi.ModTime().UnixNano())
				break
			}
		}
		parts = append(parts, id)
	}
	l.version = strings.Join(parts, "|")
	return l.version
}

// faceScript 取指定字号的手写体 Face；字体不可用返回 nil。
func (l *fontLoader) faceScript(size int) font.Face {
	l.mu.Lock()
	defer l.mu.Unlock()
	if f, ok := l.scriptFaces[size]; ok {
		return f
	}
	f := l.fontScriptLocked()
	var face font.Face
	if f != nil {
		if fc, err := opentype.NewFace(f, &opentype.FaceOptions{
			Size: float64(size), DPI: 72, Hinting: font.HintingFull,
		}); err == nil {
			face = fc
		}
	}
	l.scriptFaces[size] = face
	return face
}

// faceDrawMu 串行化一切 Face 的量测与排字：opentype.Face 内部有
// 字形掩膜缓存、不支持并发使用——两个 goroutine 同时拿缓存里的
// 同一个 Face 排字会在 image/draw.drawGlyphOver 里 index out of
// range（2026-11-30 并发压测实证：30 库并发 4 偶发 panic 丢库）。
// 排字只占单张渲染的一小部分，串行化对吞吐无感。
var faceDrawMu sync.Mutex

// drawText 在 (x, y) 处排字：y 的口径与 PIL draw.text 默认锚点一致
// （ascender 顶端），内部换算到基线。
func drawText(dst *image.RGBA, text string, face font.Face, x, y float64, c color.Color) {
	faceDrawMu.Lock()
	defer faceDrawMu.Unlock()
	drawTextLocked(dst, text, face, x, y, c)
}

func drawTextLocked(dst *image.RGBA, text string, face font.Face, x, y float64, c color.Color) {
	m := face.Metrics()
	d := &font.Drawer{
		Dst:  dst,
		Src:  image.NewUniform(c),
		Face: face,
		Dot: fixed.Point26_6{
			X: fixed.Int26_6(x * 64),
			Y: fixed.Int26_6(y*64) + m.Ascent,
		},
	}
	d.DrawString(text)
}

// drawSpacedText 复刻 _spaced_text：逐字排字距。
func drawSpacedText(dst *image.RGBA, text string, face font.Face, x, y float64, c color.Color, spacing float64) {
	drawSpacedTextTo(dst, text, face, x, y, image.NewUniform(c), spacing)
}

// drawSpacedTextTo 是 drawSpacedText 的通用版：逐字排字距到任意
// draw.Image（渐变字 mask 用 Alpha＋白源）。y 口径与 drawText
// 一致（ascender 顶）。
func drawSpacedTextTo(dst imagedraw.Image, text string, face font.Face, x, y float64, src image.Image, spacing float64) {
	faceDrawMu.Lock()
	defer faceDrawMu.Unlock()
	m := face.Metrics()
	cx := x
	for _, ch := range text {
		s := string(ch)
		d := &font.Drawer{
			Dst:  dst,
			Src:  src,
			Face: face,
			Dot: fixed.Point26_6{
				X: fixed.Int26_6(cx * 64),
				Y: fixed.Int26_6(y*64) + m.Ascent,
			},
		}
		d.DrawString(s)
		dd := &font.Drawer{Face: face}
		cx += float64(dd.MeasureString(s))/64 + spacing
	}
}

// measureSpacedText 量带字距的字串总宽（逐字 advance＋字距）。
func measureSpacedText(face font.Face, s string, spacing float64) float64 {
	faceDrawMu.Lock()
	defer faceDrawMu.Unlock()
	d := &font.Drawer{Face: face}
	w := 0.0
	n := 0
	for _, ch := range s {
		w += float64(d.MeasureString(string(ch))) / 64
		n++
	}
	if n > 1 {
		w += spacing * float64(n-1)
	}
	return w
}

// inkBounds 返回字符串的墨盒（相对排字原点，单位像素）与上升量。
// Face 非并发安全：量测全程持 faceDrawMu。
func inkBounds(face font.Face, s string) (minX, minY, maxX, maxY, ascent float64) {
	faceDrawMu.Lock()
	defer faceDrawMu.Unlock()
	b, _ := font.BoundString(face, s)
	m := face.Metrics()
	return float64(b.Min.X) / 64, float64(b.Min.Y) / 64,
		float64(b.Max.X) / 64, float64(b.Max.Y) / 64,
		float64(m.Ascent) / 64
}

// inkTopOffset 是 drawText/drawSpacedText 的 y（ascender 顶）到墨
// 盒顶的下移量：墨盒顶 = y + Ascent + Min.Y（Min.Y 为负）。
func inkTopOffset(face font.Face, s string) float64 {
	_, minY, _, _, ascent := inkBounds(face, s)
	return ascent + minY
}

// inkCenterOffset 是 y（ascender 顶）到墨盒垂直中心的下移量。
func inkCenterOffset(face font.Face, s string) float64 {
	_, minY, _, maxY, ascent := inkBounds(face, s)
	return ascent + (minY+maxY)/2
}

// drawTextInkCentered 按墨盒中心定位排字（手写体英文词用，与生
// 成器“先量墨盒再摆”的口径一致）。
func drawTextInkCentered(dst *image.RGBA, face font.Face, s string, cx, cy float64, c color.Color) {
	minX, _, maxX, _, _ := inkBounds(face, s)
	x := cx - (minX+maxX)/2
	y := cy - inkCenterOffset(face, s)
	drawText(dst, s, face, x, y, c)
}
