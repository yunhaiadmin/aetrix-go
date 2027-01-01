package probe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// errProbeFetchPanicked 是探测扇出协程 panic 时的结果：宁可把本次探测
// 当作失败（返回空结果），也不让进程崩溃或读方永久阻塞。
var errProbeFetchPanicked = errors.New("probe range fetch panicked")

// Chapter 是 ffprobe 章节原文一项（media_segments.parse_ffprobe_chapters）。
type Chapter struct {
	Name       string `json:"name"`
	StartTicks int64  `json:"start_ticks"`
}

// StreamInfo 是规范化后的一条轨道（scanner.probe_metadata 的 entry）。
// 指针字段对应 Python dict 里「有值才带」的键；replace_streams 按
// 白名单落库（见 pgstore）。
type StreamInfo struct {
	StreamIndex   int
	StreamType    string // Video/Audio/Subtitle 或原始 codec_type（data 等）
	Codec         *string
	Language      string
	Channels      *int
	BitRate       int64
	DisplayTitle  *string
	Title         *string
	FrameRate     *string
	VideoRange    *string
	Profile       *string
	Level         *string
	PixelFormat   *string
	AspectRatio   *string
	BitDepth      *int
	SampleRate    *int
	ChannelLayout *string
	SampleFormat  *string
	// 杜比/色彩元数据（2026-12-12 杜比参数全链）：ffprobe
	// codec_tag_string、color_* 三件套、side_data_list 的 DOVI
	// 配置记录与 HDR10+ 动态元数据标记。指针=nil 表示未探到，
	// 落库为 NULL，DTO 侧有值才发。
	CodecTag       *string
	ColorPrimaries *string
	ColorSpace     *string
	ColorTransfer  *string
	DvVersionMajor *int
	DvVersionMinor *int
	DvProfile      *int
	DvLevel        *int
	DvRpuPresent   *int
	DvElPresent    *int
	DvBlPresent    *int
	DvBlCompatID   *int
	Hdr10Plus      *bool
}

// ProbeInfo 是 probe_metadata 的返回（info dict 的 Go 形态）。
type ProbeInfo struct {
	DurationTicks     int64
	Bitrate           int64
	Width             int
	Height            int
	VideoCodec        string // "" = None
	AudioCodec        string
	AudioLanguages    string
	SubtitleLanguages string
	Streams           []StreamInfo
	MoovPosition      string // "" = None
	Size              int64
	Chapters          []Chapter // 非空才带（Python 的 info["chapters"]）
	Err               string    // _error
	HTTPCode          int       // _http_code（0 = 无）
	ErrorDetail       string    // _error_detail
	Degraded          bool      // _degraded
	Backend           string    // _probe_backend: ""/"mediainfo"/"headtail"
}

// HasUsefulData 对应 media_probe._has_useful_data。
func (p *ProbeInfo) HasUsefulData() bool {
	return p.VideoCodec != "" || p.Width != 0 || p.DurationTicks != 0
}

// TranscientHTTP / NoRetryHTTP 对应 media_probe 的两个码表。
var transientHTTP = map[int]bool{429: true, 500: true, 502: true, 503: true, 504: true}
var noRetryHTTP = map[int]bool{400: true, 404: true, 410: true}

// IsTransientHTTP 判码是否在 TRANSIENT_HTTP_CODES 内。
func IsTransientHTTP(code int) bool { return transientHTTP[code] }

// IsNoRetryHTTP 判码是否在 NO_RETRY_HTTP_CODES 内。
func IsNoRetryHTTP(code int) bool { return noRetryHTTP[code] }

// ---------------------------------------------------------------- ffprobe 原始数据

type ffData struct {
	Format      map[string]any
	Streams     []map[string]any
	ChaptersRaw []map[string]any
	Err         string
	HTTPCode    int
	ErrorDetail string
}

func (d *ffData) hasFormat() bool { return d != nil && len(d.Format) > 0 }

// ffprobeHTTPErrorTexts 是 _FFPROBE_HTTP_ERRORS（逐字；表外码走
// 「远端 HTTP 错误 (%d)」兜底）。
var ffprobeHTTPErrorTexts = map[int]string{
	403: "远端配额/权限受限 (HTTP 403)——可能是 Google Drive 每日下载配额耗尽，24 小时后自动恢复；或检查 rclone 账号权限",
	401: "远端认证失败 (HTTP 401)——检查 rclone 账号/Token 是否过期",
	404: "远端文件不存在 (HTTP 404)——文件可能已被删除或路径变更",
	429: "远端限流 (HTTP 429)——请求过快，稍后重试",
}

var ffprobeHTTPPatterns = []*regexp.Regexp{
	regexp.MustCompile(`Server returned (\d{3})`),
	regexp.MustCompile(`HTTP error (\d{3})`),
	regexp.MustCompile(`HTTP (\d{3})`),
}

func parseFFprobeHTTPError(stderr string) int {
	for _, re := range ffprobeHTTPPatterns {
		if m := re.FindStringSubmatch(stderr); m != nil {
			code, _ := strconv.Atoi(m[1])
			return code
		}
	}
	return 0
}

// ---------------------------------------------------------------- io nice 前缀

var (
	ioNiceOnce   sync.Once
	ioNicePrefix []string
)

// ioNiceCommand 对应 scanner._io_nice_command：SCAN_IO_NICE>0 时给
// 子命令加 ionice/nice 前缀（启动时探一次工具可用性）。
func (c Config) ioNiceCommand(argv []string) []string {
	ioNiceOnce.Do(func() {
		if c.ScanIONice <= 0 {
			return
		}
		var prefix []string
		if ionice, err := exec.LookPath("ionice"); err == nil {
			cmd := exec.Command(ionice, "-c", "2", "-n", "7", "sleep", "0")
			if err := cmd.Run(); err == nil {
				prefix = append(prefix, ionice, "-c", "2", "-n", "7")
			}
		}
		if nice, err := exec.LookPath("nice"); err == nil {
			prefix = append(prefix, nice, "-n", strconv.Itoa(c.ScanIONice))
		}
		ioNicePrefix = prefix
	})
	if len(ioNicePrefix) == 0 {
		return argv
	}
	out := make([]string, 0, len(ioNicePrefix)+len(argv))
	out = append(out, ioNicePrefix...)
	out = append(out, argv...)
	return out
}

// ---------------------------------------------------------------- 值换算小工具（对齐 Python int()/float() 的宽容口径）

func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int64:
		return float64(t), true
	case int:
		return float64(t), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err == nil {
			return f, true
		}
	}
	return 0, false
}

func toInt64(v any) int64 {
	if f, ok := toFloat(v); ok {
		return int64(f)
	}
	return 0
}

func toInt(v any) int {
	return int(toInt64(v))
}

func strVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func strPtr(v any) *string {
	if s, ok := v.(string); ok {
		return &s
	}
	return nil
}

// ---------------------------------------------------------------- _ffprobe

type ffOptions struct {
	ranged     bool
	localPath  string
	probesize  *int64
	analyzeDur *int64
	timeout    *float64
	hasTimeout bool
}

// runFFprobe 对应 scanner._ffprobe。返回 (data, timedOut)；data 为 nil
// 表示整体失败（含无 ffprobe、JSON 坏）。
func (c Config) runFFprobe(ctx context.Context, b *Budget, target string, headers map[string]string, size int64, opts ffOptions) (*ffData, bool) {
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		return nil, false
	}
	_ = ffprobePath
	cmd := []string{"ffprobe", "-v", "error", "-print_format", "json",
		"-show_format", "-show_streams", "-show_chapters"}
	probesize := c.FFprobeProbesize
	if opts.probesize != nil {
		probesize = *opts.probesize
	}
	analyzeDur := c.FFprobeAnalyzeDuration
	if opts.analyzeDur != nil {
		analyzeDur = *opts.analyzeDur
	}
	cmd = append(cmd, "-probesize", strconv.FormatInt(probesize, 10),
		"-analyzeduration", strconv.FormatInt(analyzeDur, 10))
	targetPath := target
	if opts.localPath != "" {
		targetPath = opts.localPath
	}
	if opts.localPath == "" {
		probeHeaders := make(map[string]string, len(headers)+1)
		for k, v := range headers {
			probeHeaders[k] = v
		}
		if opts.ranged && isHTTPPath(target) && !hasHeaderKey(probeHeaders, "range") {
			total := size
			end := c.RemoteRangeBytes - 1
			if total > 0 && total-1 < end {
				end = total - 1
			}
			if end < 0 {
				end = 0
			}
			probeHeaders["Range"] = fmt.Sprintf("bytes=0-%d", end)
		}
		if len(probeHeaders) > 0 {
			var joined strings.Builder
			for k, v := range probeHeaders {
				joined.WriteString(k + ": " + v + "\r\n")
			}
			cmd = append(cmd, "-headers", joined.String())
		}
	}
	cmd = append(cmd, targetPath)
	cmd = c.ioNiceCommand(cmd)

	isRemote := opts.localPath == "" && isHTTPPath(target)
	timeout := c.FileTimeoutSec
	if isRemote {
		timeout = c.RemoteTimeoutSec
	}
	if opts.hasTimeout {
		timeout = *opts.timeout
	}
	res := BoundedRun(ctx, b, cmd, timeout)
	if res.TimedOut {
		return nil, true
	}
	stdout := bytes_trimSpace(res.Stdout)
	var raw struct {
		Format   map[string]any   `json:"format"`
		Streams  []map[string]any `json:"streams"`
		Chapters []map[string]any `json:"chapters"`
	}
	if len(stdout) > 0 {
		if err := json.Unmarshal(stdout, &raw); err != nil {
			return nil, false
		}
	}
	data := &ffData{Format: raw.Format, Streams: raw.Streams, ChaptersRaw: raw.Chapters}
	if len(data.Format) == 0 {
		if code := parseFFprobeHTTPError(string(res.Stderr)); code != 0 {
			data.HTTPCode = code
			detail, ok := ffprobeHTTPErrorTexts[code]
			if !ok {
				detail = fmt.Sprintf("远端 HTTP 错误 (%d)", code)
			}
			data.ErrorDetail = detail
			switch {
			case code == 403:
				data.Err = "quota"
			case code == 404:
				data.Err = "not_found"
			case code == 401:
				data.Err = "auth"
			case code == 429:
				data.Err = "ratelimit"
			case code == 500 || code == 502 || code == 503 || code == 504:
				data.Err = "server_error"
			default:
				data.Err = fmt.Sprintf("http_%d", code)
			}
		}
	}
	return data, false
}

func bytes_trimSpace(b []byte) []byte { return []byte(strings.TrimSpace(string(b))) }

func isHTTPPath(p string) bool {
	return strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://")
}

func hasHeaderKey(h map[string]string, lowerKey string) bool {
	for k := range h {
		if strings.ToLower(k) == lowerKey {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- _mediainfo

// runMediaInfo 对应 scanner._mediainfo：仅本机路径；返回与 ffData
// 兼容的简化结构（format.duration 已按 Python 口径 /1000，逐字复刻）。
func (c Config) runMediaInfo(ctx context.Context, b *Budget, target string) *ffData {
	if _, err := exec.LookPath("mediainfo"); err != nil {
		return nil
	}
	if isHTTPPath(target) {
		return nil
	}
	res := BoundedRun(ctx, b, c.ioNiceCommand([]string{"mediainfo", "--Output=JSON", target}), c.FileTimeoutSec)
	if res.TimedOut || res.ReturnErr != nil && len(res.Stdout) == 0 {
		// Python 侧异常（含非零退出抛错的情形）一律回 None。
		if res.TimedOut {
			return nil
		}
	}
	var raw struct {
		Media struct {
			Track []map[string]any `json:"track"`
		} `json:"media"`
	}
	if err := json.Unmarshal(bytes_trimSpace(res.Stdout), &raw); err != nil {
		return nil
	}
	if len(raw.Media.Track) == 0 {
		return nil
	}
	data := &ffData{Format: map[string]any{}}
	for _, t := range raw.Media.Track {
		kind := strings.ToLower(strVal(t["@type"]))
		switch kind {
		case "general":
			dur, _ := toFloat(t["Duration"])
			sizeF, _ := toFloat(t["FileSize"])
			brF, _ := toFloat(t["OverallBitRate"])
			data.Format = map[string]any{
				"duration": dur / 1000.0,
				"size":     int64(sizeF),
				"bit_rate": int64(brF),
			}
		case "video", "audio", "text":
			stype := map[string]string{"video": "video", "audio": "audio", "text": "subtitle"}[kind]
			codec := strVal(t["CodecID"])
			if codec == "" {
				codec = strVal(t["Format"])
			}
			w, _ := toFloat(t["Width"])
			h, _ := toFloat(t["Height"])
			br, _ := toFloat(t["BitRate"])
			chF, ok := toFloat(t["Channel_s_"])
			if !ok {
				chF, _ = toFloat(t["Channels"])
			}
			data.Streams = append(data.Streams, map[string]any{
				"codec_type": stype,
				"codec_name": codec,
				"width":      int(w),
				"height":     int(h),
				"bit_rate":   int64(br),
				"channels":   int(chF),
				"tags":       map[string]any{"language": strVal(t["Language"])},
			})
		}
	}
	if dur, _ := toFloat(data.Format["duration"]); dur == 0 {
		return nil
	}
	return data
}

// ---------------------------------------------------------------- HTTP Range 抓取

type loginPageError struct{ url string }

func (e *loginPageError) Error() string { return "Range 响应是登录页：" + e.url }

type httpStatusError struct{ code int }

func (e *httpStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.code) }

// httpFetchRange 对应 _http_fetch_range：206 用 body；200 无视 Range
// 时按偏移自切（长度须够）；>=400 抛 httpStatusError；2xx 且
// Content-Type text/html 抛 loginPageError。
// 读取有界：206 最多读 want=end-start+1 字节（远端无视 Range 回
// 整文件时不整包进内存）；200 先丢弃 start 字节偏移、再限量读
// want 字节，长度不够回 nil（旧语义：须够 end+1 才切）。
func (c Config) httpFetchRange(ctx context.Context, rawurl string, headers map[string]string, start, end int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	client := &http.Client{Timeout: time.Duration(c.HTTPTimeoutSec * float64(time.Second))}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, &httpStatusError{code: resp.StatusCode}
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		ctype := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
		if ctype == "text/html" {
			return nil, &loginPageError{url: rawurl}
		}
	}
	want := end - start + 1
	if want <= 0 {
		return nil, nil
	}
	if resp.StatusCode == 206 {
		body, err := io.ReadAll(io.LimitReader(resp.Body, want))
		if err != nil {
			return nil, err
		}
		return body, nil
	}
	// 200（无视 Range）：丢弃偏移段（不进内存），再限量读 want。
	if start > 0 {
		discarded, err := io.CopyN(io.Discard, resp.Body, start)
		if discarded < start {
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return nil, err
			}
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, want))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) < want {
		return nil, nil
	}
	return body, nil
}

// localFetchRange 对应 _local_fetch_range：定长读，长度不符返回 nil。
func localFetchRange(target string, start, end int64) []byte {
	want := end - start + 1
	if want <= 0 {
		return nil
	}
	f, err := os.Open(target)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, want)
	n, err := f.ReadAt(buf, start)
	if err != nil || int64(n) != want {
		return nil
	}
	return buf
}

func fetchRange(ctx context.Context, c Config, target string, headers map[string]string, start, end int64) ([]byte, error) {
	if isHTTPPath(target) {
		return c.httpFetchRange(ctx, target, headers, start, end)
	}
	return localFetchRange(target, start, end), nil
}

// remoteReturnsLoginPage 对应 _remote_returns_login_page：只读响应头，
// 异常一律放行（false）。
func (c Config) remoteReturnsLoginPage(ctx context.Context, rawurl string, headers map[string]string) bool {
	if !isHTTPPath(rawurl) {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawurl, nil)
	if err != nil {
		return false
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Range", "bytes=0-0")
	client := &http.Client{Timeout: time.Duration(c.HTTPTimeoutSec * float64(time.Second))}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	ctype := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	return ctype == "text/html"
}

// ---------------------------------------------------------------- 容器判定

var tailMoovContainers = map[string]bool{
	"mp4": true, "m4v": true, "m4a": true, "mov": true, "qt": true,
	"3gp": true, "3g2": true, "f4v": true,
}

var ebmlContainers = map[string]bool{"mkv": true, "webm": true}

func containerName(target, container string) string {
	name := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(container), "."))
	if name != "" {
		return name
	}
	bare := target
	if i := strings.IndexAny(bare, "?#"); i >= 0 {
		bare = bare[:i]
	}
	ext := path.Ext(bare)
	return strings.ToLower(strings.TrimPrefix(ext, "."))
}

func tailMoovContainer(target, container string) bool {
	return tailMoovContainers[containerName(target, container)]
}

func ebmlContainer(target, container string) bool {
	return ebmlContainers[containerName(target, container)]
}

func tempSuffix(target string) string {
	bare := target
	if i := strings.IndexAny(bare, "?#"); i >= 0 {
		bare = bare[:i]
	}
	ext := path.Ext(bare)
	if ext == "" {
		return ".bin"
	}
	if len(ext) > 8 {
		ext = ext[:8]
	}
	return ext
}

// ---------------------------------------------------------------- 头尾探测（第零跳）

// headtailSparseTemp 对应 _headtail_sparse_temp。返回 (tmpPath, error)：
// error 只可能是 *loginPageError（C-11 融合预检信号），其余失败一律
// 返回 ("", nil) 走现行流程。
func (c Config) headtailSparseTemp(ctx context.Context, target string, headers map[string]string, size int64, container string) (string, error) {
	total := size
	headN := c.HeadTailHeadBytes
	tailN := c.HeadTailTailBytes
	if total <= 0 || headN <= 0 || tailN <= 0 {
		return "", nil
	}
	if total <= headN+tailN {
		return "", nil
	}
	if hasHeaderKey(headers, "range") {
		return "", nil
	}
	headEnd := headN - 1
	tailStart := total - tailN
	ebml := ebmlContainer(target, container)

	var head, tail []byte
	if ebml {
		// L-045：EBML 只取头窗。
		h, err := fetchRange(ctx, c, target, headers, 0, headEnd)
		if err != nil {
			var lpe *loginPageError
			if errors.As(err, &lpe) {
				return "", lpe
			}
			return "", nil
		}
		head = h
	} else {
		type fetchRes struct {
			data []byte
			err  error
		}
		headCh := make(chan fetchRes, 1)
		tailCh := make(chan fetchRes, 1)
		safego.Go(nil, "probe-headtail-head", func() {
			res := fetchRes{err: errProbeFetchPanicked}
			defer func() { headCh <- res }()
			defer safego.Recover(nil, "probe-headtail-head")
			res.data, res.err = fetchRange(ctx, c, target, headers, 0, headEnd)
		})
		safego.Go(nil, "probe-headtail-tail", func() {
			res := fetchRes{err: errProbeFetchPanicked}
			defer func() { tailCh <- res }()
			defer safego.Recover(nil, "probe-headtail-tail")
			res.data, res.err = fetchRange(ctx, c, target, headers, tailStart, total-1)
		})
		timeout := time.Duration(c.HTTPTimeoutSec * float64(time.Second))
		var hr, tr fetchRes
		gotH, gotT := false, false
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for !gotH || !gotT {
			select {
			case hr = <-headCh:
				gotH = true
			case tr = <-tailCh:
				gotT = true
			case <-timer.C:
				return "", nil
			case <-ctx.Done():
				return "", nil
			}
		}
		for _, r := range []fetchRes{hr, tr} {
			var lpe *loginPageError
			if errors.As(r.err, &lpe) {
				return "", lpe
			}
			if r.err != nil {
				return "", nil
			}
		}
		head, tail = hr.data, tr.data
	}
	if int64(len(head)) != headN || (!ebml && int64(len(tail)) != tailN) {
		return "", nil
	}
	f, err := os.CreateTemp("", "probe-headtail-*"+tempSuffix(target))
	if err != nil {
		return "", nil
	}
	tmp := f.Name()
	fail := func() (string, error) {
		f.Close()
		os.Remove(tmp)
		return "", nil
	}
	if ebml {
		if err := f.Truncate(headN); err != nil {
			return fail()
		}
	} else {
		if err := f.Truncate(total); err != nil {
			return fail()
		}
	}
	if _, err := f.WriteAt(head, 0); err != nil {
		return fail()
	}
	if !ebml {
		if _, err := f.WriteAt(tail, tailStart); err != nil {
			return fail()
		}
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return "", nil
	}
	return tmp, nil
}

// ---------------------------------------------------------------- 双 Range（第二跳）

type mp4Box struct {
	typ      string
	start    int64
	end      int64
	hdr      int64
	declared int64
}

// mp4Boxes 对应 _mp4_boxes（顶层盒遍历）。
func mp4Boxes(buf []byte, base int64, allowOverrun bool) []mp4Box {
	var out []mp4Box
	off := int64(0)
	for off+8 <= int64(len(buf)) {
		size := int64(uint32(buf[off])<<24 | uint32(buf[off+1])<<16 | uint32(buf[off+2])<<8 | uint32(buf[off+3]))
		typ := string(buf[off+4 : off+8])
		hdr := int64(8)
		if size == 1 {
			if off+16 > int64(len(buf)) {
				return out
			}
			size = int64(uint64(buf[off+8])<<56 | uint64(buf[off+9])<<48 | uint64(buf[off+10])<<40 |
				uint64(buf[off+11])<<32 | uint64(buf[off+12])<<24 | uint64(buf[off+13])<<16 |
				uint64(buf[off+14])<<8 | uint64(buf[off+15]))
			hdr = 16
		}
		if size == 0 {
			size = int64(len(buf)) - off
		}
		if size < hdr {
			return out
		}
		if off+size > int64(len(buf)) {
			if !allowOverrun {
				return out
			}
			out = append(out, mp4Box{typ, base + off, base + off + size, hdr, size})
			return out
		}
		out = append(out, mp4Box{typ, base + off, base + off + size, hdr, size})
		off += size
	}
	return out
}

// findMoov 对应 _find_moov：搜 moov 四字节码并校验前置长度字段。
func findMoov(buf []byte, base int64) (int64, int64, bool) {
	pos := 0
	for {
		hit := indexBytes(buf, []byte("moov"), pos)
		if hit < 0 {
			return 0, 0, false
		}
		start := hit - 4
		if start >= 0 {
			size := int64(uint32(buf[start])<<24 | uint32(buf[start+1])<<16 | uint32(buf[start+2])<<8 | uint32(buf[start+3]))
			hdr := int64(8)
			if size == 1 && start+16 <= len(buf) {
				size = int64(uint64(buf[start+8])<<56 | uint64(buf[start+9])<<48 | uint64(buf[start+10])<<40 |
					uint64(buf[start+11])<<32 | uint64(buf[start+12])<<24 | uint64(buf[start+13])<<16 |
					uint64(buf[start+14])<<8 | uint64(buf[start+15]))
				hdr = 16
			}
			if size >= hdr && int64(start)+size <= int64(len(buf)) {
				return base + int64(start), base + int64(start) + size, true
			}
		}
		pos = hit + 4
	}
}

func indexBytes(b, sub []byte, from int) int {
	if from >= len(b) {
		return -1
	}
	i := strings.Index(string(b[from:]), string(sub))
	if i < 0 {
		return -1
	}
	return from + i
}

// mp4ProbeBytes 对应 _mp4_probe_bytes：「头部＋moov」拼接并改写 mdat
// 声明长度恰停在 moov 前。
func mp4ProbeBytes(head, tail []byte) []byte {
	mStart, mEnd, ok := findMoov(tail, 0)
	if !ok {
		return nil
	}
	moov := tail[mStart:mEnd]
	body := make([]byte, 0, len(head)+len(moov))
	body = append(body, head...)
	body = append(body, moov...)
	moovAt := int64(len(head))
	for _, bx := range mp4Boxes(body, 0, true) {
		if bx.typ != "mdat" {
			continue
		}
		newSize := moovAt - bx.start
		if newSize < 8 {
			return nil
		}
		if bx.hdr == 16 || newSize > 0xFFFFFFFF {
			putU32(body, bx.start, 1)
			putU64(body, bx.start+8, uint64(newSize))
		} else {
			putU32(body, bx.start, uint32(newSize))
		}
		return body
	}
	return nil
}

func putU32(b []byte, off int64, v uint32) {
	b[off] = byte(v >> 24)
	b[off+1] = byte(v >> 16)
	b[off+2] = byte(v >> 8)
	b[off+3] = byte(v)
}

func putU64(b []byte, off int64, v uint64) {
	for i := 0; i < 8; i++ {
		b[off+int64(i)] = byte(v >> (56 - 8*i))
	}
}

func mdatEndFromHead(head []byte) (int64, bool) {
	for _, bx := range mp4Boxes(head, 0, true) {
		if bx.typ == "mdat" {
			return bx.end, true
		}
	}
	return 0, false
}

// adaptiveMoovTail 对应 _adaptive_moov_tail。
func (c Config) adaptiveMoovTail(ctx context.Context, target string, headers map[string]string, head []byte, total, tailStart int64) []byte {
	mdatEnd, ok := mdatEndFromHead(head)
	if !ok {
		return nil
	}
	if mdatEnd >= tailStart {
		return nil
	}
	span := total - mdatEnd
	if span <= 0 || span > c.MoovMaxBytes {
		return nil
	}
	extra, err := c.httpFetchRange(ctx, target, headers, mdatEnd, total-1)
	if err != nil || extra == nil {
		return nil
	}
	return extra
}

// dualRangeTempFile 对应 _dual_range_temp_file。
func (c Config) dualRangeTempFile(ctx context.Context, target string, headers map[string]string, size int64) string {
	total := size
	if total <= c.RemoteRangeBytes {
		return ""
	}
	headEnd := total - 1
	if c.RemoteRangeBytes-1 < headEnd {
		headEnd = c.RemoteRangeBytes - 1
	}
	tailStart := total - c.RemoteTailBytes
	if tailStart < 0 {
		tailStart = 0
	}
	if tailStart <= headEnd+1 {
		return ""
	}
	type fetchRes struct {
		data []byte
		err  error
	}
	headCh := make(chan fetchRes, 1)
	tailCh := make(chan fetchRes, 1)
	safego.Go(nil, "probe-dual-range-head", func() {
		res := fetchRes{err: errProbeFetchPanicked}
		defer func() { headCh <- res }()
		defer safego.Recover(nil, "probe-dual-range-head")
		res.data, res.err = c.httpFetchRange(ctx, target, headers, 0, headEnd)
	})
	safego.Go(nil, "probe-dual-range-tail", func() {
		res := fetchRes{err: errProbeFetchPanicked}
		defer func() { tailCh <- res }()
		defer safego.Recover(nil, "probe-dual-range-tail")
		res.data, res.err = c.httpFetchRange(ctx, target, headers, tailStart, total-1)
	})
	hr, tr := <-headCh, <-tailCh
	if hr.err != nil || tr.err != nil || hr.data == nil || tr.data == nil {
		return ""
	}
	head, tail := hr.data, tr.data
	payload := mp4ProbeBytes(head, tail)
	if payload == nil {
		if tail2 := c.adaptiveMoovTail(ctx, target, headers, head, total, tailStart); tail2 != nil {
			payload = mp4ProbeBytes(head, tail2)
		}
	}
	if payload == nil {
		return ""
	}
	f, err := os.CreateTemp("", "probe-moov-*"+tempSuffix(target))
	if err != nil {
		return ""
	}
	tmp := f.Name()
	if _, err := f.Write(payload); err != nil {
		f.Close()
		os.Remove(tmp)
		return ""
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return ""
	}
	return tmp
}

// rescaleSyntheticFormat 对应 _rescale_synthetic_format（就地改）。
func rescaleSyntheticFormat(data *ffData, realSize, synthSize int64) {
	if data == nil || data.Format == nil {
		return
	}
	if realSize > 0 {
		data.Format["size"] = strconv.FormatInt(realSize, 10)
	}
	if realSize <= 0 || synthSize <= 0 || synthSize >= realSize {
		return
	}
	br := toInt64(data.Format["bit_rate"])
	if br > 0 {
		data.Format["bit_rate"] = int64(float64(br) * float64(realSize) / float64(synthSize))
	}
}

// dualRangeProbe 对应 _dual_range_probe。
func (c Config) dualRangeProbe(ctx context.Context, b *Budget, target string, headers map[string]string, size int64, container string) *ffData {
	if !tailMoovContainer(target, container) {
		return nil
	}
	if hasHeaderKey(headers, "range") {
		return nil
	}
	tmp := c.dualRangeTempFile(ctx, target, headers, size)
	if tmp == "" {
		return nil
	}
	defer os.Remove(tmp)
	data, _ := c.runFFprobe(ctx, b, target, headers, size, ffOptions{localPath: tmp, ranged: true})
	if data != nil && data.hasFormat() {
		if fi, err := os.Stat(tmp); err == nil {
			rescaleSyntheticFormat(data, size, fi.Size())
		}
	}
	return data
}

// ---------------------------------------------------------------- 有界整拉（第三跳·未知大小）

// boundedWholeFileTemp 对应 _bounded_whole_file_temp。
func (c Config) boundedWholeFileTemp(ctx context.Context, target string, headers map[string]string, maxBytes int64) (string, int64, bool, bool) {
	if maxBytes <= 0 {
		return "", 0, false, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", 0, false, false
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: time.Duration(c.RemoteTimeoutSec * float64(time.Second))}
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", 0, false, false
	}
	f, err := os.CreateTemp("", "probe-whole-*"+tempSuffix(target))
	if err != nil {
		return "", 0, false, false
	}
	tmp := f.Name()
	var written int64
	complete := false
	buf := make([]byte, 1<<20)
loop:
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			room := maxBytes - written
			if int64(n) >= room {
				if room > 0 {
					if _, werr := f.Write(buf[:room]); werr != nil {
						break loop
					}
					written += room
				}
				break loop
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				break loop
			}
			written += int64(n)
		}
		if rerr == io.EOF {
			complete = true
			break
		}
		if rerr != nil {
			break
		}
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return "", 0, false, false
	}
	return tmp, written, complete, true
}

// ---------------------------------------------------------------- 视频范围/位深

// doviConfig 是 ffprobe side_data_list 里 DOVI configuration
// record 的解析结果（字段名与 ffprobe JSON 输出一致：
// dv_version_major/dv_version_minor/dv_profile/dv_level/
// rpu_present_flag/el_present_flag/bl_present_flag/
// dv_bl_signal_compatibility_id）。
type doviConfig struct {
	VersionMajor int
	VersionMinor int
	Profile      int
	Level        int
	RpuPresent   int
	ElPresent    int
	BlPresent    int
	BlCompatID   int
}

// parseDoviConfig 从一条 ffprobe stream 的 side_data_list 里找
// DOVI 配置记录；无记录或 profile 缺失返回 nil。MKV 杜比（尤其
// P8.1 remux）常无 DOVI tag，配置记录是唯一可靠来源。
func parseDoviConfig(s map[string]any) *doviConfig {
	list, _ := s["side_data_list"].([]any)
	for _, item := range list {
		m, _ := item.(map[string]any)
		if m == nil || !strings.Contains(strings.ToLower(strVal(m["side_data_type"])), "dovi configuration") {
			continue
		}
		if _, ok := m["dv_profile"]; !ok {
			return nil
		}
		return &doviConfig{
			VersionMajor: toInt(m["dv_version_major"]),
			VersionMinor: toInt(m["dv_version_minor"]),
			Profile:      toInt(m["dv_profile"]),
			Level:        toInt(m["dv_level"]),
			RpuPresent:   toInt(m["rpu_present_flag"]),
			ElPresent:    toInt(m["el_present_flag"]),
			BlPresent:    toInt(m["bl_present_flag"]),
			BlCompatID:   toInt(m["dv_bl_signal_compatibility_id"]),
		}
	}
	return nil
}

// hasHdr10PlusSideData 认 ffprobe 的 HDR10+ 动态元数据 side data
// （side_data_type 含 SMPTE2094-40）。
func hasHdr10PlusSideData(s map[string]any) bool {
	list, _ := s["side_data_list"].([]any)
	for _, item := range list {
		m, _ := item.(map[string]any)
		if m != nil && strings.Contains(strings.ToLower(strVal(m["side_data_type"])), "smpte2094-40") {
			return true
		}
	}
	return false
}

// fillVideoMeta 把一条 ffprobe video stream 的杜比/色彩元数据
// 填进 StreamInfo（2026-12-12 杜比参数全链）。
func fillVideoMeta(entry *StreamInfo, s map[string]any) {
	// 杜比/色彩元数据（2026-12-12）：codec_tag_string 的
	// "[0][0][0][0]" 是 ffprobe 无 tag 占位，不落库；
	// color_* 的 "unknown" 同理不落。
	if ct := strVal(s["codec_tag_string"]); ct != "" && ct != "[0][0][0][0]" {
		entry.CodecTag = &ct
	}
	if v := strVal(s["color_primaries"]); v != "" && v != "unknown" {
		entry.ColorPrimaries = &v
	}
	if v := strVal(s["color_space"]); v != "" && v != "unknown" {
		entry.ColorSpace = &v
	}
	if v := strVal(s["color_transfer"]); v != "" && v != "unknown" {
		entry.ColorTransfer = &v
	}
	if dv := parseDoviConfig(s); dv != nil {
		entry.DvVersionMajor = &dv.VersionMajor
		entry.DvVersionMinor = &dv.VersionMinor
		entry.DvProfile = &dv.Profile
		entry.DvLevel = &dv.Level
		entry.DvRpuPresent = &dv.RpuPresent
		entry.DvElPresent = &dv.ElPresent
		entry.DvBlPresent = &dv.BlPresent
		entry.DvBlCompatID = &dv.BlCompatID
	}
	if hasHdr10PlusSideData(s) {
		yes := true
		entry.Hdr10Plus = &yes
	}
}

// detectVideoRange：杜比以 DOVI 配置记录为准、tags 字样兜底
// （2026-12-12 杜比参数全链，此前只看 tags，MKV P8.1 常误判
// HDR10）；HDR10 看 color_transfer / color_primaries /
// color_space 任一含 smpte2084；HLG 只看 color_transfer 含
// arib-std-b67；其余 SDR。HDR10+ 不改本值（仍 HDR10），靠
// Hdr10Plus 标记在 DTO 侧区分 ExtendedVideoType。
func detectVideoRange(s, tags map[string]any) string {
	if parseDoviConfig(s) != nil {
		return "DolbyVision"
	}
	dovi := strings.ToLower(strVal(tags["DOVI"]))
	if dovi == "" {
		dovi = strings.ToLower(strVal(tags["dovi"]))
	}
	if strings.Contains(dovi, "dv") || strings.Contains(dovi, "dolby vision") {
		return "DolbyVision"
	}
	transfer := strings.ToLower(strVal(s["color_transfer"]))
	primaries := strings.ToLower(strVal(s["color_primaries"]))
	space := strings.ToLower(strVal(s["color_space"]))
	if strings.Contains(transfer, "smpte2084") ||
		strings.Contains(primaries, "smpte2084") ||
		strings.Contains(space, "smpte2084") {
		return "HDR10"
	}
	if strings.Contains(transfer, "arib-std-b67") {
		return "HLG"
	}
	return "SDR"
}

// bitDepth 对应 _bit_depth：取值顺序 tags 的 raw → stream 的 raw →
// tags 的 sample → stream 的 sample，首个 >0。
func bitDepth(s, tags map[string]any) int {
	for _, v := range []any{tags["bits_per_raw_sample"], s["bits_per_raw_sample"],
		tags["bits_per_sample"], s["bits_per_sample"]} {
		if n := toInt(v); n > 0 {
			return n
		}
	}
	return 0
}

// ---------------------------------------------------------------- 章节解析

// ParseFFprobeChapters 对应 media_segments.parse_ffprobe_chapters：
// start_time 缺失按 0、不可解析跳过；负数钳 0；按起点排序。
func ParseFFprobeChapters(chapters []map[string]any) []Chapter {
	var out []Chapter
	for _, ch := range chapters {
		var f float64
		if raw, present := ch["start_time"]; present && raw != nil {
			v, ok := toFloat(raw)
			if !ok {
				continue
			}
			f = v
		}
		ticks := int64(math.RoundToEven(f * 1e7))
		if ticks < 0 {
			ticks = 0
		}
		tags, _ := ch["tags"].(map[string]any)
		name := strings.TrimSpace(strVal(tags["title"]))
		if name == "" {
			name = strings.TrimSpace(strVal(tags["name"]))
		}
		out = append(out, Chapter{Name: name, StartTicks: ticks})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartTicks < out[j].StartTicks })
	return out
}

// ---------------------------------------------------------------- probe_metadata 主流程

// ProbeMetadata 对应 scanner.probe_metadata 全管线（登录页预检→
// 第零跳头尾→第一跳普通 ffprobe→第二跳双 Range→第三跳兜底→
// MediaInfo 兜底）。b 为本条目的总预算（超时计数载体）。
func (c Config) ProbeMetadata(ctx context.Context, b *Budget, target string, headers map[string]string, size int64, container string) *ProbeInfo {
	info := &ProbeInfo{}
	remote := isHTTPPath(target)
	loginResult := func() *ProbeInfo {
		return &ProbeInfo{
			Err: "login_page", HTTPCode: 200,
			ErrorDetail: "远端返回登录页（Content-Type=text/html，需要有效授权）",
		}
	}
	htWillApply := remote && c.HeadTailEnabled && size > c.HeadTailHeadBytes+c.HeadTailTailBytes &&
		!hasHeaderKey(headers, "range")
	if remote && !htWillApply && c.remoteReturnsLoginPage(ctx, target, headers) {
		return loginResult()
	}

	var data *ffData
	viaHeadtail := false
	if c.HeadTailEnabled {
		tmp, lerr := c.headtailSparseTemp(ctx, target, headers, size, container)
		if lerr != nil {
			var lpe *loginPageError
			if errors.As(lerr, &lpe) {
				return loginResult()
			}
		}
		if tmp != "" {
			func() {
				defer os.Remove(tmp)
				before := b.TimeoutCount()
				htData, timedOut := c.runFFprobe(ctx, b, target, headers, size, ffOptions{
					localPath: tmp, ranged: true,
					probesize:  int64Ptr(c.HeadTailProbesize),
					analyzeDur: int64Ptr(c.HeadTailAnalyzeDur),
					timeout:    float64Ptr(c.HeadTailTimeoutSec),
					hasTimeout: true,
				})
				if timedOut {
					// L-045：头尾超时从计数里摘除，不计挂载熔断。
					b.DiscardTimeouts(b.TimeoutCount() - before)
				}
				if htData != nil && htData.hasFormat() {
					synthSize := toInt64(htData.Format["size"])
					if synthSize <= 0 {
						if fi, err := os.Stat(tmp); err == nil {
							synthSize = fi.Size()
						}
					}
					rescaleSyntheticFormat(htData, size, synthSize)
					viaHeadtail = true
					data = htData
				}
			}()
		}
	}
	lastTimedOut := false
	if data == nil {
		var to bool
		data, to = c.runFFprobe(ctx, b, target, headers, size, ffOptions{ranged: true})
		lastTimedOut = to
	}

	moovViaDualRange := false
	if remote && (size <= 0 || size > c.RemoteRangeBytes) &&
		(data == nil || !data.hasFormat()) && (data == nil || data.HTTPCode == 0) {
		if tailFirst := c.dualRangeProbe(ctx, b, target, headers, size, container); tailFirst != nil && tailFirst.hasFormat() {
			moovViaDualRange = true
			data = tailFirst
		} else if size > 0 && c.WholeFileMaxBytes > 0 && c.WholeFileMaxBytes < size {
			// 已知大文件：跳过整文件兜底，data 保持无 format。
		} else if size <= 0 && c.WholeFileMaxBytes > 0 {
			if tmp, written, complete, ok := c.boundedWholeFileTemp(ctx, target, headers, c.WholeFileMaxBytes); ok {
				seekable, _ := c.runFFprobe(ctx, b, target, headers, written, ffOptions{localPath: tmp, ranged: true})
				os.Remove(tmp)
				if seekable != nil && seekable.hasFormat() {
					if !complete {
						delete(seekable.Format, "size")
						delete(seekable.Format, "bit_rate")
					}
					data = seekable
				}
			}
		} else {
			seekable, to := c.runFFprobe(ctx, b, target, headers, size, ffOptions{ranged: false})
			lastTimedOut = to
			if seekable != nil && seekable.hasFormat() {
				data = seekable
			}
		}
	}

	usedMediainfo := false
	if data == nil || !data.hasFormat() {
		var fallback *ffData
		if !lastTimedOut {
			fallback = c.runMediaInfo(ctx, b, target)
		}
		if fallback != nil {
			data = fallback
			usedMediainfo = true
		} else {
			if fi, err := os.Stat(target); err == nil {
				info.Size = fi.Size()
			} else {
				info.Size = size
			}
			if remote {
				if data != nil && data.Err != "" {
					info.Err = data.Err
					info.HTTPCode = data.HTTPCode
					info.ErrorDetail = data.ErrorDetail
				}
				info.Degraded = true
				if info.ErrorDetail == "" {
					info.ErrorDetail = "远程媒体可访问，但探测未取得完整时长（ffprobe/MediaInfo）"
				}
			}
			return info
		}
	}

	if usedMediainfo {
		info.Backend = "mediainfo"
	} else if viaHeadtail {
		info.Backend = "headtail"
	} else {
		cl := strings.ToLower(container)
		if cl == "mp4" || cl == "mov" || cl == "m4v" {
			if moovViaDualRange {
				info.MoovPosition = "back"
			} else {
				info.MoovPosition = "front"
			}
		}
	}
	if data.Err != "" {
		info.Err = data.Err
		info.HTTPCode = data.HTTPCode
		info.ErrorDetail = data.ErrorDetail
	}

	fmtMap := data.Format
	if dur, ok := toFloat(fmtMap["duration"]); ok {
		info.DurationTicks = int64(dur * 1e7)
	}
	info.Bitrate = toInt64(fmtMap["bit_rate"])
	if fi, err := os.Stat(target); err == nil {
		info.Size = fi.Size()
	} else {
		info.Size = toInt64(fmtMap["size"])
		if info.Size == 0 {
			info.Size = size
		}
	}

	var audioLangs, subLangs []string
	seenAudio := map[string]bool{}
	seenSub := map[string]bool{}
	for idx, s := range data.Streams {
		stype := strVal(s["codec_type"])
		tags, _ := s["tags"].(map[string]any)
		if tags == nil {
			tags = map[string]any{}
		}
		lang := strVal(tags["language"])
		entry := StreamInfo{
			StreamIndex:  idx,
			StreamType:   stype,
			Codec:        strPtr(s["codec_name"]),
			Language:     lang,
			BitRate:      toInt64(s["bit_rate"]),
			DisplayTitle: strPtr(tags["title"]),
			Title:        strPtr(tags["title"]),
		}
		if ch, ok := s["channels"]; ok && ch != nil {
			n := toInt(ch)
			entry.Channels = &n
		}
		switch stype {
		case "video":
			entry.StreamType = "Video"
			info.Width = toInt(s["width"])
			info.Height = toInt(s["height"])
			info.VideoCodec = strings.ToUpper(strVal(s["codec_name"]))
			fps := strVal(s["avg_frame_rate"])
			if fps == "" {
				fps = strVal(s["r_frame_rate"])
			}
			if fps != "" && fps != "0/0" && fps != "N/A" {
				entry.FrameRate = &fps
			}
			vr := detectVideoRange(s, tags)
			entry.VideoRange = &vr
			if p := strVal(s["profile"]); p != "" {
				entry.Profile = &p
			}
			if lv, ok := s["level"]; ok && lv != nil {
				lvs := fmt.Sprint(lv)
				if f, isF := lv.(float64); isF {
					lvs = strconv.FormatInt(int64(f), 10)
				}
				if lvs != "-99" && lvs != "" {
					entry.Level = &lvs
				}
			}
			if pf := strVal(s["pix_fmt"]); pf != "" {
				entry.PixelFormat = &pf
			}
			if sar := strVal(s["sample_aspect_ratio"]); sar != "" && sar != "N/A" && sar != "0:1" && sar != "1:1" {
				entry.AspectRatio = &sar
			}
			if depth := bitDepth(s, tags); depth != 0 {
				entry.BitDepth = &depth
			}
			fillVideoMeta(&entry, s)
		case "audio":
			entry.StreamType = "Audio"
			info.AudioCodec = strings.ToUpper(strVal(s["codec_name"]))
			if sr, ok := s["sample_rate"]; ok {
				if n, ok2 := toIntStrict(sr); ok2 {
					entry.SampleRate = &n
				}
			}
			if sf := strVal(s["sample_fmt"]); sf != "" {
				entry.SampleFormat = &sf
			}
			if layout := strVal(s["channel_layout"]); layout != "" {
				entry.ChannelLayout = &layout
			} else {
				ch := toInt(s["channels"])
				mapped := map[int]string{1: "mono", 2: "stereo", 6: "5.1", 8: "7.1"}[ch]
				entry.ChannelLayout = &mapped
			}
			if depth := bitDepth(s, tags); depth != 0 {
				entry.BitDepth = &depth
			}
			if lang != "" && !seenAudio[lang] {
				seenAudio[lang] = true
				audioLangs = append(audioLangs, lang)
			}
		case "subtitle":
			entry.StreamType = "Subtitle"
			if lang != "" && !seenSub[lang] {
				seenSub[lang] = true
				subLangs = append(subLangs, lang)
			}
		}
		info.Streams = append(info.Streams, entry)
	}
	info.AudioLanguages = strings.Join(audioLangs, ",")
	info.SubtitleLanguages = strings.Join(subLangs, ",")

	if chapters := ParseFFprobeChapters(data.ChaptersRaw); len(chapters) > 0 {
		info.Chapters = chapters
	}
	return info
}

func toIntStrict(v any) (int, bool) {
	switch t := v.(type) {
	case float64:
		return int(t), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(t))
		if err == nil {
			return n, true
		}
	}
	return 0, false
}

func int64Ptr(v int64) *int64       { return &v }
func float64Ptr(v float64) *float64 { return &v }
