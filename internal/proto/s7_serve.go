package proto

// S7 · 出字节层：serve_file（streaming.py 的本地文件腿）、
// Starlette FileResponse（File/Download 的字节口径）、进程内
// 中继调用与 _observe_traffic 出口（egress 替换/302 记次/字节计量）。

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/relay"
)

// ---------------------------------------------------------------------------
// Range 并发限流（playback_tune.RangeConcurrencyLimiter）
// ---------------------------------------------------------------------------

type rangeLease struct {
	id int64
	at time.Time
}

type rangeLimiter struct {
	mu     sync.Mutex
	leases map[string][]rangeLease
	nextID int64
}

func newRangeLimiter() *rangeLimiter {
	return &rangeLimiter{leases: map[string][]rangeLease{}, nextID: 1}
}

const (
	rangeLimiterMax       = 3
	rangeLeaseTTL         = 300 * time.Second
	serveChunkSize        = 256 * 1024
	serveReadChunk        = 1024 * 1024
	rangeDefaultWindowMul = 200
)

func (l *rangeLimiter) tryAcquire(path string) (int64, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	kept := l.leases[path][:0]
	for _, ls := range l.leases[path] {
		if now.Sub(ls.at) <= rangeLeaseTTL {
			kept = append(kept, ls)
		}
	}
	if len(kept) >= rangeLimiterMax {
		l.leases[path] = kept
		return 0, false
	}
	id := l.nextID
	l.nextID++
	l.leases[path] = append(kept, rangeLease{id: id, at: now})
	return id, true
}

func (l *rangeLimiter) release(path string, id int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ls := l.leases[path]
	for i, x := range ls {
		if x.id == id {
			l.leases[path] = append(ls[:i], ls[i+1:]...)
			return
		}
	}
}

// ---------------------------------------------------------------------------
// FUSE 路径（streaming.is_fuse_path）
// ---------------------------------------------------------------------------

func fusePrefixes() []string {
	raw := os.Getenv("EMBY_FUSE_PREFIXES")
	if raw == "" {
		raw = "/mnt/mp/,/mnt/paul/"
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func isFusePath(path string) bool {
	if path == "" {
		return false
	}
	for _, p := range fusePrefixes() {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// serve_file（streaming.serve_file）
// ---------------------------------------------------------------------------

var serveRangeRe = regexp.MustCompile(`bytes=(\d*)-(\d*)`)

// s7TrafficCtx 承载 _observe_traffic / 本地腿计量所需的请求侧状态。
type s7TrafficCtx struct {
	UserID     *int64 // 流量归属（teams 口径后）
	EntryHost  string
	Range      string
	DeviceID   string
	DeviceName string
	Client     string
}

// serveFile 对齐 streaming.serve_file：返回最终状态码（供 watch
// activity 记录）；错误以 JSON detail 写出（HTTPException 形态）。
func (s *Server) serveFile(w http.ResponseWriter, r *http.Request,
	fsPath, mediaType, cacheControl string, tc *s7TrafficCtx) int {
	st, err := os.Stat(fsPath)
	if fsPath == "" || err != nil || st.IsDir() {
		writeDetail(w, http.StatusNotFound, "Media file not found")
		return http.StatusNotFound
	}
	size := st.Size()
	fuse := isFusePath(fsPath)

	writeCommon := func(h http.Header) {
		h.Set("Accept-Ranges", "bytes")
		h.Set("X-Accel-Buffering", "no")
		if cacheControl != "" {
			h.Set("Cache-Control", cacheControl)
		}
	}

	rangeHeader := r.Header.Get("Range")
	if rangeHeader == "" {
		// Starlette FileResponse 整文件（ETag 为 md5 形态）。
		h := w.Header()
		writeCommon(h)
		h.Set("Content-Type", mediaType)
		h.Set("Content-Length", strconv.FormatInt(size, 10))
		h.Set("Last-Modified", st.ModTime().UTC().Format(http.TimeFormat))
		h.Set("ETag", starletteETag(st))
		w.WriteHeader(http.StatusOK)
		n := copyFileRange(w, fsPath, 0, size, fuse)
		s.trafficLocalNote(tc, n)
		return http.StatusOK
	}

	m := serveRangeRe.FindStringSubmatch(rangeHeader)
	if m == nil {
		writeDetail(w, http.StatusRequestedRangeNotSatisfiable, "Invalid Range")
		return http.StatusRequestedRangeNotSatisfiable
	}
	var start, end int64
	if m[1] == "" {
		// 后缀形 bytes=-N。
		n, _ := strconv.ParseInt(m[2], 10, 64)
		if m[2] == "" || n <= 0 {
			writeDetail(w, http.StatusRequestedRangeNotSatisfiable, "Invalid Range")
			return http.StatusRequestedRangeNotSatisfiable
		}
		start = size - n
		if start < 0 {
			start = 0
		}
		end = size - 1
	} else {
		start, _ = strconv.ParseInt(m[1], 10, 64)
		if m[2] != "" {
			end, _ = strconv.ParseInt(m[2], 10, 64)
		} else {
			end = start + serveChunkSize*rangeDefaultWindowMul - 1
		}
		if end > size-1 {
			end = size - 1
		}
	}
	if start > end || start >= size {
		writeDetail(w, http.StatusRequestedRangeNotSatisfiable,
			"Requested range not satisfiable")
		return http.StatusRequestedRangeNotSatisfiable
	}

	lease, ok := s.s7.rangeLimiter.tryAcquire(fsPath)
	if !ok {
		writeDetail(w, http.StatusServiceUnavailable, "Server busy, retry later")
		return http.StatusServiceUnavailable
	}
	defer s.s7.rangeLimiter.release(fsPath, lease)

	length := end - start + 1
	h := w.Header()
	writeCommon(h)
	h.Set("Content-Type", mediaType)
	h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	if !fuse {
		h.Set("Content-Length", strconv.FormatInt(length, 10))
	}
	h.Set("ETag", fmt.Sprintf("\"%d-%d\"", st.ModTime().Unix(), size))
	h.Set("Last-Modified", st.ModTime().UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusPartialContent)
	n := copyFileRange(w, fsPath, start, length, fuse)
	s.trafficLocalNote(tc, n)
	return http.StatusPartialContent
}

// copyFileRange 按 READ_CHUNK 拷贝 [start, start+length)；FUSE 读
// 失败重试 3 次（0.5s×次线性退避）。返回实际写出字节数。
func copyFileRange(w http.ResponseWriter, fsPath string, start, length int64, fuse bool) int64 {
	f, err := os.Open(fsPath)
	if err != nil {
		return 0
	}
	defer f.Close()
	if _, err := f.Seek(start, 0); err != nil {
		return 0
	}
	var written int64
	buf := make([]byte, serveReadChunk)
	remaining := length
	for remaining > 0 {
		want := int64(len(buf))
		if remaining < want {
			want = remaining
		}
		var n int
		var rerr error
		for attempt := 0; ; attempt++ {
			n, rerr = f.Read(buf[:want])
			if rerr == nil || n > 0 || !fuse || attempt >= 3 {
				break
			}
			time.Sleep(time.Duration(500*(attempt+1)) * time.Millisecond)
			// 读失败后位置未前进，直接重试同一段。
		}
		if n > 0 {
			wn, werr := w.Write(buf[:n])
			written += int64(wn)
			remaining -= int64(n)
			if werr != nil {
				return written
			}
		}
		if rerr != nil || n == 0 {
			break
		}
	}
	return written
}

func (s *Server) trafficLocalNote(tc *s7TrafficCtx, n int64) {
	if tc == nil || n <= 0 || tc.UserID == nil {
		return
	}
	s.trafficNoteBytes(*tc.UserID, tc.EntryHost, n, "local")
}

// ---------------------------------------------------------------------------
// Starlette FileResponse（File / Download 字节口径）
// ---------------------------------------------------------------------------

type malformedRange struct{ content string }

func (e *malformedRange) Error() string { return e.content }

type rangeNotSatisfiable struct{ maxSize int64 }

func (e *rangeNotSatisfiable) Error() string { return "range not satisfiable" }

// parseStarletteRanges 对齐 FileResponse._parse_range_header +
// _parse_ranges（区间为 [start, end) 半开）。
func parseStarletteRanges(header string, fileSize int64) ([][2]int64, error) {
	idx := strings.Index(header, "=")
	if idx < 0 {
		return nil, &malformedRange{"Malformed range header."}
	}
	units := strings.TrimSpace(strings.ToLower(header[:idx]))
	rangePart := header[idx+1:]
	if units != "bytes" {
		return nil, &malformedRange{"Only support bytes range"}
	}
	if strings.Count(rangePart, ",")+1 > 100 {
		return [][2]int64{}, nil
	}
	var ranges [][2]int64
	for _, part := range strings.Split(rangePart, ",") {
		part = strings.TrimSpace(part)
		if part == "" || part == "-" {
			continue
		}
		dash := strings.Index(part, "-")
		if dash < 0 {
			continue
		}
		startStr := strings.TrimSpace(part[:dash])
		endStr := strings.TrimSpace(part[dash+1:])
		var start, end int64
		var perr error
		if startStr == "" {
			var suffix int64
			suffix, perr = strconv.ParseInt(endStr, 10, 64)
			if perr != nil {
				continue
			}
			start = fileSize - suffix
			if start < 0 {
				start = 0
			}
			end = fileSize
		} else {
			start, perr = strconv.ParseInt(startStr, 10, 64)
			if perr != nil {
				continue
			}
			if endStr != "" {
				var ev int64
				ev, perr = strconv.ParseInt(endStr, 10, 64)
				if perr != nil {
					continue
				}
				if ev < fileSize {
					end = ev + 1
				} else {
					end = fileSize
				}
			} else {
				end = fileSize
			}
		}
		ranges = append(ranges, [2]int64{start, end})
	}
	if len(ranges) == 0 {
		return nil, &malformedRange{"Range header: range must be requested"}
	}
	for _, rg := range ranges {
		if !(0 <= rg[0] && rg[0] < fileSize) {
			return nil, &rangeNotSatisfiable{fileSize}
		}
	}
	for _, rg := range ranges {
		if rg[0] >= rg[1] {
			return nil, &malformedRange{"Range header: start must be less than end"}
		}
	}
	if len(ranges) == 1 {
		return ranges, nil
	}
	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i][0] != ranges[j][0] {
			return ranges[i][0] < ranges[j][0]
		}
		return ranges[i][1] < ranges[j][1]
	})
	merged := [][2]int64{ranges[0]}
	for _, rg := range ranges[1:] {
		last := &merged[len(merged)-1]
		if rg[0] <= last[1] {
			if rg[1] > last[1] {
				last[1] = rg[1]
			}
		} else {
			merged = append(merged, rg)
		}
	}
	return merged, nil
}

func starletteETag(st os.FileInfo) string {
	mt := st.ModTime()
	base := strconv.FormatFloat(
		float64(mt.Unix())+float64(mt.Nanosecond())/1e9, 'f', -1, 64) +
		"-" + strconv.FormatInt(st.Size(), 10)
	sum := md5.Sum([]byte(base))
	return "\"" + hex.EncodeToString(sum[:]) + "\""
}

// mimeTypeForName 对齐 Python mimetypes.guess_type 的常用媒体项；
// 未知回 application/octet-stream。
func mimeTypeForName(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if ext == "" {
		return "application/octet-stream"
	}
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	return "application/octet-stream"
}

func contentDisposition(filename string) string {
	quoted := urlQuotePath(filename)
	if quoted == filename {
		return fmt.Sprintf("attachment; filename=\"%s\"", filename)
	}
	return "attachment; filename*=utf-8''" + quoted
}

// urlQuotePath 对齐 urllib.parse.quote（safe='/'）。
func urlQuotePath(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || strings.ContainsRune("_.-~/", rune(c)) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// starletteFileResponse 对齐 Starlette 1.10 FileResponse 的线上
// 字节与头。文件不存在 → 500（RuntimeError 形态，纯文本）。
func starletteFileResponse(w http.ResponseWriter, r *http.Request,
	fsPath, filename string) int {
	st, err := os.Stat(fsPath)
	if err != nil || st.IsDir() {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("Internal Server Error"))
		return http.StatusInternalServerError
	}
	size := st.Size()
	mediaType := mimeTypeForName(filenameOrPath(filename, fsPath))
	h := w.Header()
	h.Set("Accept-Ranges", "bytes")
	if filename != "" {
		h.Set("Content-Disposition", contentDisposition(filename))
	}
	h.Set("Content-Type", mediaType)
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	h.Set("Last-Modified", st.ModTime().UTC().Format(http.TimeFormat))
	h.Set("ETag", starletteETag(st))

	headOnly := r.Method == http.MethodHead
	rangeHeader := r.Header.Get("Range")
	ifRange := r.Header.Get("If-Range")
	useRange := rangeHeader != "" &&
		(ifRange == "" || shouldUseRange(ifRange, h))
	if !useRange {
		w.WriteHeader(http.StatusOK)
		if !headOnly {
			copyFileRange(w, fsPath, 0, size, false)
		}
		return http.StatusOK
	}
	ranges, perr := parseStarletteRanges(rangeHeader, size)
	if perr != nil {
		// Starlette 的 400/416 是独立 PlainTextResponse：不带
		// FileResponse 的 stat 头与 disposition（夹具实测）。
		h2 := w.Header()
		for _, k := range []string{
			"Accept-Ranges", "Content-Disposition", "ETag", "Last-Modified",
		} {
			h2.Del(k)
		}
		h2.Set("Content-Type", "text/plain; charset=utf-8")
		switch e := perr.(type) {
		case *malformedRange:
			h2.Set("Content-Length", strconv.Itoa(len(e.content)))
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(e.content))
			return http.StatusBadRequest
		case *rangeNotSatisfiable:
			h2.Set("Content-Range", fmt.Sprintf("bytes */%d", e.maxSize))
			h2.Set("Content-Length", "0")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return http.StatusRequestedRangeNotSatisfiable
		}
	}
	if len(ranges) == 0 {
		w.WriteHeader(http.StatusOK)
		if !headOnly {
			copyFileRange(w, fsPath, 0, size, false)
		}
		return http.StatusOK
	}
	if len(ranges) == 1 {
		start, end := ranges[0][0], ranges[0][1]
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, size))
		h.Set("Content-Length", strconv.FormatInt(end-start, 10))
		w.WriteHeader(http.StatusPartialContent)
		if !headOnly {
			copyFileRange(w, fsPath, start, end-start, false)
		}
		return http.StatusPartialContent
	}
	// 多段 multipart/byteranges。
	var rnd [13]byte
	_, _ = rand.Read(rnd[:])
	boundary := hex.EncodeToString(rnd[:])
	ct := mediaType
	contentLength := 4 + len(boundary)
	for _, rg := range ranges {
		contentLength += len(strconv.FormatInt(rg[0], 10)) +
			len(strconv.FormatInt(rg[1]-1, 10)) + 49 + len(boundary) +
			len(ct) + len(strconv.FormatInt(size, 10)) + int(rg[1]-rg[0])
	}
	h.Set("Content-Type", "multipart/byteranges; boundary="+boundary)
	h.Set("Content-Length", strconv.Itoa(contentLength))
	w.WriteHeader(http.StatusPartialContent)
	if !headOnly {
		f, ferr := os.Open(fsPath)
		if ferr == nil {
			defer f.Close()
			buf := make([]byte, 64*1024)
			for _, rg := range ranges {
				fmt.Fprintf(w, "--%s\r\nContent-Type: %s\r\nContent-Range: bytes %d-%d/%d\r\n\r\n",
					boundary, ct, rg[0], rg[1]-1, size)
				_, _ = f.Seek(rg[0], 0)
				remaining := rg[1] - rg[0]
				for remaining > 0 {
					want := int64(len(buf))
					if remaining < want {
						want = remaining
					}
					n, rerr := f.Read(buf[:want])
					if n > 0 {
						_, _ = w.Write(buf[:n])
						remaining -= int64(n)
					}
					if rerr != nil || n == 0 {
						break
					}
				}
				_, _ = w.Write([]byte("\r\n"))
			}
			fmt.Fprintf(w, "--%s--", boundary)
		}
	}
	return http.StatusPartialContent
}

func filenameOrPath(filename, fsPath string) string {
	if filename != "" {
		return filename
	}
	return fsPath
}

func shouldUseRange(ifRange string, h http.Header) bool {
	if strings.HasPrefix(ifRange, "W/") {
		return false
	}
	return ifRange == h.Get("Last-Modified") || ifRange == h.Get("ETag")
}

// ---------------------------------------------------------------------------
// 进程内中继 + _observe_traffic
// ---------------------------------------------------------------------------

// relayCaptureWriter 拦截状态码做 egress 判定：起播 Range 且额度
// 用尽时状态 200/206 的响应整段吞掉，serve 返回后由调用方改写
// 403（对齐 _observe_traffic 在 body 迭代前替换响应）。
type relayCaptureWriter struct {
	inner       http.ResponseWriter
	header      http.Header
	status      int
	wroteHeader bool
	swallow     bool
	blocked     bool // 起播+用尽（不看状态，WriteHeader 时判定）
	bytes       int64
}

func newRelayCaptureWriter(w http.ResponseWriter, blocked bool) *relayCaptureWriter {
	return &relayCaptureWriter{inner: w, header: http.Header{}, blocked: blocked}
}

func (c *relayCaptureWriter) Header() http.Header { return c.header }

func (c *relayCaptureWriter) WriteHeader(status int) {
	if c.wroteHeader {
		return
	}
	c.wroteHeader = true
	c.status = status
	if c.blocked && (status == 200 || status == 206) {
		c.swallow = true
		return
	}
	dst := c.inner.Header()
	for k, vs := range c.header {
		dst[k] = append([]string(nil), vs...)
	}
	c.inner.WriteHeader(status)
}

func (c *relayCaptureWriter) Write(p []byte) (int, error) {
	if !c.wroteHeader {
		c.WriteHeader(http.StatusOK)
	}
	if c.swallow {
		return len(p), nil
	}
	n, err := c.inner.Write(p)
	c.bytes += int64(n)
	return n, err
}

func (c *relayCaptureWriter) Flush() {
	if f, ok := c.inner.(http.Flusher); ok {
		f.Flush()
	}
}

// s7RelayOutcome 是一次进程内中继出流的收口信息。
type s7RelayOutcome struct {
	Status    int   // 客户端最终状态码
	Bytes     int64 // relay 腿计量字节
	FinalURL  string
	Blocked   bool // 被 egress 替换为 403
	QuotaPage bool // 上游额度页（*relay.QuotaPageError）
}

// serveMountRelayProc 对齐 serve_mount_relay_async 的进程内形态。
func (s *Server) serveMountRelayProc(ctx context.Context, w http.ResponseWriter,
	r *http.Request, tc *s7TrafficCtx, upstreamURL string,
	headers map[string]string, mediaType, hotIdentity string,
	driveLeg *relay.DriveLeg, onPickcodeDead func(string),
	resolveMS ...int64) (s7RelayOutcome, error) {
	blocked := tc != nil && tc.UserID != nil && isStartRange(tc.Range) &&
		s.userTrafficExhausted(ctx, *tc.UserID)
	hdr := http.Header{}
	for k, v := range headers {
		hdr.Set(k, v)
	}
	out := s7RelayOutcome{}
	cw := newRelayCaptureWriter(w, blocked)
	var resolveVal int64
	if len(resolveMS) > 0 {
		resolveVal = resolveMS[0]
	}
	err := s.s7.relayInst.ServeMount(ctx, cw, r, relay.MountArgs{
		ResolveMS:      resolveVal,
		UpstreamURL:    upstreamURL,
		Headers:        hdr,
		MediaType:      mediaType,
		HotIdentity:    hotIdentity,
		Drive:          driveLeg,
		OnPickcodeDead: onPickcodeDead,
		OnFinalURL:     func(u string) { out.FinalURL = u },
		Remux:          isWebRemuxStreamRequest(r),
	})
	return s.finishRelayOutcome(ctx, w, tc, cw, out, err), err
}

// serveDriveRelayProc 对齐 serve_drive_relay_async 的进程内形态。
func (s *Server) serveDriveRelayProc(ctx context.Context, w http.ResponseWriter,
	r *http.Request, tc *s7TrafficCtx, driveID, fileID, mediaType string,
	accessToken string, rotateOnQuota bool, maxAttempts int) (s7RelayOutcome, error) {
	blocked := tc != nil && tc.UserID != nil && isStartRange(tc.Range) &&
		s.userTrafficExhausted(ctx, *tc.UserID)
	out := s7RelayOutcome{}
	cw := newRelayCaptureWriter(w, blocked)
	err := s.s7.relayInst.ServeDrive(ctx, cw, r, relay.DriveArgs{
		DriveID:       driveID,
		FileID:        fileID,
		MediaType:     mediaType,
		AccessToken:   accessToken,
		RotateOnQuota: rotateOnQuota,
		MaxAttempts:   maxAttempts,
		OnFinalURL:    func(u string) { out.FinalURL = u },
		Remux:         isWebRemuxStreamRequest(r),
	})
	res := s.finishRelayOutcome(ctx, w, tc, cw, out, err)
	if err != nil {
		return res, err
	}
	return res, nil
}

// finishRelayOutcome 收口：RelayError → s7HTTPError 语义由调用方
// 处置（此处只在未出字节时回错状态）；egress 吞流改写 403；
// 正常出流记 relay 字节计量。
func (s *Server) finishRelayOutcome(ctx context.Context, w http.ResponseWriter,
	tc *s7TrafficCtx, cw *relayCaptureWriter, out s7RelayOutcome, err error) s7RelayOutcome {
	if err != nil {
		var quotaErr *relay.QuotaPageError
		if isQuotaPageErr(err, &quotaErr) {
			out.QuotaPage = true
		}
		out.Status = cw.status
		return out
	}
	if cw.swallow {
		writeDetail(w, http.StatusForbidden, trafficExhaustedMessage)
		out.Status = http.StatusForbidden
		out.Blocked = true
		return out
	}
	out.Status = cw.status
	if out.Status == 0 {
		out.Status = http.StatusOK
	}
	out.Bytes = cw.bytes
	if tc != nil && tc.UserID != nil && cw.bytes > 0 {
		s.trafficNoteBytes(*tc.UserID, tc.EntryHost, cw.bytes, "relay")
	}
	return out
}

func isQuotaPageErr(err error, target **relay.QuotaPageError) bool {
	return errors.As(err, target)
}

// relayErrToS7 把 relay.RelayError 映射为 s7HTTPError（未出字节时）。
func relayErrToS7(err error) *s7HTTPError {
	var re *relay.RelayError
	if errors.As(err, &re) {
		he := &s7HTTPError{Status: re.Status, Detail: re.Detail}
		if re.RetryAfter != "" {
			he.Headers = map[string]string{"Retry-After": re.RetryAfter}
		}
		return he
	}
	return &s7HTTPError{Status: http.StatusInternalServerError,
		Detail: "Internal Server Error"}
}

// noteDirectPlay302 对齐 _observe_traffic 的 302 分支：
// playback_risk.bump("redirect_302") + note_direct_play（只记次）。
// playback_risk 计数器本体未随各片移植（进程内计数 + Redis 批量
// 刷的风控信号），此处只落 traffic 记次，计数器缺失登记 §18。
func (s *Server) noteDirectPlay302(tc *s7TrafficCtx) {
	if tc == nil || tc.UserID == nil {
		return
	}
	s.trafficNoteDirectPlay(*tc.UserID)
}

// directRedirect 对齐 RedirectResponse(302) + DIRECT_REDIRECT_HEADERS。
// 注意：video_stream 的所有 302 出口一律经 vsCtx.redirect302 调用（先过
// 302 风控限流再下发，见 s7_stream_ratelimit.go），不要绕过它直接调。
func directRedirect(w http.ResponseWriter, url string) {
	h := w.Header()
	h.Set("Location", url)
	h.Set("Cache-Control", "no-cache, no-store")
	h.Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusFound)
}
