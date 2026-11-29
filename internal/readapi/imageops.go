package readapi

import (
	"bytes"
	"container/list"
	"context"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/HugoSmits86/nativewebp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// 本文件对齐 image_store.py 的尺寸/变体口径、backend/ratelimit 的
// 滑动窗口与 client_ip 口径、outbound_http.verify_outbound_url 与
// media_routes._proxy_remote_image。

// ---- 滑动窗口限流（ratelimit.SlidingWindowLimiter） ----

type ipLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

func newIPLimiter() *ipLimiter {
	return &ipLimiter{hits: map[string][]time.Time{}}
}

// check 对齐 SlidingWindowLimiter.check：窗口内未满则记一次并放行。
func (l *ipLimiter) check(key string, maxEvents int, window time.Duration) bool {
	now := time.Now()
	cutoff := now.Add(-window)
	l.mu.Lock()
	defer l.mu.Unlock()
	kept := l.hits[key][:0]
	for _, t := range l.hits[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= maxEvents {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, now)
	return true
}

// clientIP 对齐 ratelimit.get_client_ip：直连对端是自有代理层
// （回环/RFC1918/链路本地）或 TRUSTED_PROXIES 名单内时采信转发头
// （XFF 首个合法 IP → X-Real-IP 合法值 → 直连 IP）；否则用直连 IP。
func (s *Server) clientIP(r *http.Request) string {
	direct := r.RemoteAddr
	if host, _, err := net.SplitHostPort(direct); err == nil {
		direct = host
	}
	if s.isTrustedPeer(direct) {
		for _, part := range strings.Split(r.Header.Get("X-Forwarded-For"), ",") {
			ip := strings.TrimSpace(part)
			if net.ParseIP(ip) != nil {
				return ip
			}
		}
		if ip := strings.TrimSpace(r.Header.Get("X-Real-IP")); net.ParseIP(ip) != nil {
			return ip
		}
	}
	return direct
}

func (s *Server) isTrustedPeer(ip string) bool {
	parsed := net.ParseIP(ip)
	if parsed != nil && (parsed.IsLoopback() || parsed.IsPrivate() ||
		parsed.IsLinkLocalUnicast() || parsed.IsLinkLocalMulticast()) {
		return true
	}
	for _, entry := range strings.Split(s.cfg.Get("TRUSTED_PROXIES", ""), ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if entry == ip {
			return true
		}
		if _, network, err := net.ParseCIDR(entry); err == nil && parsed != nil && network.Contains(parsed) {
			return true
		}
	}
	return false
}

// ---- 缩略图内存 LRU（image_store._ThumbMemCache） ----

type memLRU struct {
	mu       sync.Mutex
	capBytes int64
	bytes    int64
	ll       *list.List
	index    map[string]*list.Element
}

type memEntry struct {
	key  string
	data []byte
}

func newMemLRU(capBytes int64) *memLRU {
	return &memLRU{capBytes: capBytes, ll: list.New(), index: map[string]*list.Element{}}
}

func (c *memLRU) get(key string) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.index[key]; ok {
		c.ll.MoveToFront(el)
		return el.Value.(memEntry).data
	}
	return nil
}

func (c *memLRU) put(key string, data []byte) {
	const entryMax = 2 * 1024 * 1024
	if key == "" || len(data) == 0 || len(data) > entryMax || c.capBytes <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.index[key]; ok {
		old := el.Value.(memEntry)
		c.bytes += int64(len(data) - len(old.data))
		el.Value = memEntry{key, data}
		c.ll.MoveToFront(el)
	} else {
		el := c.ll.PushFront(memEntry{key, data})
		c.index[key] = el
		c.bytes += int64(len(data))
	}
	for c.ll.Len() > 0 && c.bytes > c.capBytes {
		back := c.ll.Back()
		e := back.Value.(memEntry)
		delete(c.index, e.key)
		c.bytes -= int64(len(e.data))
		c.ll.Remove(back)
	}
}

// ---- 尺寸口径（image_store._clamp_dim / pick_dim / 档位吸附） ----

func (s *Server) thumbMaxDim() int {
	return envInt(s.cfg, "EMBY_THUMB_MAX_DIM", 4096, 64, 1<<30)
}

// clampDim 对齐 _clamp_dim（字符串入参走 Python int() 口径）。
func (s *Server) clampDim(raw string) *int {
	if raw == "" {
		return nil
	}
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v <= 0 {
		return nil
	}
	if max := s.thumbMaxDim(); v > max {
		v = max
	}
	return &v
}

// pickDim 对齐 pick_dim：取首个合法值。
func (s *Server) pickDim(values ...string) *int {
	for _, v := range values {
		if d := s.clampDim(v); d != nil {
			return d
		}
	}
	return nil
}

// thumbWidths 对齐 thumb_widths。
func (s *Server) thumbWidths() []int {
	raw := strings.TrimSpace(s.cfg.Get("EMBY_THUMB_WIDTHS", ""))
	if raw == "" {
		raw = "160,320,600,640,1280"
	}
	var out []int
	seen := map[int]bool{}
	for _, part := range strings.Split(raw, ",") {
		w, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		if w >= 1 && w <= s.thumbMaxDim() && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	if len(out) == 0 {
		return []int{320}
	}
	return out
}

// snapWidth 对齐 _snap_to_configured_width。
func (s *Server) snapWidth(v *int) *int {
	if v == nil {
		return nil
	}
	widths := s.thumbWidths()
	var larger *int
	maxW := widths[0]
	for _, w := range widths {
		if w == *v {
			return &w
		}
		if w > maxW {
			maxW = w
		}
		if w >= *v && (larger == nil || w < *larger) {
			larger = &w
		}
	}
	if larger != nil {
		return larger
	}
	return &maxW
}

// wantsWebp 对齐 image_store.wants_webp。
func wantsWebp(formatParam, accept string) bool {
	if formatParam != "" {
		return strings.ToLower(strings.TrimSpace(formatParam)) == "webp"
	}
	if accept == "" {
		return false
	}
	for _, part := range strings.Split(accept, ",") {
		media := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		if strings.ToLower(media) == "image/webp" {
			return true
		}
	}
	return false
}

// ---- 变体路径（image_store.thumb_variant_path / _thumb_digest） ----

func (s *Server) thumbVariantPath(path string, w, h *int, format string) string {
	base := filepath.Base(path)
	digest := strings.TrimSuffix(base, filepath.Ext(base))
	if !s.isCachedPath(path) {
		sig := path
		if st, err := os.Stat(path); err == nil {
			abs, _ := filepath.Abs(path)
			sig = fmt.Sprintf("%s|%d|%d", abs, st.ModTime().Unix(), st.Size())
		} else if abs, err := filepath.Abs(path); err == nil {
			sig = abs
		}
		digest = sha1hex(sig)
	}
	tag := ""
	if w != nil {
		tag += "_w" + strconv.Itoa(*w)
	}
	if h != nil {
		tag += "_h" + strconv.Itoa(*h)
	}
	ext := ".jpg"
	if format == "webp" {
		ext = ".webp"
	}
	return filepath.Join(s.imageDir(), digest+tag+ext)
}

var thumbNameRe = regexp.MustCompile(`^[0-9a-f]{8,}(_[wh][0-9]+)+$`)

// thumbDigest 对齐 _thumb_digest。
func thumbDigest(name string) (string, bool) {
	idx := strings.Index(name, ".")
	if idx < 0 {
		return "", false
	}
	base := name[:idx]
	if !thumbNameRe.MatchString(base) {
		return "", false
	}
	return strings.SplitN(base, "_", 2)[0], true
}

// isThumbVariant 对齐 is_thumb_variant。
func isThumbVariant(path string) bool {
	_, ok := thumbDigest(filepath.Base(path))
	return ok
}

// ---- 变体生成（image_store.resized_variant） ----

var thumbSem chan struct{}
var thumbSemOnce sync.Once
var thumbLocks sync.Map // target path -> *sync.Mutex

func (s *Server) thumbSemaphore() chan struct{} {
	thumbSemOnce.Do(func() {
		n := envInt(s.cfg, "EMBY_THUMB_CONCURRENCY", 4, 1, 1<<30)
		thumbSem = make(chan struct{}, n)
	})
	return thumbSem
}

// resizedVariant 对齐 resized_variant：不需要/失败回空串。
func (s *Server) resizedVariant(path string, maxW, maxH *int, format string) string {
	if format != "webp" {
		format = "jpg"
	}
	var width *int
	if maxW != nil {
		width = s.snapWidth(maxW)
	}
	var height *int
	if maxH != nil {
		if v := *maxH; v > 0 {
			height = &v
		}
	}
	if width == nil && height == nil {
		return ""
	}
	if path == "" {
		return ""
	}
	if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
		return ""
	}
	target := s.thumbVariantPath(path, width, height, format)
	if st, err := os.Stat(target); err == nil && st.Size() > 0 {
		return target
	}
	lockAny, _ := thumbLocks.LoadOrStore(target, &sync.Mutex{})
	lock := lockAny.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	if st, err := os.Stat(target); err == nil && st.Size() > 0 {
		return target
	}
	sem := s.thumbSemaphore()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	default:
		return ""
	}
	if err := s.generateThumb(path, target, width, height, format); err != nil {
		if format == "webp" {
			jpgTarget := s.thumbVariantPath(path, width, height, "jpg")
			if st, err := os.Stat(jpgTarget); err == nil && st.Size() > 0 {
				return jpgTarget
			}
			if err := s.generateThumb(path, jpgTarget, width, height, "jpg"); err == nil {
				return jpgTarget
			}
		}
		return ""
	}
	return target
}

// generateThumb 解码 → 等比缩到 box 内 → 编码落盘（临时文件 + rename）。
func (s *Server) generateThumb(path, target string, width, height *int, format string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	cfg, _, err := image.DecodeConfig(f)
	f.Close()
	if err != nil {
		return err
	}
	maxPixels := int64(envInt(s.cfg, "EMBY_THUMB_MAX_MEGAPIXELS", 25, 1, 1<<30)) * 1000000
	if int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return fmt.Errorf("image too large")
	}
	boxW, boxH := 10000000, 10000000
	if width != nil {
		boxW = *width
	}
	if height != nil {
		boxH = *height
	}
	if cfg.Width <= boxW && cfg.Height <= boxH {
		return fmt.Errorf("already small enough")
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
	if format == "webp" {
		if err := nativewebp.Encode(&buf, scaled, nil); err != nil {
			return err
		}
	} else {
		if err := jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: 82}); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

// scaleToFit 等比缩小到 box 内（只缩不放）。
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
	nw := int(float64(ow) * scale)
	nh := int(float64(oh) * scale)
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

// shrinkImageBytes 对齐 image_store.shrink_image_bytes。
func (s *Server) shrinkImageBytes(data []byte, maxWidth *int, format string) ([]byte, bool) {
	if maxWidth == nil || len(data) == 0 {
		return nil, false
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= *maxWidth {
		return nil, false
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}
	scaled := scaleToFit(img, *maxWidth, 10000000)
	var buf bytes.Buffer
	if format == "webp" {
		if err := nativewebp.Encode(&buf, scaled, nil); err != nil {
			return nil, false
		}
	} else {
		if err := jpeg.Encode(&buf, scaled, &jpeg.Options{Quality: 82}); err != nil {
			return nil, false
		}
	}
	return buf.Bytes(), true
}

// ---- 出站校验（outbound_http.verify_outbound_url） ----

var errOutboundBlocked = fmt.Errorf("outbound blocked")

func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	// Python ipaddress 的 is_reserved：IPv4 240.0.0.0/4 等保留段。
	if ip4 := ip.To4(); ip4 != nil {
		if ip4[0] >= 240 {
			return false
		}
	}
	return true
}

// verifyOutboundURL 对齐 verify_outbound_url：不合法回 errOutboundBlocked。
func verifyOutboundURL(rawurl string) error {
	parts, err := url.Parse(rawurl)
	if err != nil {
		return errOutboundBlocked
	}
	scheme := strings.ToLower(parts.Scheme)
	if scheme != "http" && scheme != "https" {
		return errOutboundBlocked
	}
	if parts.User != nil {
		return errOutboundBlocked
	}
	host := strings.TrimSpace(parts.Hostname())
	if host == "" {
		return errOutboundBlocked
	}
	if ip := net.ParseIP(host); ip != nil {
		if !isPublicIP(ip) {
			return errOutboundBlocked
		}
		return nil
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(context.Background(), host)
	if err != nil || len(addrs) == 0 {
		return errOutboundBlocked
	}
	for _, a := range addrs {
		if !isPublicIP(a.IP) {
			return errOutboundBlocked
		}
	}
	return nil
}

// proxyRemoteImage 对齐 _proxy_remote_image：逐跳校验、手动跟随
// ≤5 跳、10 秒超时。返回最终响应（状态码由调用方 raise_for_status）。
func (s *Server) proxyRemoteImage(src string) (body []byte, contentType string, status int, err error) {
	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	current := src
	for hop := 0; hop <= 5; hop++ {
		if verr := verifyOutboundURL(current); verr != nil {
			return nil, "", 0, verr
		}
		req, rerr := http.NewRequest(http.MethodGet, current, nil)
		if rerr != nil {
			return nil, "", 0, rerr
		}
		resp, gerr := client.Do(req)
		if gerr != nil {
			return nil, "", 0, gerr
		}
		location := resp.Header.Get("Location")
		isRedirect := location != "" &&
			(resp.StatusCode == 301 || resp.StatusCode == 302 || resp.StatusCode == 303 ||
				resp.StatusCode == 307 || resp.StatusCode == 308)
		if isRedirect {
			resp.Body.Close()
			if hop >= 5 {
				return nil, "", 0, fmt.Errorf("too many redirects")
			}
			next, perr := url.Parse(current)
			if perr != nil {
				return nil, "", 0, perr
			}
			ref, perr := url.Parse(location)
			if perr != nil {
				return nil, "", 0, perr
			}
			current = next.ResolveReference(ref).String()
			continue
		}
		defer resp.Body.Close()
		data, rerr := io.ReadAll(resp.Body)
		if rerr != nil {
			return nil, "", 0, rerr
		}
		ct := resp.Header.Get("Content-Type")
		if ct == "" {
			ct = "image/jpeg"
		}
		return data, ct, resp.StatusCode, nil
	}
	return nil, "", 0, fmt.Errorf("too many redirects")
}
