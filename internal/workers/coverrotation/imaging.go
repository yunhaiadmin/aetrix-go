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

// 本文件是渲染的底层工具：像素合成、几何效果（暗角/底影/微光/渐隐/
// 投影/圆角边框）、cover-fit 裁切、字体加载与排字。效果参数逐项对
// 齐 Python library_cover_render.py 的 PIL 实现；近似点（高斯模糊的
// 实现方式、描边抗锯齿）只影响像素级细节，不影响版式与尺寸——
// 偏差口径见规格 §21.5。

var (
	colInk       = color.RGBA{13, 16, 24, 255}
	colAccent    = color.RGBA{212, 162, 78, 255}
	colTitleFill = color.RGBA{255, 255, 255, 255}
	colSubFill   = color.RGBA{170, 178, 192, 255}
)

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

// fillRect 填一个矩形区域为一色（不透明）。
func fillRect(img *image.RGBA, x, y, w, h int, c color.RGBA) {
	draw.Draw(img, image.Rect(x, y, x+w, y+h), image.NewUniform(c), image.Point{}, draw.Src)
}

// paste 把 src 不透明地贴到 dst 的 (x, y)。
func paste(dst, src *image.RGBA, x, y int) {
	r := image.Rect(x, y, x+src.Bounds().Dx(), y+src.Bounds().Dy())
	draw.Draw(dst, r, src, image.Point{}, draw.Src)
}

// blendOver 把颜色 (r,g,b) 以 alpha（0-255）合成到 dst 的 (x, y) 上。
func blendOver(dst *image.RGBA, x, y int, r, g, b uint8, alpha int) {
	if alpha <= 0 {
		return
	}
	if alpha > 255 {
		alpha = 255
	}
	i := dst.PixOffset(x, y)
	inv := 255 - alpha
	dst.Pix[i+0] = uint8((int(r)*alpha + int(dst.Pix[i+0])*inv) / 255)
	dst.Pix[i+1] = uint8((int(g)*alpha + int(dst.Pix[i+1])*inv) / 255)
	dst.Pix[i+2] = uint8((int(b)*alpha + int(dst.Pix[i+2])*inv) / 255)
	dst.Pix[i+3] = 255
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

// blendSolid 复刻 Image.blend(img, solid, alpha)：逐通道线性混合。
func blendSolid(img *image.RGBA, c color.RGBA, alpha float64) {
	b := img.Bounds()
	parallelBands(b.Dy(), func(y0, y1 int) {
		for y := y0; y < y1; y++ {
			for x := 0; x < b.Dx(); x++ {
				i := img.PixOffset(x, y)
				img.Pix[i+0] = uint8(float64(img.Pix[i+0])*(1-alpha) + float64(c.R)*alpha)
				img.Pix[i+1] = uint8(float64(img.Pix[i+1])*(1-alpha) + float64(c.G)*alpha)
				img.Pix[i+2] = uint8(float64(img.Pix[i+2])*(1-alpha) + float64(c.B)*alpha)
			}
		}
	})
}

// applyVignette 复刻 _apply_vignette：椭圆亮区＋高斯模糊的暗角。
// 掩膜在 1/8 分辨率上画椭圆再双线性放大（Python 是全分辨率画椭圆
// 再 radius=0.12W 的高斯模糊——边缘极软，低分放大视觉等价）。
func applyVignette(img *image.RGBA, strength float64) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	mw, mh := w/8, h/8
	small := image.NewGray(image.Rect(0, 0, mw, mh))
	cx, cy := float64(w)/2, float64(h)/2
	rx, ry := 0.75*float64(w), 1.05*float64(h)
	parallelBands(mh, func(y0, y1 int) {
		for y := y0; y < y1; y++ {
			for x := 0; x < mw; x++ {
				fx := (float64(x) + 0.5) * 8
				fy := (float64(y) + 0.5) * 8
				dx := (fx - cx) / rx
				dy := (fy - cy) / ry
				if dx*dx+dy*dy <= 1 {
					small.SetGray(x, y, color.Gray{255})
				}
			}
		}
	})
	mask := image.NewGray(image.Rect(0, 0, w, h))
	draw.BiLinear.Scale(mask, mask.Bounds(), small, small.Bounds(), draw.Src, nil)
	parallelBands(h, func(y0, y1 int) {
		for y := y0; y < y1; y++ {
			for x := 0; x < w; x++ {
				v := float64(mask.GrayAt(x, y).Y)
				inv := int((1 - v/255) * 255 * strength)
				if inv <= 0 {
					continue
				}
				i := img.PixOffset(x, y)
				keep := 255 - inv
				img.Pix[i+0] = uint8(int(img.Pix[i+0]) * keep / 255)
				img.Pix[i+1] = uint8(int(img.Pix[i+1]) * keep / 255)
				img.Pix[i+2] = uint8(int(img.Pix[i+2]) * keep / 255)
			}
		}
	})
}

// bottomShade 复刻 _bottom_shade：底部渐变压暗（指数 1.7）。
func bottomShade(img *image.RGBA, topRatio float64, alpha int) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	parallelBands(h, func(y0, y1 int) {
		for y := y0; y < y1; y++ {
			t := (float64(y)/float64(h) - topRatio) / (1 - topRatio)
			if t < 0 {
				t = 0
			}
			a := int(float64(alpha) * math.Pow(t, 1.7))
			if a <= 0 {
				continue
			}
			for x := 0; x < w; x++ {
				blendOver(img, x, y, 5, 8, 14, a)
			}
		}
	})
}

// topGlow 复刻 filmstrip 的顶部微光：(70,90,130) 自顶部向下衰减。
func topGlow(img *image.RGBA) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	parallelBands(h, func(y0, y1 int) {
		for y := y0; y < y1; y++ {
			a := int(26 * math.Max(0, 1-float64(y)/(float64(h)*0.7)))
			if a <= 0 {
				continue
			}
			for x := 0; x < w; x++ {
				blendOver(img, x, y, 70, 90, 130, a)
			}
		}
	})
}

// fadeEdge 复刻 poster 模板面板右缘渐隐：220px 宽、alpha 按
// 255*(1-fx/220)^1.4 衰减的墨色带，贴在 x0 起始处（Python 还做了一
// 次 radius=6 的高斯模糊，这里对 alpha 曲线做等效的滑动平均）。
func fadeEdge(img *image.RGBA, x0 int) {
	const width = 220
	profile := make([]int, width)
	for fx := 0; fx < width; fx++ {
		profile[fx] = int(255 * math.Pow(1-float64(fx)/width, 1.4))
	}
	smoothed := make([]int, width)
	for i := range profile {
		sum, n := 0, 0
		for k := -6; k <= 6; k++ {
			j := i + k
			if j < 0 {
				j = 0
			}
			if j >= width {
				j = width - 1
			}
			sum += profile[j]
			n++
		}
		smoothed[i] = sum / n
	}
	h := img.Bounds().Dy()
	parallelBands(width, func(x0b, x1b int) {
		for dx := x0b; dx < x1b; dx++ {
			a := smoothed[dx]
			if a <= 0 {
				continue
			}
			for y := 0; y < h; y++ {
				blendOver(img, x0+dx, y, colInk.R, colInk.G, colInk.B, a)
			}
		}
	})
}

// sdRoundedRect 是圆角矩形的有向距离场（中心 cx,cy，半宽高 hx,hy，
// 圆角 r）：内部为负、边界为 0、外部为正。
func sdRoundedRect(px, py, cx, cy, hx, hy, r float64) float64 {
	qx := math.Abs(px-cx) - (hx - r)
	qy := math.Abs(py-cy) - (hy - r)
	ax, ay := math.Max(qx, 0), math.Max(qy, 0)
	return math.Hypot(ax, ay) + math.Min(math.Max(qx, qy), 0) - r
}

// boxBlurGray 对单通道图做一次可分离盒式模糊（滑动窗口，边缘钳制）。
func boxBlurGray(src *image.Gray, radius int) *image.Gray {
	if radius <= 0 {
		return src
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	tmp := image.NewGray(b)
	out := image.NewGray(b)
	size := 2*radius + 1
	for y := 0; y < h; y++ {
		sum := 0
		for k := -radius; k <= radius; k++ {
			x := k
			if x < 0 {
				x = 0
			}
			sum += int(src.GrayAt(x, y).Y)
		}
		for x := 0; x < w; x++ {
			tmp.SetGray(x, y, color.Gray{uint8(sum / size)})
			xa := x - radius
			if xa < 0 {
				xa = 0
			}
			xb := x + radius + 1
			if xb >= w {
				xb = w - 1
			}
			sum += int(src.GrayAt(xb, y).Y) - int(src.GrayAt(xa, y).Y)
		}
	}
	for x := 0; x < w; x++ {
		sum := 0
		for k := -radius; k <= radius; k++ {
			y := k
			if y < 0 {
				y = 0
			}
			sum += int(tmp.GrayAt(x, y).Y)
		}
		for y := 0; y < h; y++ {
			out.SetGray(x, y, color.Gray{uint8(sum / size)})
			ya := y - radius
			if ya < 0 {
				ya = 0
			}
			yb := y + radius + 1
			if yb >= h {
				yb = h - 1
			}
			sum += int(tmp.GrayAt(x, yb).Y) - int(tmp.GrayAt(x, ya).Y)
		}
	}
	return out
}

// dropShadow 复刻 _drop_shadow：圆角矩形投影（radius=34、y 偏移 22、
// 不透明度 150、模糊半径 17）。在卡片周围的小图层上算距离场＋三遍
// 盒式模糊近似高斯，再合成黑色。
func dropShadow(img *image.RGBA, box image.Rectangle) {
	const (
		radius  = 34
		yOffset = 22
		opacity = 150
		blurRad = 17
		margin  = blurRad*3 + 4
	)
	lx0 := max(0, box.Min.X-margin)
	ly0 := max(0, box.Min.Y-margin)
	lx1 := min(img.Bounds().Dx(), box.Max.X+margin)
	ly1 := min(img.Bounds().Dy(), box.Max.Y+yOffset+margin)
	lw, lh := lx1-lx0, ly1-ly0
	if lw <= 0 || lh <= 0 {
		return
	}
	mask := image.NewGray(image.Rect(0, 0, lw, lh))
	cx := float64(box.Min.X+box.Max.X)/2 - float64(lx0)
	cy := float64(box.Min.Y+box.Max.Y)/2 + yOffset - float64(ly0)
	hx := float64(box.Dx()) / 2
	hy := float64(box.Dy()) / 2
	parallelBands(lh, func(y0, y1 int) {
		for y := y0; y < y1; y++ {
			for x := 0; x < lw; x++ {
				d := sdRoundedRect(float64(x)+0.5, float64(y)+0.5, cx, cy, hx, hy, radius)
				a := 0.5 - d
				if a < 0 {
					a = 0
				}
				if a > 1 {
					a = 1
				}
				mask.SetGray(x, y, color.Gray{uint8(a * 255)})
			}
		}
	})
	for i := 0; i < 3; i++ {
		mask = boxBlurGray(mask, blurRad/3)
	}
	parallelBands(lh, func(y0, y1 int) {
		for y := y0; y < y1; y++ {
			for x := 0; x < lw; x++ {
				a := int(mask.GrayAt(x, y).Y) * opacity / 255
				if a > 0 {
					blendOver(img, lx0+x, ly0+y, 0, 0, 0, a)
				}
			}
		}
	})
}

// strokeRoundedRect 复刻海报卡片的圆角细边框（radius=10、线宽 2、
// 白色＋给定 alpha）：用距离场抗锯齿描边。
func strokeRoundedRect(img *image.RGBA, box image.Rectangle, radius, width int, alpha int) {
	const pad = 3
	lx0 := max(0, box.Min.X-pad)
	ly0 := max(0, box.Min.Y-pad)
	lx1 := min(img.Bounds().Dx(), box.Max.X+pad)
	ly1 := min(img.Bounds().Dy(), box.Max.Y+pad)
	cx := float64(box.Min.X+box.Max.X) / 2
	cy := float64(box.Min.Y+box.Max.Y) / 2
	hx := float64(box.Dx()) / 2
	hy := float64(box.Dy()) / 2
	half := float64(width) / 2
	parallelBands(ly1-ly0, func(y0, y1 int) {
		for y := ly0 + y0; y < ly0+y1; y++ {
			for x := lx0; x < lx1; x++ {
				d := math.Abs(sdRoundedRect(float64(x)+0.5, float64(y)+0.5, cx, cy, hx, hy, float64(radius)))
				cov := half + 0.5 - d
				if cov < 0 {
					cov = 0
				}
				if cov > 1 {
					cov = 1
				}
				if cov > 0 {
					blendOver(img, x, y, 255, 255, 255, int(cov*float64(alpha)))
				}
			}
		}
	})
}

// drawLineH 画一条水平线（填充矩形近似 PIL 的 line+width）。
func drawLineH(img *image.RGBA, x0, x1, y int, c color.RGBA, width int) {
	top := y - width/2
	for yy := top; yy < top+width; yy++ {
		if yy < 0 || yy >= img.Bounds().Dy() {
			continue
		}
		for xx := x0; xx <= x1; xx++ {
			if xx < 0 || xx >= img.Bounds().Dx() {
				continue
			}
			blendOver(img, xx, yy, c.R, c.G, c.B, int(c.A))
		}
	}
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

// measureText 量字符串的排印宽度（像素）。
func measureText(face font.Face, s string) float64 {
	faceDrawMu.Lock()
	defer faceDrawMu.Unlock()
	d := &font.Drawer{Face: face}
	return float64(d.MeasureString(s)) / 64
}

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
