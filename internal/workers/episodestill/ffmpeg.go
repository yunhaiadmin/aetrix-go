package episodestill

import (
	"bytes"
	"context"
	_ "image/jpeg"
	_ "image/png"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/probe"
)

// CaptureStill 截一帧（Python capture_still 等价物）：近黑时换 1/2 处
// 再截一次，最终只返回一帧；两处都近黑返回 nil 按失败记账。
// err 仅用于基础设施失败（与 grabFrame 的超时/启动失败不同——那些
// 按 Python 口径吞成 nil，不算 error）。
func CaptureStill(ctx context.Context, resolved *probe.Resolved, item *Item, rc RoundConfig, ffmpegPath string) ([]byte, error) {
	data, err := grabFrame(ctx, resolved.Path, resolved.Headers, seekSeconds(item), rc, ffmpegPath)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, nil
	}
	lum := frameLuminance(data)
	if lum != nil && *lum < darkLuminance {
		if d := durationSeconds(item); d >= 30 {
			alt, err := grabFrame(ctx, resolved.Path, resolved.Headers, d/2.0, rc, ffmpegPath)
			if err != nil {
				return nil, err
			}
			if alt != nil {
				altLum := frameLuminance(alt)
				if altLum == nil || *altLum >= *lum {
					data, lum = alt, altLum
				}
			}
		}
		if lum != nil && *lum < darkLuminance {
			return nil, nil // 两处都近黑：不落黑图，按失败隔日再议
		}
	}
	return data, nil
}

// grabFrame 在 seek 处截一帧 JPEG 字节（Python _grab_frame 等价物）。
// 失败/超时/坏帧一律 nil（不重试）。有界读：-probesize 钳住探测读量、
// -analyzeduration 钳住分析时长、子进程超时兜底；-ss 在 -i 前做输入侧
// seek，HTTP 输入走 Range 直达目标帧附近，不整文件下载。
func grabFrame(ctx context.Context, path string, headers map[string]string, seek float64, rc RoundConfig, ffmpegPath string) ([]byte, error) {
	if _, err := exec.LookPath(ffmpegPath); err != nil {
		return nil, nil // 服务器未安装 ffmpeg，跳过
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	if len(headers) > 0 {
		// Python 按 dict 插入序拼头；Go map 无序，排序后拼（头顺序
		// 对 ffmpeg 行为无影响，排序只求命令确定性）。
		keys := make([]string, 0, len(headers))
		for k := range headers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var b strings.Builder
		for _, k := range keys {
			b.WriteString(k)
			b.WriteString(": ")
			b.WriteString(headers[k])
			b.WriteString("\r\n")
		}
		args = append(args, "-headers", b.String())
	}
	args = append(args,
		"-probesize", strconv.Itoa(rc.ProbeMB*1024*1024),
		"-analyzeduration", "10000000",
		"-ss", strconv.FormatFloat(seek, 'f', 3, 64),
		"-i", path,
		"-frames:v", "1",
		"-vf", "scale=640:-2",
		"-f", "image2pipe", "-vcodec", "mjpeg", "pipe:1",
	)
	cctx, cancel := context.WithTimeout(ctx, time.Duration(rc.TimeoutSec)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, ffmpegPath, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// 超时/启动失败/非零退出：与 Python 的 TimeoutExpired、OSError、
		// returncode != 0 同口径，一律按截帧失败（nil）处理。
		return nil, nil
	}
	if stdout.Len() < minFrameBytes {
		return nil, nil
	}
	return stdout.Bytes(), nil
}

// frameLuminance 返回帧的灰度均值（近黑判定）；解不了返回 nil
// （按不黑处理，与 Python _frame_luminance 的 except→None 同口径）。
//
// Python 口径：PIL convert("L") 后 resize 到 16x9 再取均值。16x9
// 下采样对均值的影响可忽略（双三次插值的权重和≈1），Go 侧直接对全
// 图灰度取均值；对拍夹具会逐帧核对两边亮度值（见规格 §11.2）。
func frameLuminance(data []byte) *float64 {
	// 与 blurhash 同一路解码（libjpeg fancy 上采样口径，见 decodeImage）：
	// Python 的 _frame_luminance 同样经 PIL 解码，直接 image.Decode
	// 会在锐利彩色边缘处差出亮度。
	img, err := decodeImage(data)
	if err != nil {
		return nil
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	var sum float64
	var n float64
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			// PIL convert("L") 的 ITU-R 601-2 系数：
			// L = R*299/1000 + G*587/1000 + B*114/1000。
			r, g, bl, _ := img.At(x, y).RGBA()
			sum += float64(r>>8)*0.299 + float64(g>>8)*0.587 + float64(bl>>8)*0.114
			n++
		}
	}
	if n == 0 {
		return nil
	}
	mean := sum / n
	return &mean
}
