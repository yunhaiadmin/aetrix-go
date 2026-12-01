// posterkit.go 是 tg_bot 海报渲染的底层工具（字体加载、渐变、
// 圆角、排字、cover 裁切、旋转）。与 workers/coverrotation 的
// imaging 同口径各持一份（横切副本收敛债见 business-spec §16）。
// 像素级与 PIL 不逐点等价（重采样/抗锯齿/模糊实现不同），版式、
// 尺寸与文案逐项对齐 Python rank_poster / playrank_poster。
package tgbot

import (
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"sync"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

// ---- 字体 ----

type posterFontLoader struct {
	dirs  []string
	mu    sync.Mutex
	fonts map[bool]*sfnt.Font
	faces map[posterFaceKey]font.Face
}

type posterFaceKey struct {
	size int
	bold bool
}

var posterFonts = newPosterFontLoader()

func newPosterFontLoader() *posterFontLoader {
	var dirs []string
	if d := os.Getenv("AETRIX_TG_FONT_DIR"); d != "" {
		dirs = append(dirs, d)
	}
	dirs = append(dirs, "/usr/local/share/aetrix/fonts", "assets/fonts")
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs,
			filepath.Join(filepath.Dir(exe), "assets", "fonts"),
			filepath.Join(filepath.Dir(exe), "..", "assets", "fonts"))
	}
	return &posterFontLoader{
		dirs:  dirs,
		fonts: map[bool]*sfnt.Font{},
		faces: map[posterFaceKey]font.Face{},
	}
}

func (l *posterFontLoader) fontLocked(bold bool) *sfnt.Font {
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
	l.fonts[bold] = parsed
	return parsed
}

// face 取指定字号的 Face；字体不可用回 nil（调用方省略文字）。
func (l *posterFontLoader) face(size int, bold bool) font.Face {
	key := posterFaceKey{size: size, bold: bold}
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

var posterFaceMu sync.Mutex

// posterMeasure 量字符串排印宽度（像素）；face 为 nil 回 0。
func posterMeasure(face font.Face, s string) float64 {
	if face == nil {
		return 0
	}
	posterFaceMu.Lock()
	defer posterFaceMu.Unlock()
	d := &font.Drawer{Face: face}
	return float64(d.MeasureString(s)) / 64
}

// posterDrawText 在 (x, y) 排字：y 与 PIL draw.text 默认锚点
// 一致（ascender 顶端），内部换算基线。
func posterDrawText(dst *image.RGBA, text string, face font.Face, x, y float64, c color.Color) {
	if face == nil {
		return
	}
	posterFaceMu.Lock()
	defer posterFaceMu.Unlock()
	m := face.Metrics()
	d := &font.Drawer{
		Dst:  dst,
		Src:  image.NewUniform(c),
		Face: face,
		Dot: fixed.Point26_6{
			X: fixed.Int26_6(math.Round(x * 64)),
			Y: fixed.Int26_6(math.Round(y*64)) + m.Ascent,
		},
	}
	d.DrawString(text)
}

// posterDrawTextLM 以左中锚（PIL anchor="lm"）排字。
func posterDrawTextLM(dst *image.RGBA, text string, face font.Face, x, centerY float64, c color.Color) {
	if face == nil {
		return
	}
	m := face.Metrics()
	height := float64(m.Ascent+m.Descent) / 64
	posterDrawText(dst, text, face, x, centerY-height/2, c)
}

// posterDrawTextCenter 以中心锚（PIL anchor="mm"）排字。
func posterDrawTextCenter(dst *image.RGBA, text string, face font.Face, cx, cy float64, c color.Color) {
	if face == nil {
		return
	}
	w := posterMeasure(face, text)
	m := face.Metrics()
	height := float64(m.Ascent+m.Descent) / 64
	posterDrawText(dst, text, face, cx-w/2, cy-height/2, c)
}

// posterFitText 对齐 rank_poster._fit_text：超宽截断加「…」。
func posterFitText(face font.Face, text string, maxWidth float64) string {
	if posterMeasure(face, text) <= maxWidth {
		return text
	}
	runes := []rune(text)
	for len(runes) > 0 && posterMeasure(face, string(runes)+"…") > maxWidth {
		runes = runes[:len(runes)-1]
	}
	return string(runes) + "…"
}

// posterSpacedText 对齐 rank_poster._draw_spaced_text（逐字＋字距）。
func posterSpacedText(dst *image.RGBA, x, y float64, text string, face font.Face, c color.Color, gap float64) {
	for _, ch := range text {
		s := string(ch)
		posterDrawText(dst, s, face, x, y, c)
		x += posterMeasure(face, s) + gap
	}
}

// ---- 画布 ----

func rgb(r, g, b uint8) color.RGBA { return color.RGBA{r, g, b, 255} }

func lerpColor(a, b color.RGBA, t float64) color.RGBA {
	return color.RGBA{
		uint8(float64(a.R) + (float64(b.R)-float64(a.R))*t),
		uint8(float64(a.G) + (float64(b.G)-float64(a.G))*t),
		uint8(float64(a.B) + (float64(b.B)-float64(a.B))*t),
		255,
	}
}

// fillGradientV 竖向渐变填充整幅（逐行 lerp，与 PIL 逐行 line 同口径）。
func fillGradientV(img *image.RGBA, top, bottom color.RGBA) {
	b := img.Bounds()
	h := b.Dy()
	for y := 0; y < h; y++ {
		t := 0.0
		if h > 1 {
			t = float64(y) / float64(h-1)
		}
		c := lerpColor(top, bottom, t)
		for x := 0; x < b.Dx(); x++ {
			img.SetRGBA(x, y, c)
		}
	}
}

// fillRect 实色矩形（含右下边界，与 PIL rectangle 的 inclusive 口径近似）。
func fillRect(img *image.RGBA, x0, y0, x1, y1 int, c color.RGBA) {
	b := img.Bounds()
	for y := y0; y <= y1; y++ {
		if y < b.Min.Y || y >= b.Max.Y {
			continue
		}
		for x := x0; x <= x1; x++ {
			if x < b.Min.X || x >= b.Max.X {
				continue
			}
			img.SetRGBA(x, y, c)
		}
	}
}

// fillEllipse 实色椭圆（bbox 口径同 PIL ellipse）。
func fillEllipse(img *image.RGBA, x0, y0, x1, y1 int, c color.RGBA) {
	cx := float64(x0+x1) / 2
	cy := float64(y0+y1) / 2
	rx := float64(x1-x0) / 2
	ry := float64(y1-y0) / 2
	if rx <= 0 || ry <= 0 {
		return
	}
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			dx := (float64(x) - cx) / rx
			dy := (float64(y) - cy) / ry
			if dx*dx+dy*dy <= 1 {
				img.SetRGBA(x, y, c)
			}
		}
	}
}

// strokeEllipse 椭圆描边（近似：内外椭圆差）。
func strokeEllipse(img *image.RGBA, x0, y0, x1, y1 int, c color.RGBA, width int) {
	cx := float64(x0+x1) / 2
	cy := float64(y0+y1) / 2
	rx := float64(x1-x0) / 2
	ry := float64(y1-y0) / 2
	if rx <= 0 || ry <= 0 {
		return
	}
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			dx := (float64(x) - cx) / rx
			dy := (float64(y) - cy) / ry
			d := dx*dx + dy*dy
			innerRx := rx - float64(width)
			innerRy := ry - float64(width)
			inside := false
			if innerRx > 0 && innerRy > 0 {
				ix := (float64(x) - cx) / innerRx
				iy := (float64(y) - cy) / innerRy
				inside = ix*ix+iy*iy <= 1
			}
			if d <= 1 && !inside {
				img.SetRGBA(x, y, c)
			}
		}
	}
}

// fillRoundRect 圆角矩形填充。
func fillRoundRect(img *image.RGBA, x0, y0, x1, y1, radius int, c color.RGBA) {
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			if !inRoundRect(x, y, x0, y0, x1, y1, radius) {
				continue
			}
			img.SetRGBA(x, y, c)
		}
	}
}

func inRoundRect(x, y, x0, y0, x1, y1, r int) bool {
	if x < x0 || x > x1 || y < y0 || y > y1 {
		return false
	}
	cx, cy := 0, 0
	switch {
	case x < x0+r && y < y0+r:
		cx, cy = x0+r, y0+r
	case x > x1-r && y < y0+r:
		cx, cy = x1-r, y0+r
	case x < x0+r && y > y1-r:
		cx, cy = x0+r, y1-r
	case x > x1-r && y > y1-r:
		cx, cy = x1-r, y1-r
	default:
		return true
	}
	dx, dy := x-cx, y-cy
	return dx*dx+dy*dy <= r*r
}

// strokeRect 矩形描边。
func strokeRect(img *image.RGBA, x0, y0, x1, y1 int, c color.RGBA, width int) {
	for i := 0; i < width; i++ {
		fillRect(img, x0+i, y0+i, x1-i, y0+i, c)
		fillRect(img, x0+i, y1-i, x1-i, y1-i, c)
		fillRect(img, x0+i, y0+i, x0+i, y1-i, c)
		fillRect(img, x1-i, y0+i, x1-i, y1-i, c)
	}
}

// hline 水平线。
func hline(img *image.RGBA, x0, x1, y int, c color.RGBA, width int) {
	for i := 0; i < width; i++ {
		fillRect(img, x0, y+i, x1, y+i, c)
	}
}

// blendOver 把 src 以 alpha 混合贴到 dst（PIL alpha_composite 的
// 单色/图层近似：src 为 RGBA，按其 alpha 逐像素混合）。
func blendOver(dst *image.RGBA, src *image.RGBA, dx, dy int) {
	b := src.Bounds()
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			sc := src.RGBAAt(x, y)
			if sc.A == 0 {
				continue
			}
			tx, ty := dx+x, dy+y
			if tx < 0 || ty < 0 || tx >= dst.Bounds().Dx() || ty >= dst.Bounds().Dy() {
				continue
			}
			dc := dst.RGBAAt(tx, ty)
			a := float64(sc.A) / 255
			dst.SetRGBA(tx, ty, color.RGBA{
				uint8(float64(sc.R)*a + float64(dc.R)*(1-a)),
				uint8(float64(sc.G)*a + float64(dc.G)*(1-a)),
				uint8(float64(sc.B)*a + float64(dc.B)*(1-a)),
				255,
			})
		}
	}
}

// rotateExpand 对齐 PIL Image.rotate(angle, expand=True) 的几何
// （逆时针为正；采样用双线性近似 BICUBIC）。
func rotateExpand(src *image.RGBA, angleDeg float64) *image.RGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	rad := angleDeg * math.Pi / 180
	cosA, sinA := math.Cos(rad), math.Sin(rad)
	nw := int(math.Ceil(math.Abs(float64(w)*cosA) + math.Abs(float64(h)*sinA)))
	nh := int(math.Ceil(math.Abs(float64(w)*sinA) + math.Abs(float64(h)*cosA)))
	out := image.NewRGBA(image.Rect(0, 0, nw, nh))
	// PIL rotate 为逆时针：输出坐标回源坐标用顺时针旋转。
	for y := 0; y < nh; y++ {
		for x := 0; x < nw; x++ {
			ox := float64(x) - float64(nw)/2
			oy := float64(y) - float64(nh)/2
			sx := ox*cosA - oy*sinA + float64(w)/2
			sy := ox*sinA + oy*cosA + float64(h)/2
			if sx < 0 || sy < 0 || sx >= float64(w-1) || sy >= float64(h-1) {
				continue
			}
			out.SetRGBA(x, y, bilinearAt(src, sx, sy))
		}
	}
	return out
}

func bilinearAt(src *image.RGBA, fx, fy float64) color.RGBA {
	x0, y0 := int(fx), int(fy)
	tx, ty := fx-float64(x0), fy-float64(y0)
	c00 := src.RGBAAt(x0, y0)
	c10 := src.RGBAAt(x0+1, y0)
	c01 := src.RGBAAt(x0, y0+1)
	c11 := src.RGBAAt(x0+1, y0+1)
	mix := func(get func(color.RGBA) uint8) uint8 {
		v := float64(get(c00))*(1-tx)*(1-ty) + float64(get(c10))*tx*(1-ty) +
			float64(get(c01))*(1-tx)*ty + float64(get(c11))*tx*ty
		return uint8(math.Round(v))
	}
	return color.RGBA{
		mix(func(c color.RGBA) uint8 { return c.R }),
		mix(func(c color.RGBA) uint8 { return c.G }),
		mix(func(c color.RGBA) uint8 { return c.B }),
		mix(func(c color.RGBA) uint8 { return c.A }),
	}
}

// coverDraw 对齐 playrank_poster._cover：等比放大居中裁切铺满。
func coverDraw(dst *image.RGBA, src image.Image, x, y, w, h int) {
	sb := src.Bounds()
	iw, ih := sb.Dx(), sb.Dy()
	if iw <= 0 || ih <= 0 {
		return
	}
	scale := math.Max(float64(w)/float64(iw), float64(h)/float64(ih))
	nw := int(math.Max(float64(w), math.Round(float64(iw)*scale)))
	nh := int(math.Max(float64(h), math.Round(float64(ih)*scale)))
	scaled := image.NewRGBA(image.Rect(0, 0, nw, nh))
	xdraw.CatmullRom.Scale(scaled, scaled.Bounds(), src, sb, xdraw.Over, nil)
	left := (nw - w) / 2
	top := (nh - h) / 2
	for yy := 0; yy < h; yy++ {
		for xx := 0; xx < w; xx++ {
			c := scaled.RGBAAt(left+xx, top+yy)
			c.A = 255
			dst.SetRGBA(x+xx, y+yy, c)
		}
	}
}

// boxBlur 可分离盒式模糊（playrank 背景辉光以此近似 PIL
// GaussianBlur，像素差不入对拍——见 §16）。
func boxBlur(src *image.RGBA, radius int) *image.RGBA {
	if radius <= 0 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	tmp := image.NewRGBA(b)
	out := image.NewRGBA(b)
	for pass := 0; pass < 2; pass++ {
		from, to := src, tmp
		if pass == 1 {
			from, to = tmp, out
		}
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				var sr, sg, sb, sa, n int
				for k := -radius; k <= radius; k++ {
					var c color.RGBA
					if pass == 0 {
						xx := clampInt(x+k, 0, w-1)
						c = from.RGBAAt(xx, y)
					} else {
						yy := clampInt(y+k, 0, h-1)
						c = from.RGBAAt(x, yy)
					}
					sr += int(c.R)
					sg += int(c.G)
					sb += int(c.B)
					sa += int(c.A)
					n++
				}
				to.SetRGBA(x, y, color.RGBA{
					uint8(sr / n), uint8(sg / n), uint8(sb / n), uint8(sa / n),
				})
			}
		}
	}
	return out
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
