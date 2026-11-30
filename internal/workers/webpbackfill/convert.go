package webpbackfill

import (
	"bytes"
	"image"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/gen2brain/webp"
	_ "golang.org/x/image/bmp"  // 解码广度对齐 Pillow（BMP）
	_ "golang.org/x/image/tiff" // 解码广度对齐 Pillow（TIFF）

	_ "image/gif"  // 注册 GIF 解码（仅用于格式识别，GIF 整类不转）
	_ "image/jpeg" // 注册 JPEG 解码
	_ "image/png"  // 注册 PNG 解码
)

// 本文件逐项对齐 Python image_store 的单图转换语义
// （_webp_sibling / _convert_file_to_webp / to_webp_bytes）：
//   - 已 .webp、已有非空 .webp 孪生（复用，幂等）→ 不重复编码；
//   - 空字节 / 解码失败 / 已是 WEBP 或 GIF / 动图 → 不转；
//   - 转后不比原图小 → 不转（to_webp_bytes 的尺寸门）；
//   - 落盘走 tmp＋fsync＋rename 原子发布，最终路径与 Python 一致。
//
// 编码器为 gen2brain/webp（Options 的 Quality/Method 与 libwebp
// 同义，构建用 nodynamic 纯 Go 后端）；字节不承诺与 Pillow 逐字
// 一致，偏差见规格 §4.4 第 4 条。

// siblingWebpPath 返回同目录、同名、换 .webp 后缀的路径
// （Python os.path.splitext 口径：只剥最后一个扩展名）。
func siblingWebpPath(path string) string {
	ext := filepath.Ext(path)
	return path[:len(path)-len(ext)] + ".webp"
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

// toWebpBytes 把一份图片字节转 WebP；不该转/转不动/转后不更小返回 nil。
func toWebpBytes(data []byte, quality int) []byte {
	if len(data) == 0 {
		return nil
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 {
		return nil
	}
	// 已是 WEBP、GIF 整类不转（与 PIL 的 format 先行判定等价）。
	if format == "webp" || format == "gif" {
		return nil
	}
	// 动图不转：PNG 的 APNG 带 acTL 块（PIL is_animated 口径）。
	if format == "png" && bytes.Contains(data, []byte("acTL")) {
		return nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	var buf bytes.Buffer
	if err := webp.Encode(&buf, img, webp.Options{Quality: quality, Method: 4}); err != nil {
		return nil
	}
	payload := buf.Bytes()
	if len(payload) == 0 || len(payload) >= len(data) {
		return nil
	}
	return payload
}

// convertFile 把 path 转出 .webp 孪生并返回新路径；不转/失败返回 ""。
// seq 是进程内自增序号，拼进 tmp 名防同进程并发同名相撞（规格偏差 3）。
func convertFile(path string, quality int, seq *atomic.Int64) string {
	if strings.HasSuffix(strings.ToLower(path), ".webp") {
		return ""
	}
	target := siblingWebpPath(path)
	if fi, err := os.Stat(target); err == nil && fi.Size() > 0 {
		return target // 幂等：已有孪生直接复用
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	payload := toWebpBytes(data, quality)
	if payload == nil {
		return ""
	}
	tmp := target + ".part" + strconv.Itoa(os.Getpid()) + "." + strconv.FormatInt(seq.Add(1), 10)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return ""
	}
	if _, err := f.Write(payload); err != nil {
		f.Close()
		os.Remove(tmp)
		return ""
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return ""
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return ""
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return ""
	}
	return target
}

// ToWebPBytes 是 toWebpBytes 的导出面：enrich 的图片落盘（image_store
// localize 口径）与本包共用同一套 WebP 转换口径，横切能力只许一套。
func ToWebPBytes(data []byte, quality int) []byte { return toWebpBytes(data, quality) }
