package thumbbackfill

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"image"
	_ "image/gif" // 注册 GIF 解码（首帧，与 Pillow 的 GIF 缩略同口径）
	"image/jpeg"
	_ "image/png" // 注册 PNG 解码
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	_ "golang.org/x/image/bmp" // 解码广度对齐 Pillow（BMP）
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff" // 解码广度对齐 Pillow（TIFF）
	_ "golang.org/x/image/webp" // 注册 WebP 解码
)

// 缩略图 JPEG 质量：与 Python _THUMB_QUALITY=82 逐字一致。
const thumbQuality = 82

// thumbWidths 复刻 Python thumb_widths：EMBY_THUMB_WIDTHS 逗号分隔，
// 每档钳 1..maxDim、去重保序；全非法时回落 [320]。
func thumbWidths(raw string, maxDim int) []int {
	if strings.TrimSpace(raw) == "" {
		raw = "160,320,600,640,1280"
	}
	var out []int
	for _, part := range strings.Split(raw, ",") {
		w, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		if w < 1 || w > maxDim {
			continue
		}
		dup := false
		for _, v := range out {
			if v == w {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, w)
		}
	}
	if len(out) == 0 {
		return []int{320}
	}
	return out
}

// snapWidth 复刻 Python _snap_to_configured_width：请求宽度吸附到
// 已配置档位——命中返回原值，否则取不小于请求宽度的最小档，都没有
// 取最大档；非法值（<=0）返回 nil（调用方回退原图）。
func snapWidth(widths []int, value int) *int {
	if value <= 0 {
		return nil
	}
	for _, w := range widths {
		if w == value {
			v := w
			return &v
		}
	}
	var larger []int
	for _, w := range widths {
		if w >= value {
			larger = append(larger, w)
		}
	}
	if len(larger) > 0 {
		m := larger[0]
		for _, w := range larger[1:] {
			if w < m {
				m = w
			}
		}
		return &m
	}
	m := widths[0]
	for _, w := range widths[1:] {
		if w > m {
			m = w
		}
	}
	return &m
}

// clampDim 复刻 Python _clamp_dim：非法/<=0 返回 nil，否则钳到 maxDim。
func clampDim(value, maxDim int) *int {
	if value <= 0 {
		return nil
	}
	v := value
	if v > maxDim {
		v = maxDim
	}
	return &v
}

// isCachedPath 判路径是否在本地图床目录内（Python is_cached_path：
// http 开头排除；绝对化后须以图床根目录＋分隔符为前缀）。
func isCachedPath(imageDir, path string) bool {
	if path == "" || strings.HasPrefix(path, "http") {
		return false
	}
	root, err := filepath.Abs(imageDir)
	if err != nil {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	return strings.HasPrefix(abs, root+string(os.PathSeparator))
}

// thumbVariantPath 复刻 Python thumb_variant_path（fmt 恒为 jpg，
// backfill 只生成 JPEG 变体）：图床内原图沿用文件名去后缀当
// digest；图床外原图用「绝对路径 + mtime + 大小」的 sha1。
func thumbVariantPath(imageDir, path string, width int) string {
	base := filepath.Base(path)
	digest := strings.TrimSuffix(base, filepath.Ext(base))
	if !isCachedPath(imageDir, path) {
		sig := path
		if st, err := os.Stat(path); err == nil {
			abs, _ := filepath.Abs(path)
			sig = abs + "|" + strconv.FormatInt(st.ModTime().Unix(), 10) + "|" + strconv.FormatInt(st.Size(), 10)
		} else if abs, err := filepath.Abs(path); err == nil {
			sig = abs
		}
		sum := sha1.Sum([]byte(sig))
		digest = hex.EncodeToString(sum[:])
	}
	return filepath.Join(imageDir, digest+"_w"+strconv.Itoa(width)+".jpg")
}

// resizedVariant 对齐 Python resized_variant（fmt=jpg 固定）：不需
// 要/失败回空串。口径与 readapi.resizedVariant 同款：宽度吸附档位、
// 已存在复用、同一变体单飞、策略检查（头/超大/已够小）、
// CatmullRom 缩放＋标准库 JPEG（质量 82）、tmp＋fsync＋rename。
// 与 Python 的差异见规格 §12.4（编码器与缩放核不同，字节不承诺
// 一致；尺寸与文件集一致）。
func (r *Runner) resizedVariant(ctx context.Context, path string, width int) string {
	w := clampDim(width, r.cfg.MaxDim)
	if w == nil {
		return ""
	}
	snapped := snapWidth(r.cfg.Widths, *w)
	if snapped == nil {
		return ""
	}
	if path == "" {
		return ""
	}
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
		return ""
	}
	target := thumbVariantPath(r.cfg.ImageDir, path, *snapped)
	if st, err := os.Stat(target); err == nil && st.Size() > 0 {
		return target
	}
	lockAny, _ := r.locks.LoadOrStore(target, &sync.Mutex{})
	lock := lockAny.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	if st, err := os.Stat(target); err == nil && st.Size() > 0 {
		return target
	}
	if err := r.generateThumb(ctx, path, target, *snapped); err != nil {
		return ""
	}
	return target
}

// generateThumb 解码 → 等比缩到宽度 box 内 → JPEG 编码落盘
// （临时文件 + fsync + rename）。失败返回 error，调用方按「没小图」
// 处理（不抛到轮次层）。
func (r *Runner) generateThumb(ctx context.Context, path, target string, boxW int) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	cfg, _, err := image.DecodeConfig(f)
	f.Close()
	if err != nil {
		return err
	}
	if int64(cfg.Width)*int64(cfg.Height) > r.cfg.MaxPixels {
		return fmt.Errorf("image too large")
	}
	boxH := 10000000
	if cfg.Width <= boxW && cfg.Height <= boxH {
		return fmt.Errorf("already small enough")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err = os.Open(path)
	if err != nil {
		return err
	}
	img, _, err := image.Decode(f)
	f.Close()
	if err != nil {
		return err
	}
	scaled := scaleToFit(img, boxW, boxH)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: thumbQuality}); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	tmp := target + ".part" + strconv.Itoa(os.Getpid()) + "." + strconv.FormatInt(r.tmpSeq.Add(1), 10)
	tf, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	if _, err := tf.Write(buf.Bytes()); err != nil {
		tf.Close()
		os.Remove(tmp)
		return err
	}
	if err := tf.Sync(); err != nil {
		tf.Close()
		os.Remove(tmp)
		return err
	}
	if err := tf.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// scaleToFit 等比缩小到 box 内（只缩不放），与 readapi.scaleToFit
// 同款 CatmullRom 缩放（Python 用 Lanczos——核不同，像素值有
// ±1 级差异，见规格 §12.4）。尺寸取整用四舍五入，与 Pillow
// thumbnail 一致（readapi 用截断；此处逐像素尺寸须与 Python
// 逐项对齐，故不复用 readapi 的截断版）。
func scaleToFit(img image.Image, boxW, boxH int) image.Image {
	b := img.Bounds()
	ow, oh := b.Dx(), b.Dy()
	scale := 1.0
	if boxW < ow {
		scale = float64(boxW) / float64(ow)
	}
	if boxH < oh {
		if s := float64(boxH) / float64(oh); s < scale {
			scale = s
		}
	}
	if scale >= 1.0 {
		return img
	}
	nw := int(math.Round(float64(ow) * scale))
	nh := int(math.Round(float64(oh) * scale))
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, b, draw.Over, nil)
	return dst
}
