package proto

// S7 · 字幕投递（subtitles.py + stream_routes._serve_subtitle）：
// 外挂三来源、格式转换、内封 ffmpeg 抽取与缓存。只过付费墙
// 第一层（DV-2），投递字节逐字对齐 Python。

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"
)

var (
	textSubCodecs  = map[string]bool{"subrip": true, "srt": true, "ass": true, "ssa": true, "mov_text": true, "webvtt": true, "text": true, "vtt": true, "smi": true, "sami": true, "ttml": true}
	imageSubCodecs = map[string]bool{"hdmv_pgs_subtitle": true, "pgssub": true, "dvd_subtitle": true, "dvdsub": true, "dvb_subtitle": true, "xsub": true}
	textExts       = map[string]bool{".srt": true, ".vtt": true, ".ass": true, ".ssa": true, ".sub": true, ".smi": true, ".sami": true, ".ttml": true, ".txt": true}
	rawOK          = map[string]map[string]bool{
		"srt": {".srt": true},
		"vtt": {".vtt": true},
		"ass": {".ass": true},
		"ssa": {".ssa": true},
		"sub": {".sub": true},
		"smi": {".smi": true, ".sami": true},
	}
	subMIME = map[string]string{
		"vtt": "text/vtt; charset=utf-8",
		"srt": "application/x-subrip; charset=utf-8",
		"ass": "text/x-ssa; charset=utf-8",
		"ssa": "text/x-ssa; charset=utf-8",
	}
)

const subDefaultMIME = "text/plain; charset=utf-8"

func subMIMEFor(fmt string) string {
	if m, ok := subMIME[fmt]; ok {
		return m
	}
	return subDefaultMIME
}

var (
	srtTSRe   = regexp.MustCompile(`(\d{2}:\d{2}:\d{2}),(\d{3})`)
	vttTSRe   = regexp.MustCompile(`(\d{2}:\d{2}:\d{2})\.(\d{3})`)
	assTagRe  = regexp.MustCompile(`\{[^}]*\}`)
	assTimeRe = regexp.MustCompile(`(\d+):(\d{2}):(\d{2})[.:](\d{1,3})`)
)

var assSkipPrefixes = []string{
	"format:", "title:", "scripttype:", "wrapstyle:", "scaledborderandshadow:",
	"collisions:", "playres", "yscrolledby:", "timer:", "synctime",
}

// decodeText 对齐 decode_text：utf-8-sig → utf-8 → gb18030 →
// big5 → utf-16 → utf-8 ignore。GB/Big5 用回编码校验近似
// Python 的严格解码失败语义。
func decodeText(raw []byte) string {
	if s, ok := decodeUTF8Sig(raw); ok {
		return s
	}
	if s, ok := strictUTF8(raw); ok {
		return s
	}
	if s, ok := decodeRoundTrip(raw, simplifiedchinese.GB18030.NewDecoder(),
		simplifiedchinese.GB18030.NewEncoder()); ok {
		return s
	}
	if s, ok := decodeRoundTrip(raw, traditionalchinese.Big5.NewDecoder(),
		traditionalchinese.Big5.NewEncoder()); ok {
		return s
	}
	if s, ok := decodeUTF16(raw); ok {
		return s
	}
	return string(dropInvalidUTF8(raw))
}

func decodeUTF8Sig(raw []byte) (string, bool) {
	body := raw
	if len(body) >= 3 && body[0] == 0xEF && body[1] == 0xBB && body[2] == 0xBF {
		body = body[3:]
	}
	return strictUTF8(body)
}

func strictUTF8(raw []byte) (string, bool) {
	if isValidUTF8(raw) {
		return string(raw), true
	}
	return "", false
}

func isValidUTF8(b []byte) bool {
	for i := 0; i < len(b); {
		c := b[i]
		if c < 0x80 {
			i++
			continue
		}
		var n int
		switch {
		case c&0xE0 == 0xC0:
			n = 1
		case c&0xF0 == 0xE0:
			n = 2
		case c&0xF8 == 0xF0:
			n = 3
		default:
			return false
		}
		if i+n >= len(b) {
			return false
		}
		for j := 1; j <= n; j++ {
			if b[i+j]&0xC0 != 0x80 {
				return false
			}
		}
		i += n + 1
	}
	return true
}

func dropInvalidUTF8(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); {
		c := b[i]
		if c < 0x80 {
			out = append(out, c)
			i++
			continue
		}
		var n int
		switch {
		case c&0xE0 == 0xC0:
			n = 1
		case c&0xF0 == 0xE0:
			n = 2
		case c&0xF8 == 0xF0:
			n = 3
		default:
			i++
			continue
		}
		ok := i+n < len(b)
		if ok {
			for j := 1; j <= n; j++ {
				if b[i+j]&0xC0 != 0x80 {
					ok = false
					break
				}
			}
		}
		if !ok {
			i++
			continue
		}
		out = append(out, b[i:i+n+1]...)
		i += n + 1
	}
	return out
}

func decodeRoundTrip(raw []byte, dec *encoding.Decoder, enc *encoding.Encoder) (string, bool) {
	decoded, err := dec.String(string(raw))
	if err != nil {
		return "", false
	}
	back, err := enc.String(decoded)
	if err != nil || back != string(raw) {
		return "", false
	}
	return decoded, true
}

func decodeUTF16(raw []byte) (string, bool) {
	dec := unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewDecoder()
	s, err := dec.String(string(raw))
	if err != nil {
		return "", false
	}
	return s, true
}

// srtToVtt 对齐 srt_to_vtt。
func srtToVtt(text string) string {
	body := srtTSRe.ReplaceAllString(
		strings.ReplaceAll(text, "\r\n", "\n"), "${1}.${2}")
	body = strings.TrimLeft(body, "\ufeff")
	return "WEBVTT\n\n" + strings.TrimSpace(body) + "\n"
}

// vttToSrt 对齐 vtt_to_srt。
func vttToSrt(text string) string {
	body := strings.ReplaceAll(text, "\r\n", "\n")
	lstripped := strings.TrimLeftFunc(body, isPySpace)
	if strings.HasPrefix(lstripped, "WEBVTT") {
		body = strings.TrimLeft(lstripped[len("WEBVTT"):], "\n")
	}
	return strings.TrimSpace(vttTSRe.ReplaceAllString(body, "${1},${2}")) + "\n"
}

func isPySpace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r' ||
		r == '\v' || r == '\f' || r == '\x1c' || r == '\x1d' ||
		r == '\x1e' || r == '\x1f' || r == '\x85' || r == '\xa0'
}

// assToVtt 对齐 ass_to_vtt。
func assToVtt(text string) string {
	out := []string{"WEBVTT", ""}
	inEvents := false
	for _, rawLine := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inEvents = strings.ToLower(line) == "[events]"
			continue
		}
		if !inEvents || line == "" {
			continue
		}
		lower := strings.ToLower(line)
		skip := false
		for _, p := range assSkipPrefixes {
			if strings.HasPrefix(lower, p) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		parts := strings.SplitN(line, ",", 10)
		if len(parts) < 10 || !strings.HasPrefix(strings.ToLower(parts[0]), "dialogue") {
			continue
		}
		start, ok1 := assTimestamp(parts[1])
		end, ok2 := assTimestamp(parts[2])
		if !ok1 || !ok2 {
			continue
		}
		body := assTagRe.ReplaceAllString(parts[9], "")
		body = strings.ReplaceAll(body, `\N`, "\n")
		body = strings.ReplaceAll(body, `\n`, "\n")
		body = strings.TrimSpace(body)
		if body != "" {
			out = append(out, start+" --> "+end, body, "")
		}
	}
	return strings.Join(out, "\n")
}

func assTimestamp(value string) (string, bool) {
	m := assTimeRe.FindStringSubmatch(strings.TrimSpace(value))
	if m == nil {
		return "", false
	}
	// fullmatch 语义：FindStringSubmatch 不锚定尾部，手工校验。
	full := assTimeRe.FindString(strings.TrimSpace(value))
	if full != strings.TrimSpace(value) {
		return "", false
	}
	h, _ := strconv.Atoi(m[1])
	frac := m[4]
	for len(frac) < 3 {
		frac += "0"
	}
	frac = frac[:3]
	fracInt, _ := strconv.Atoi(frac)
	return fmt.Sprintf("%02d:%s:%s.%03d", h, m[2], m[3], fracInt), true
}

// toVtt 对齐 to_vtt。
func toVtt(text string) string {
	stripped := strings.TrimLeft(text, "\ufeff \t\r\n")
	if strings.HasPrefix(stripped, "WEBVTT") {
		return text
	}
	if strings.Contains(text, "[Script Info]") || assTimeRe.MatchString(text) {
		return assToVtt(text)
	}
	return srtToVtt(text)
}

func isTextTrack(codec string) bool {
	c := strings.ToLower(codec)
	if imageSubCodecs[c] {
		return false
	}
	return textSubCodecs[c] || c == ""
}

// ---------------------------------------------------------------------------
// 字幕轨查询
// ---------------------------------------------------------------------------

type subStream struct {
	ID           int64
	StreamIndex  int64
	StreamType   string
	Codec        string
	IsExternal   bool
	ExternalPath string
}

func (s *Server) itemStreams(ctx context.Context, itemID int64) []subStream {
	rows, err := s.pool.Query(ctx, `SELECT id, stream_index,
		COALESCE(stream_type,''), COALESCE(codec,''), is_external,
		COALESCE(external_path,'') FROM emby_media_streams
		WHERE item_id=$1 ORDER BY id`, itemID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []subStream
	for rows.Next() {
		var st subStream
		if err := rows.Scan(&st.ID, &st.StreamIndex, &st.StreamType,
			&st.Codec, &st.IsExternal, &st.ExternalPath); err == nil {
			out = append(out, st)
		}
	}
	return out
}

func findSubtitleStream(streams []subStream, subIndex string) (*subStream, *s7HTTPError) {
	idx, err := strconv.ParseInt(strings.TrimSpace(subIndex), 10, 64)
	if err != nil {
		// Python int() 容忍首尾空白但不容忍小数/杂质。
		return nil, s7Err(404, "Subtitle stream not found")
	}
	for i := range streams {
		if strings.ToLower(streams[i].StreamType) == "subtitle" &&
			streams[i].StreamIndex == idx {
			return &streams[i], nil
		}
	}
	return nil, s7Err(404, "Subtitle stream not found")
}

func subtitleOrdinal(streams []subStream, target *subStream) int {
	var subs []subStream
	for _, st := range streams {
		if strings.ToLower(st.StreamType) == "subtitle" {
			subs = append(subs, st)
		}
	}
	// 按 stream_index 排序（稳定）。
	for i := 1; i < len(subs); i++ {
		for j := i; j > 0 && subs[j].StreamIndex < subs[j-1].StreamIndex; j-- {
			subs[j], subs[j-1] = subs[j-1], subs[j]
		}
	}
	for i := range subs {
		if subs[i].ID == target.ID {
			return i
		}
	}
	return 0
}

// ---------------------------------------------------------------------------
// 渲染
// ---------------------------------------------------------------------------

func writeSubtitleText(w http.ResponseWriter, text, mimeType string) {
	h := w.Header()
	h.Set("Content-Type", mimeType)
	h.Set("Content-Length", strconv.Itoa(len(text)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(text))
}

// renderExternalText 对齐 render_external_text。
func renderExternalText(w http.ResponseWriter, text, ext, format string) *s7HTTPError {
	ext = strings.ToLower(ext)
	if ext != "" && !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	if !textExts[ext] {
		return s7Err(415, "该外挂字幕不是文本字幕")
	}
	if rawOK[format] != nil && rawOK[format][ext] {
		writeSubtitleText(w, text, subMIMEFor(format))
		return nil
	}
	vtt := toVtt(text)
	switch format {
	case "vtt":
		writeSubtitleText(w, vtt, subMIME["vtt"])
	case "srt":
		writeSubtitleText(w, vttToSrt(vtt), subMIME["srt"])
	default:
		writeSubtitleText(w, vtt, subDefaultMIME)
	}
	return nil
}

// resolveMountSource 对齐 mounts.mount_source_resolver。
func (s *Server) resolveMountSource(ctx context.Context, path string) (string, map[string]string, bool) {
	if !isMountPath(path) {
		return "", nil, false
	}
	target, err := s.resolvePlayTarget(ctx, path, nil)
	if err != nil || target.Kind != "url" {
		return "", nil, false
	}
	return target.Value, target.Headers, true
}

// fetchRemoteBytes 对齐 fetch_remote_bytes。
func fetchRemoteBytes(ctx context.Context, rawurl string, headers map[string]string) ([]byte, *s7HTTPError) {
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawurl, nil)
	if err != nil {
		return nil, s7Err(504, fmt.Sprintf("远程字幕取回失败: %v", err))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, s7Err(504, fmt.Sprintf("远程字幕取回失败: %v", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, s7Err(404, fmt.Sprintf("远程字幕取不到（HTTP %d）", resp.StatusCode))
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, s7Err(504, fmt.Sprintf("远程字幕取回失败: %v", err))
	}
	return body, nil
}

// renderExternalSource 对齐 render_external_source。
func (s *Server) renderExternalSource(ctx context.Context, w http.ResponseWriter,
	path, format string) *s7HTTPError {
	ext := strings.ToLower(filepath.Ext(path))
	if st, err := os.Stat(path); err == nil && !st.IsDir() {
		raw, rerr := os.ReadFile(path)
		if rerr == nil {
			return renderExternalText(w, decodeText(raw), ext, format)
		}
	}
	if url, headers, ok := s.resolveMountSource(ctx, path); ok {
		raw, herr := fetchRemoteBytes(ctx, url, headers)
		if herr != nil {
			return herr
		}
		return renderExternalText(w, decodeText(raw), ext, format)
	}
	return s7Err(404, "Subtitle file not found")
}

func subCacheDir() string {
	if d := os.Getenv("EMBY_SUBTITLE_DIR"); d != "" {
		return d
	}
	base := os.Getenv("EMBY_CACHE_DIR")
	if base == "" {
		// 抽取缓存必须落持久卷：/tmp 随容器重建清空，每次发版后
		// 内嵌字幕都要重新抽取（真机实测 ~20 秒无字幕，2026-12-30）。
		if st, err := os.Stat("/data"); err == nil && st.IsDir() {
			return "/data/subs"
		}
		base = "/tmp/aetrix_cache"
	}
	return filepath.Join(base, "subs")
}

func ffmpegPath() string {
	if p := os.Getenv("EMBY_FFMPEG_PATH"); p != "" {
		return p
	}
	return "ffmpeg"
}

// subtitleExtractJob 是内嵌字幕抽取的单飞任务（照音频转码
// audioTranscodeJobs 的 job map 形态）：同条目同轨并发请求只
// 起一个 ffmpeg，其余等同一结果/同一错误，不再同集并发 N 个
// ffmpeg 各抽一份。
type subtitleExtractJob struct {
	done chan struct{}
	path string
	herr *s7HTTPError
}

var (
	subtitleExtractJobsMu sync.Mutex
	subtitleExtractJobs   = map[string]*subtitleExtractJob{}
)

// subtitleExtractMaxConcurrent 是内嵌字幕抽取的全局并发上限
// （A 单 P2②）：单飞只合并同条目同轨，不同条目并发此前各起
// 一个 ffmpeg 无上限——抽取要把整文件从挂载读一遍，4 路已够
// 覆盖正常并发点播，再多只抢上游带宽与 CPU。
const subtitleExtractMaxConcurrent = 4

// subtitleExtractMaxWaiting 是排队等待抽取名额的任务数上限
// （distinct 条目同轨才各占一席，同轨已在 job map 去重）：
// 队列满新任务直接 503 让播放器稍后重试，不无限堆积等待
// goroutine 与挂死的请求。
const subtitleExtractMaxWaiting = 32

// subtitleExtractGate 是抽取全局信号量＋有界排队。acquire
// 未满立即放行；已满进队列等待，等待者数达上限立即回
// false（队列满）。
type subtitleExtractGate struct {
	sem        chan struct{}
	maxWaiting int
	mu         sync.Mutex
	waiting    int
}

func newSubtitleExtractGate(limit, maxWaiting int) *subtitleExtractGate {
	return &subtitleExtractGate{sem: make(chan struct{}, limit), maxWaiting: maxWaiting}
}

func (g *subtitleExtractGate) acquire() bool {
	select {
	case g.sem <- struct{}{}:
		return true
	default:
	}
	g.mu.Lock()
	if g.waiting >= g.maxWaiting {
		g.mu.Unlock()
		return false
	}
	g.waiting++
	g.mu.Unlock()
	g.sem <- struct{}{}
	g.mu.Lock()
	g.waiting--
	g.mu.Unlock()
	return true
}

func (g *subtitleExtractGate) release() {
	<-g.sem
}

// subtitleExtractGateInst 是全进程唯一的抽取并发闸（proto 单
// 进程服务全部字幕请求）。变量形态供测试换小闸验证排队满。
var subtitleExtractGateInst = newSubtitleExtractGate(subtitleExtractMaxConcurrent, subtitleExtractMaxWaiting)

// extractEmbedded 对齐 extract_embedded：回缓存文件路径。
// 缓存命中直接回；未命中经 job map 单飞合并（键
// itemGUID+streamIndex，与缓存文件名同键）。
func (s *Server) extractEmbedded(ctx context.Context, mediaPath, itemGUID string,
	streamIndex int64, ordinal int) (string, *s7HTTPError) {
	cached := filepath.Join(subCacheDir(),
		fmt.Sprintf("%s_%d.vtt", itemGUID, streamIndex))
	if st, err := os.Stat(cached); err == nil && st.Size() > 0 {
		return cached, nil
	}
	key := fmt.Sprintf("%s|%d", itemGUID, streamIndex)
	subtitleExtractJobsMu.Lock()
	job, ok := subtitleExtractJobs[key]
	if !ok {
		job = &subtitleExtractJob{done: make(chan struct{})}
		subtitleExtractJobs[key] = job
		go s.runSubtitleExtractJob(job, key, ctx, mediaPath, itemGUID, streamIndex, ordinal)
	}
	subtitleExtractJobsMu.Unlock()
	// 等待 select 本请求 ctx：客户端断开/请求超时只解除本
	// 等待者，后台抽取任务不受影响（WithoutCancel），抽完
	// 照常落缓存供后续请求命中；不再把 handler goroutine
	// 挂到抽取结束（最长 900 秒）。
	select {
	case <-job.done:
		return job.path, job.herr
	case <-ctx.Done():
		if ctx.Err() == context.DeadlineExceeded {
			return "", s7Err(504, "字幕抽取等待超时，请稍后重试")
		}
		return "", s7Err(499, "请求已取消")
	}
}

// runSubtitleExtractJob 在后台跑抽取：ctx 剥离取消
// （WithoutCancel 保留值，如挂载解析要的请求上下文），首个
// 请求方断开不连累同轨等待者；抽完落缓存，后续请求直接命中。
func (s *Server) runSubtitleExtractJob(job *subtitleExtractJob, key string,
	ctx context.Context, mediaPath, itemGUID string, streamIndex int64, ordinal int) {
	defer func() {
		if r := recover(); r != nil {
			job.path = ""
			job.herr = s7Err(500, "字幕抽取失败")
		}
		// 先摘表再放行等待者：失败后紧接着的新请求能重新抽取
		// （不吃本轮共享错误）；成功时新请求走缓存命中快路径。
		subtitleExtractJobsMu.Lock()
		if subtitleExtractJobs[key] == job {
			delete(subtitleExtractJobs, key)
		}
		subtitleExtractJobsMu.Unlock()
		close(job.done)
	}()
	// 全局信号量：超限排队，队列满直接 503（同轨等待者共享
	// 同一 503，播放器稍后重试时重新抽取）。名额在解析挂载
	// 输入前取得，上游解析与 ffmpeg 一并有界。
	if !subtitleExtractGateInst.acquire() {
		job.herr = s7Err(503, "字幕抽取排队已满，请稍后重试")
		return
	}
	defer subtitleExtractGateInst.release()
	job.path, job.herr = s.extractEmbeddedOnce(context.WithoutCancel(ctx),
		mediaPath, itemGUID, streamIndex, ordinal)
}

// extractEmbeddedOnce 是单次抽取本体（原 extractEmbedded）。
func (s *Server) extractEmbeddedOnce(ctx context.Context, mediaPath, itemGUID string,
	streamIndex int64, ordinal int) (string, *s7HTTPError) {
	cached := filepath.Join(subCacheDir(),
		fmt.Sprintf("%s_%d.vtt", itemGUID, streamIndex))
	if st, err := os.Stat(cached); err == nil && st.Size() > 0 {
		return cached, nil
	}
	var inputHeaders map[string]string
	if url, headers, ok := s.resolveMountSource(ctx, mediaPath); ok {
		mediaPath = url
		inputHeaders = headers
	}
	isRemote := strings.HasPrefix(mediaPath, "http://") ||
		strings.HasPrefix(mediaPath, "https://")
	if mediaPath == "" || (!isRemote && !isFile(mediaPath)) {
		return "", s7Err(404, "Media file not found")
	}
	ffmpeg := ffmpegPath()
	if _, err := exec.LookPath(ffmpeg); err != nil {
		return "", s7Err(503, "服务器未安装 ffmpeg，无法抽取内封字幕")
	}
	_ = os.MkdirAll(subCacheDir(), 0o755)
	tmp := fmt.Sprintf("%s.%d.%s.part", cached, os.Getpid(), randomHex16())
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	if len(inputHeaders) > 0 {
		var hb strings.Builder
		for k, v := range inputHeaders {
			hb.WriteString(k + ": " + v + "\r\n")
		}
		args = append(args, "-headers", hb.String())
	}
	args = append(args, "-i", mediaPath, "-map",
		fmt.Sprintf("0:s:%d", ordinal), "-c:s", "webvtt", "-f", "webvtt", tmp)
	runCtx, cancel := context.WithTimeout(context.Background(), 900*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, ffmpeg, args...)
	runErr := cmd.Run()
	if runCtx.Err() == context.DeadlineExceeded {
		_ = os.Remove(tmp)
		return "", s7Err(504, "字幕抽取超时")
	}
	peerPublished := func() bool {
		st, err := os.Stat(cached)
		return err == nil && st.Size() > 0
	}
	st, statErr := os.Stat(tmp)
	if runErr != nil || statErr != nil || st.Size() == 0 {
		_ = os.Remove(tmp)
		if peerPublished() {
			return cached, nil
		}
		return "", s7Err(404, "该字幕轨无法抽取为文本字幕")
	}
	if err := os.Rename(tmp, cached); err != nil {
		if peerPublished() {
			return cached, nil
		}
		return "", s7Err(404, "该字幕轨无法抽取为文本字幕")
	}
	return cached, nil
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func randomHex16() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	const digits = "0123456789abcdef"
	out := make([]byte, 16)
	for i, c := range b {
		out[i*2] = digits[c>>4]
		out[i*2+1] = digits[c&0xf]
	}
	return string(out)
}

// renderSubtitle 对齐 render_subtitle（调用方已过门禁与轨查找）。
func (s *Server) renderSubtitle(ctx context.Context, w http.ResponseWriter,
	it *s5Item, stream *subStream, format string, ordinal int) *s7HTTPError {
	format = strings.TrimPrefix(strings.ToLower(format), ".")
	if format == "" {
		format = "vtt"
	}
	if rawOK[format] == nil {
		format = "vtt"
	}
	external := ""
	if stream.IsExternal {
		external = strings.TrimSpace(stream.ExternalPath)
	}
	if external != "" {
		return s.renderExternalSource(ctx, w, external, format)
	}
	if !isTextTrack(stream.Codec) {
		return s7Err(415, "图片类字幕（PGS/VobSub）不支持直接投递")
	}
	path, herr := s.extractEmbedded(ctx, it.FilePath, it.GUID,
		stream.StreamIndex, ordinal)
	if herr != nil {
		return herr
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return s7Err(404, "该字幕轨无法抽取为文本字幕")
	}
	vtt := decodeText(raw)
	switch format {
	case "srt":
		writeSubtitleText(w, vttToSrt(vtt), subMIME["srt"])
	case "vtt":
		writeSubtitleText(w, vtt, subMIME["vtt"])
	default:
		writeSubtitleText(w, vtt, subDefaultMIME)
	}
	return nil
}
