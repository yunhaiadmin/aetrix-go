package episodestill

import (
	"bytes"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"os"
	"strings"
)

// BlurHash 编码（backend/emby_server/blurhash_util.py 的纯 Go 移植）。
//
// 口径（与 Python 逐字一致）：分量固定 4×3、哈希长 28 字符；先把图
// 缩到至多 32×32（LANCZOS）再做 DCT；sRGB ↔ 线性走标准分段函数；
// DC 打包平均色、AC 以 signPow 量化。解码在前端，本包只负责编码。
const (
	blurBase83 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz#$%*+,-.:;=?@[]^_{|}~"
	blurXComp  = 4
	blurYComp  = 3
	blurWork   = 32
)

func encode83(value, length int) string {
	out := make([]byte, length)
	for i := 1; i <= length; i++ {
		digit := (value / pow83(length-i)) % 83
		out[i-1] = blurBase83[digit]
	}
	return string(out)
}

func pow83(n int) int {
	v := 1
	for i := 0; i < n; i++ {
		v *= 83
	}
	return v
}

func srgbToLinear(b int) float64 {
	v := float64(b) / 255.0
	if v <= 0.04045 {
		return v / 12.92
	}
	return math.Pow((v+0.055)/1.055, 2.4)
}

func linearToSRGB(value float64) int {
	v := math.Max(0, math.Min(1, value))
	if v <= 0.0031308 {
		return int(v*12.92*255 + 0.5)
	}
	return int((1.055*math.Pow(v, 1/2.4)-0.055)*255 + 0.5)
}

func signPow(value, exponent float64) float64 {
	return math.Copysign(math.Pow(math.Abs(value), exponent), value)
}

// encodeBlurHashImage 把一张已解码的图编成 BlurHash 字符串（调用方
// 保证已解码；与 Python encode_image 同口径）。
func encodeBlurHashImage(img image.Image) string {
	rgb := toRGBA(img)
	thumb := thumbnailResize(rgb, blurWork, blurWork)
	width := thumb.Bounds().Dx()
	height := thumb.Bounds().Dy()

	// 线性空间像素阵列（一次性换算，DCT 内层只做乘加）。
	linear := make([][][3]float64, height)
	for y := 0; y < height; y++ {
		linear[y] = make([][3]float64, width)
		for x := 0; x < width; x++ {
			r, g, b, _ := thumb.At(thumb.Bounds().Min.X+x, thumb.Bounds().Min.Y+y).RGBA()
			linear[y][x] = [3]float64{srgbToLinear(int(r >> 8)), srgbToLinear(int(g >> 8)), srgbToLinear(int(b >> 8))}
		}
	}

	var components [][3]float64
	for cy := 0; cy < blurYComp; cy++ {
		for cx := 0; cx < blurXComp; cx++ {
			normalisation := 2.0
			if cx == 0 && cy == 0 {
				normalisation = 1.0
			}
			scale := normalisation / float64(width*height)
			var r, g, b float64
			for y := 0; y < height; y++ {
				basisY := math.Cos(math.Pi * float64(cy) * float64(y) / float64(height))
				if basisY == 0.0 {
					continue
				}
				for x := 0; x < width; x++ {
					basis := math.Cos(math.Pi*float64(cx)*float64(x)/float64(width)) * basisY
					pr, pg, pb := linear[y][x][0], linear[y][x][1], linear[y][x][2]
					r += basis * pr
					g += basis * pg
					b += basis * pb
				}
			}
			components = append(components, [3]float64{r * scale, g * scale, b * scale})
		}
	}

	dc := components[0]
	ac := components[1:]
	sizeFlag := (blurXComp - 1) + (blurYComp-1)*9
	var out strings.Builder
	out.WriteString(encode83(sizeFlag, 1))
	var actualMax float64
	if len(ac) > 0 {
		maxAC := 0.0
		for _, comp := range ac {
			for _, v := range comp {
				if math.Abs(v) > maxAC {
					maxAC = math.Abs(v)
				}
			}
		}
		quantMax := int(maxAC*166 - 0.5)
		if quantMax < 0 {
			quantMax = 0
		}
		if quantMax > 82 {
			quantMax = 82
		}
		actualMax = float64(quantMax+1) / 166.0
		out.WriteString(encode83(quantMax, 1))
	} else {
		actualMax = 1.0
		out.WriteString(encode83(0, 1))
	}
	dcPacked := (linearToSRGB(dc[0]) << 16) + (linearToSRGB(dc[1]) << 8) + linearToSRGB(dc[2])
	out.WriteString(encode83(dcPacked, 4))
	for _, comp := range ac {
		packed := 0
		for _, channel := range comp {
			q := int(math.Floor(signPow(channel/actualMax, 0.5)*9 + 9.5))
			if q < 0 {
				q = 0
			}
			if q > 18 {
				q = 18
			}
			packed = packed*19 + q
		}
		out.WriteString(encode83(packed, 2))
	}
	return out.String()
}

// EncodeBlurHashFile 从本地图片文件算 BlurHash；文件缺失/损坏/格式
// 不支持 → nil（与 Python encode_from_file 同口径）。
func EncodeBlurHashFile(path string) *string {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	img, err := decodeImage(data)
	if err != nil {
		return nil
	}
	h := encodeBlurHashImage(img)
	return &h
}

// decodeImage 按 PIL/libjpeg 的口径解码图片字节。
//
// Go 的 image/jpeg 对 4:2:0 等下采样 JPEG 返回 *image.YCbCr，其 At()
// 做最近邻色度上采样；而 libjpeg 用 fancy 上采样（可分离三角滤波，
// 整数偏置抖动）。锐利彩色边缘处两者可差 ~10 级，足以翻转 BlurHash
// 的一位数字（对拍 item 3/4 实证）。本函数对 YCbCr 复现 libjpeg 的
// fancy 上采样（jdsample.c：h2v2/h2v1/h1v2，整数 +8/+7、+1/+2 偏置）
// 与 YCbCr→RGB 整数查表（jdcolor.c），与 PIL 的实测在纯色 4:4:4 上
// 逐像素一致；PNG 与罕见采样（411/410）走标准解码。
//
// 残差：Go 1.27 的 IDCT（Loeffler 11 乘法）与 libjpeg islow 的定点
// 舍入不同，真实照片约 0.8% 像素差 ±1–3（4:4:4 实证 1747/230400），
// 经缩略平均后偶尔翻转 BlurHash 一位量子。纯 Go 无法逐字节消除
// （须分叉 image/jpeg 重写 IDCT），见规格 §11.2。
func decodeImage(data []byte) (image.Image, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	yc, ok := img.(*image.YCbCr)
	if !ok {
		return img, nil
	}
	switch yc.SubsampleRatio {
	case image.YCbCrSubsampleRatio444,
		image.YCbCrSubsampleRatio422,
		image.YCbCrSubsampleRatio420,
		image.YCbCrSubsampleRatio440:
		return ycbcrToRGBA(yc), nil
	default:
		return img, nil
	}
}

// yccTables 是 libjpeg jdcolor.c 的 YCbCr→RGB 整数查表。
// FIX(x) = int(x*65536+0.5)：1.402→91881、1.772→116130、
// 0.71414→46802、0.34414→22554；ONE_HALF=32768。
var (
	yccCrRTab [256]int32
	yccCbBTab [256]int32
	yccCrGTab [256]int32
	yccCbGTab [256]int32
)

func init() {
	for i := 0; i < 256; i++ {
		x := int32(i - 128)
		yccCrRTab[i] = (91881*x + 32768) >> 16
		yccCbBTab[i] = (116130*x + 32768) >> 16
		yccCrGTab[i] = -46802 * x
		yccCbGTab[i] = -22554*x + 32768
	}
}

// yccToRGB 是 libjpeg ycc_rgb_convert 的内层口径：R/B 查预舍入表，
// G 把两项未舍入乘积相加后再移位；结果钳到 [0,255]。
func yccToRGB(y, cb, cr uint8) (r, g, b uint8) {
	r = clampIntByte(int(y) + int(yccCrRTab[cr]))
	g = clampIntByte(int(y) + int((yccCbGTab[cb]+yccCrGTab[cr])>>16))
	b = clampIntByte(int(y) + int(yccCbBTab[cb]))
	return r, g, b
}

func clampIntByte(v int) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

// ycbcrToRGBA 把 *image.YCbCr 按 libjpeg 口径转成 *image.RGBA：
// 下采样色度先 fancy 上采样（整数），再查表换算。输出尺寸与原图同。
func ycbcrToRGBA(yc *image.YCbCr) *image.RGBA {
	b := yc.Rect
	w, h := b.Dx(), b.Dy()
	out := image.NewRGBA(b)
	cw := (w + 1) / 2
	ch := (h + 1) / 2
	var cbUp, crUp []uint8
	switch yc.SubsampleRatio {
	case image.YCbCrSubsampleRatio420:
		cbUp = fancyUpsampleH2V2(yc.Cb, yc.CStride, cw, ch)
		crUp = fancyUpsampleH2V2(yc.Cr, yc.CStride, cw, ch)
	case image.YCbCrSubsampleRatio422:
		cbUp = fancyUpsampleH2V1(yc.Cb, yc.CStride, cw, h)
		crUp = fancyUpsampleH2V1(yc.Cr, yc.CStride, cw, h)
	case image.YCbCrSubsampleRatio440:
		cbUp = fancyUpsampleH1V2(yc.Cb, yc.CStride, w, ch)
		crUp = fancyUpsampleH1V2(yc.Cr, yc.CStride, w, ch)
	default: // 4:4:4：色度已是全分辨率
		cbUp = yc.Cb
		crUp = yc.Cr
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			yy := yc.Y[(b.Min.Y+y)*yc.YStride+(b.Min.X+x)]
			cb := cbUp[y*w+x]
			cr := crUp[y*w+x]
			r, g, bl := yccToRGB(yy, cb, cr)
			out.SetRGBA(b.Min.X+x, b.Min.Y+y, color.RGBA{R: r, G: g, B: bl, A: 0xFF})
		}
	}
	return out
}

// fancyUpsampleH2V2 是 libjpeg h2v2_fancy_upsample（jdsample.c）的整数
// 口径：列和 colsum=3·近行+远行，偶列偏置 +8、奇列 +7，整体 >>4
// （9/16、3/16、3/16、1/16 三角核＋有序抖动）；上下边沿复制行。
// inW≤2 时 libjpeg 不用 fancy，退回最近邻复制。
func fancyUpsampleH2V2(plane []uint8, stride, inW, inH int) []uint8 {
	outW, outH := 2*inW, 2*inH
	out := make([]uint8, outW*outH)
	if inW <= 2 {
		for y := 0; y < outH; y++ {
			for x := 0; x < outW; x++ {
				out[y*outW+x] = plane[(y/2)*stride+x/2]
			}
		}
		return out
	}
	for inrow := 0; inrow < inH; inrow++ {
		for v := 0; v < 2; v++ {
			j1 := inrow - 1
			if v == 1 {
				j1 = inrow + 1
			}
			if j1 < 0 {
				j1 = 0
			}
			if j1 > inH-1 {
				j1 = inH - 1
			}
			colsum := make([]int, inW)
			for j := 0; j < inW; j++ {
				colsum[j] = int(plane[inrow*stride+j])*3 + int(plane[j1*stride+j])
			}
			orow := out[(2*inrow+v)*outW:]
			orow[0] = uint8((colsum[0]*4 + 8) >> 4)
			orow[1] = uint8((colsum[0]*3 + colsum[1] + 7) >> 4)
			for j := 1; j < inW-1; j++ {
				orow[2*j] = uint8((colsum[j]*3 + colsum[j-1] + 8) >> 4)
				orow[2*j+1] = uint8((colsum[j]*3 + colsum[j+1] + 7) >> 4)
			}
			orow[2*(inW-1)] = uint8((colsum[inW-1]*3 + colsum[inW-2] + 8) >> 4)
			orow[2*(inW-1)+1] = uint8((colsum[inW-1]*4 + 7) >> 4)
		}
	}
	return out
}

// fancyUpsampleH2V1 是 libjpeg h2v1_fancy_upsample 的整数口径：
// 首列原值、(3·近+远+2)>>2，通列偶位 (3·近+左+1)>>2、奇位
// (3·近+右+2)>>2，末列 (3·近+左+1)>>2 与原值。
func fancyUpsampleH2V1(plane []uint8, stride, inW, inH int) []uint8 {
	outW := 2 * inW
	out := make([]uint8, outW*inH)
	if inW <= 2 {
		for y := 0; y < inH; y++ {
			for x := 0; x < outW; x++ {
				out[y*outW+x] = plane[y*stride+x/2]
			}
		}
		return out
	}
	for y := 0; y < inH; y++ {
		row := plane[y*stride : y*stride+inW]
		orow := out[y*outW:]
		orow[0] = row[0]
		orow[1] = uint8((int(row[0])*3 + int(row[1]) + 2) >> 2)
		for j := 1; j < inW-1; j++ {
			orow[2*j] = uint8((int(row[j])*3 + int(row[j-1]) + 1) >> 2)
			orow[2*j+1] = uint8((int(row[j])*3 + int(row[j+1]) + 2) >> 2)
		}
		orow[2*(inW-1)] = uint8((int(row[inW-1])*3 + int(row[inW-2]) + 1) >> 2)
		orow[2*(inW-1)+1] = row[inW-1]
	}
	return out
}

// fancyUpsampleH1V2 是 libjpeg h1v2_fancy_upsample 的整数口径：
// (3·近行+远行+偏置)>>2，上行偏置 1、下行偏置 2；上下边沿复制行。
func fancyUpsampleH1V2(plane []uint8, stride, inW, inH int) []uint8 {
	outH := 2 * inH
	out := make([]uint8, inW*outH)
	for inrow := 0; inrow < inH; inrow++ {
		for v := 0; v < 2; v++ {
			j1 := inrow - 1
			bias := 1
			if v == 1 {
				j1 = inrow + 1
				bias = 2
			}
			if j1 < 0 {
				j1 = 0
			}
			if j1 > inH-1 {
				j1 = inH - 1
			}
			orow := out[(2*inrow+v)*inW:]
			for x := 0; x < inW; x++ {
				orow[x] = uint8((int(plane[inrow*stride+x])*3 + int(plane[j1*stride+x]) + bias) >> 2)
			}
		}
	}
	return out
}

// toRGBA 把任意 image 转成 *image.RGBA（8 位/通道）。
func toRGBA(img image.Image) *image.RGBA {
	if r, ok := img.(*image.RGBA); ok {
		return r
	}
	b := img.Bounds()
	out := image.NewRGBA(b)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			out.Set(x, y, img.At(x, y))
		}
	}
	return out
}

// thumbnailTargetSize 是 PIL Image.thumbnail((32,32)) 的尺寸口径
// （preserve_aspect_ratio）：按长宽比在 floor/ceil 中选更保真的一方；
// 两边都 ≤32 时不缩放。
func thumbnailTargetSize(w, h, maxW, maxH int) (int, int) {
	if maxW >= w && maxH >= h {
		return w, h
	}
	aspect := float64(w) / float64(h)
	if float64(maxW)/float64(maxH) >= aspect {
		n := roundAspect(float64(maxH)*aspect, func(n int) float64 {
			return math.Abs(aspect - float64(n)/float64(maxH))
		})
		return n, maxH
	}
	n := roundAspect(float64(maxW)/aspect, func(n int) float64 {
		if n == 0 {
			return 0
		}
		return math.Abs(aspect - float64(maxW)/float64(n))
	})
	return maxW, n
}

// roundAspect 在 floor/ceil 中按 key 选更小者（平局取 floor，与 Python
// min(floor, ceil, key=key) 一致），再钳到 ≥1。
func roundAspect(number float64, key func(int) float64) int {
	fl, ce := int(math.Floor(number)), int(math.Ceil(number))
	best := fl
	if key(ce) < key(fl) {
		best = ce
	}
	if best < 1 {
		best = 1
	}
	return best
}

// thumbnailResize 是 PIL Image.thumbnail((32,32), LANCZOS) 的完整口径：
// 先按 reducing_gap=2.0 做整数倍 box 预缩（Image.reduce），再 Lanczos
// 缩到目标尺寸。单次 Lanczos 直缩 20 倍与 PIL 的两段式结果差得远
// （对拍 item 3/4 实证：316/576 像素差），必须走两段式。
func thumbnailResize(src *image.RGBA, maxW, maxH int) *image.RGBA {
	inW := src.Bounds().Dx()
	inH := src.Bounds().Dy()
	outW, outH := thumbnailTargetSize(inW, inH, maxW, maxH)
	if outW == inW && outH == inH {
		return src
	}
	// reducing_gap=2.0：factor = int(原尺寸/目标尺寸/2.0)，不足 1 取 1。
	fx := int(float64(inW) / float64(outW) / 2.0)
	if fx < 1 {
		fx = 1
	}
	fy := int(float64(inH) / float64(outH) / 2.0)
	if fy < 1 {
		fy = 1
	}
	img := src
	if fx > 1 || fy > 1 {
		img = reduceBox(img, fx, fy)
	}
	return resizeLanczosTo(img, outW, outH)
}

// reduceMultiplier 是 Pillow Reduce.c 的 division_UINT32(divider, 8)：
// floor(2^32 / (256*divider))，即近似 2^24/divider 的定点乘数。
func reduceMultiplier(divider int) uint32 {
	return uint32(float64(uint64(1)<<32) / float64(256*divider))
}

// reduceAverage 是 Pillow 各 reduce 路径的统一均值公式
// （ImagingReduceNxN/2x2/3x3/5x5/1xN 与 ImagingReduceCorners）：
// (sum + divider/2) * multiplier >> 24。定点乘法近似除法：
// divider 为 2 的幂时乘数精确、等价半向上舍入；其余 divider
// 乘数略小、恰 .5 处向下——这就是 2x2 半向上、10x10 半向下的根源。
// 乘积恒 < 2^32（≤255.5×2^24），uint32 不溢出。
func reduceAverage(sum, divider int) uint8 {
	return uint8((uint32(sum+divider/2) * reduceMultiplier(divider)) >> 24)
}

// reduceBox 是 Pillow Image.reduce((fx, fy)) 的口径：fx×fy 块内均值，
// 用 reduceAverage；边缘块只含剩余像素、divider 取实际像素数
// （与 ImagingReduceCorners 同款：末列 divider=余宽×fy、
// 末行 divider=fx×余高、角 divider=余宽×余高）；输出尺寸向上取整。
func reduceBox(src *image.RGBA, fx, fy int) *image.RGBA {
	b := src.Bounds()
	inW, inH := b.Dx(), b.Dy()
	outW := (inW + fx - 1) / fx
	outH := (inH + fy - 1) / fy
	out := image.NewRGBA(image.Rect(0, 0, outW, outH))
	for y := 0; y < outH; y++ {
		y0 := y * fy
		y1 := (y + 1) * fy
		if y1 > inH {
			y1 = inH
		}
		for x := 0; x < outW; x++ {
			x0 := x * fx
			x1 := (x + 1) * fx
			if x1 > inW {
				x1 = inW
			}
			divider := (x1 - x0) * (y1 - y0)
			var sr, sg, sb int
			for yy := y0; yy < y1; yy++ {
				for xx := x0; xx < x1; xx++ {
					r, g, bl, _ := src.At(b.Min.X+xx, b.Min.Y+yy).RGBA()
					sr += int(r >> 8)
					sg += int(g >> 8)
					sb += int(bl >> 8)
				}
			}
			out.SetRGBA(x, y, color.RGBA{
				R: reduceAverage(sr, divider),
				G: reduceAverage(sg, divider),
				B: reduceAverage(sb, divider),
				A: 0xFF,
			})
		}
	}
	return out
}

// resizeLanczosTo 把图用 Lanczos-3 缩到指定的 outW×outH（调用方已算好目标尺寸）。
func resizeLanczosTo(src *image.RGBA, outW, outH int) *image.RGBA {
	inW := src.Bounds().Dx()
	inH := src.Bounds().Dy()
	if outW == inW && outH == inH {
		return src
	}
	// 横向：每行 inW → outW。
	mid := image.NewRGBA(image.Rect(0, 0, outW, inH))
	for y := 0; y < inH; y++ {
		for x := 0; x < outW; x++ {
			r, g, b := resamplePixel(src, x, y, inW, outW, true)
			mid.SetRGBA(x, y, colorRGBA(r, g, b))
		}
	}
	// 纵向：每列 inH → outH。
	out := image.NewRGBA(image.Rect(0, 0, outW, outH))
	for y := 0; y < outH; y++ {
		for x := 0; x < outW; x++ {
			r, g, b := resamplePixel(mid, y, x, inH, outH, false)
			out.SetRGBA(x, y, colorRGBA(r, g, b))
		}
	}
	return out
}

func colorRGBA(r, g, b float64) color.RGBA {
	return color.RGBA{R: clampByte(r), G: clampByte(g), B: clampByte(b), A: 0xFF}
}

func clampByte(v float64) uint8 {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(math.Round(v))
}

// resamplePixel 在一维方向上做 Lanczos-3 采样：out 是沿采样轴的输出
// 坐标，fixed 是另一轴的固定坐标。horizontal=true 时对 src 的第 fixed
// 行、输出列 out 采样；否则对第 fixed 列、输出行 out 采样。
func resamplePixel(src *image.RGBA, out, fixed, inN, outN int, horizontal bool) (float64, float64, float64) {
	scale := float64(inN) / float64(outN)
	support := 3.0
	if scale > 1 {
		support = 3.0 * scale
	}
	center := (float64(out)+0.5)*scale - 0.5
	xmin := int(center - support + 0.5)
	if xmin < 0 {
		xmin = 0
	}
	xmax := int(center + support + 0.5)
	if xmax > inN {
		xmax = inN
	}
	var sumW, sumR, sumG, sumB float64
	for i := xmin; i < xmax; i++ {
		w := lanczosKernel((float64(i) - center) / scale)
		if w == 0 {
			continue
		}
		var r, g, bb uint32
		if horizontal {
			r, g, bb, _ = src.At(src.Bounds().Min.X+i, src.Bounds().Min.Y+fixed).RGBA()
		} else {
			r, g, bb, _ = src.At(src.Bounds().Min.X+fixed, src.Bounds().Min.Y+i).RGBA()
		}
		sumW += w
		sumR += w * float64(r>>8)
		sumG += w * float64(g>>8)
		sumB += w * float64(bb>>8)
	}
	if sumW == 0 {
		return 0, 0, 0
	}
	return sumR / sumW, sumG / sumW, sumB / sumW
}

func lanczosKernel(x float64) float64 {
	if x == 0 {
		return 1
	}
	if x < -3 || x >= 3 {
		return 0
	}
	return sinc(x) * sinc(x/3)
}

func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	x *= math.Pi
	return math.Sin(x) / x
}
