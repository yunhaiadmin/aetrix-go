package enrich

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/episodestill"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/webpbackfill"
)

// 本文件对应 image_store 中 enrich 链用到的部分：内容寻址路径、
// localize（落盘/只认已落盘）、prewarm（IO 阶段下载）、blurhash。
// 编码与落盘一致性口径与已迁图片线一致（WebP 转换共用
// webpbackfill 的同一套实现）。

var imageExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".gif": true,
}

// ImageDir 对应 image_dir()：EMBY_IMAGE_DIR > EMBY_CACHE_DIR/images。
func ImageDir() string {
	if root := strings.TrimSpace(os.Getenv("EMBY_IMAGE_DIR")); root != "" {
		return root
	}
	base := os.Getenv("EMBY_CACHE_DIR")
	if base == "" {
		base = "/tmp/aetrix_cache"
	}
	return filepath.Join(base, "images")
}

func urlDigestExt(url string) (string, string) {
	sum := sha1.Sum([]byte(url))
	digest := hex.EncodeToString(sum[:])[:24]
	ext := strings.ToLower(filepath.Ext(strings.SplitN(url, "?", 2)[0]))
	if !imageExts[ext] {
		ext = ".jpg"
	}
	return digest, ext
}

// LocalPath 对应 local_path：<dir>/<digest 前 2 位>/<digest><ext>。
func LocalPath(url string) string {
	digest, ext := urlDigestExt(url)
	return filepath.Join(ImageDir(), digest[:2], digest+ext)
}

// LegacyLocalPath 对应 legacy_local_path（分片前平铺，只读识别）。
func LegacyLocalPath(url string) string {
	digest, ext := urlDigestExt(url)
	return filepath.Join(ImageDir(), digest+ext)
}

func webpSibling(path string) string {
	ext := filepath.Ext(path)
	return path[:len(path)-len(ext)] + ".webp"
}

// ExistingLocalPath 对应 existing_local_path：分片 → webp 孪生 →
// 平铺存量 → 平铺 webp，四处任一存在且非空即命中。
func ExistingLocalPath(url string) string {
	for _, cand := range []string{
		LocalPath(url), webpSibling(LocalPath(url)),
		LegacyLocalPath(url), webpSibling(LegacyLocalPath(url)),
	} {
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Size() > 0 {
			return cand
		}
	}
	return ""
}

// LocalizeEnabled 对应 enabled()：EMBY_LOCALIZE_IMAGES（默认关）。
func LocalizeEnabled() bool { return envx.FlagZeroOnly(os.Getenv("EMBY_LOCALIZE_IMAGES"), false) }

// PrewarmEnabled 对应 prewarm_enabled()：EMBY_IMAGE_PREWARM（默认关）。
func PrewarmEnabled() bool { return envx.FlagZeroOnly(os.Getenv("EMBY_IMAGE_PREWARM"), false) }

// BackfillEnabled 对应巡检侧开关：image_store.enabled() &&
// EMBY_IMAGE_BACKFILL（默认开）。
func BackfillEnabled() bool {
	return LocalizeEnabled() && envx.FlagZeroOnly(os.Getenv("EMBY_IMAGE_BACKFILL"), true)
}

func webpEnabled() bool { return envx.FlagZeroOnly(os.Getenv("EMBY_IMAGE_WEBP"), true) }

func webpQuality() int {
	q := envx.IntPlain(os.Getenv("EMBY_IMAGE_WEBP_QUALITY"), 85)
	if q < 1 {
		q = 1
	}
	if q > 100 {
		q = 100
	}
	return q
}

func downloadAttempts() int {
	n := envx.IntPlain(os.Getenv("EMBY_IMAGE_RETRIES"), 3)
	if n < 1 {
		n = 1
	}
	return n
}

var (
	dlSemaphore = make(chan struct{}, downloadConcurrency())
	urlLocksMu  sync.Mutex
	urlLocks    = map[string]*sync.Mutex{}
)

func downloadConcurrency() int {
	n := envx.IntPlain(os.Getenv("EMBY_IMAGE_DOWNLOAD_CONCURRENCY"), 8)
	if n < 1 {
		n = 1
	}
	return n
}

func lockFor(path string) *sync.Mutex {
	urlLocksMu.Lock()
	defer urlLocksMu.Unlock()
	m, ok := urlLocks[path]
	if !ok {
		m = &sync.Mutex{}
		urlLocks[path] = m
	}
	return m
}

func unlockForget(path string, m *sync.Mutex) {
	urlLocksMu.Lock()
	defer urlLocksMu.Unlock()
	if urlLocks[path] == m {
		delete(urlLocks, path)
	}
}

var httpClient = &http.Client{
	Timeout: 15 * time.Second,
	// 重定向手动逐跳跟随（每跳复验出站守卫），禁默认跟随。
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// imageGuardDisabled 仅供对拍夹具构建（-tags parityfixture）关闭
// 出站守卫，让回环假图床可达；生产构建恒 false。
var imageGuardDisabled = false

var errOutboundBlocked = fmt.Errorf("outbound blocked")

// isPublicIP 对齐 outbound_http.is_public_ip：拒绝回环/私网/保留/
// 链路本地/多播/未指定；IPv4 映射 IPv6 先还原。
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
	if ip4 := ip.To4(); ip4 != nil && ip4[0] >= 240 {
		return false // 240.0.0.0/4 保留段（is_reserved）
	}
	return true
}

// verifyOutboundURL 对齐 outbound_http.verify_outbound_url：协议、
// userinfo、主机与解析 IP 全过才放行（任一解析结果非公网即拦截）。
func verifyOutboundURL(ctx context.Context, rawurl string) error {
	if imageGuardDisabled {
		return nil
	}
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
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return errOutboundBlocked
	}
	for _, ip := range ips {
		if !isPublicIP(ip) {
			return errOutboundBlocked
		}
	}
	return nil
}

const maxImageRedirects = 5 // _MAX_IMAGE_REDIRECTS

// fetchGuarded 单次取图：逐跳守卫校验 + 手动重定向（对齐
// image_store._fetch_once 的守卫口径）；确定性失败不重试由调用方
// 的 attempts 决定。返回 nil 表示失败。
func fetchGuarded(ctx context.Context, start string) []byte {
	current := start
	for hop := 0; hop <= maxImageRedirects; hop++ {
		if err := verifyOutboundURL(ctx, current); err != nil {
			return nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return nil
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := resp.Header.Get("Location")
			resp.Body.Close()
			if loc == "" || hop == maxImageRedirects {
				return nil
			}
			next, err := url.Parse(loc)
			if err != nil {
				return nil
			}
			base, err := url.Parse(current)
			if err != nil {
				return nil
			}
			current = base.ResolveReference(next).String()
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		resp.Body.Close()
		if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && len(body) > 0 {
			return body
		}
		return nil
	}
	return nil
}

// download 对应 _download：带 attempts 次尝试与指数退避地下载字节。
func download(ctx context.Context, url string, attempts int) []byte {
	if attempts <= 0 {
		attempts = downloadAttempts()
	}
	for i := 0; i < attempts; i++ {
		if i > 0 {
			delay := time.Duration(1<<uint(i-1)) * 500 * time.Millisecond
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(delay):
			}
		}
		if body := fetchGuarded(ctx, url); body != nil {
			return body
		}
	}
	return nil
}

// Localize 对应 localize：把远程图落成本地文件，返回本地路径；
// 失败或未开启返回 ""。allowDownload=false 时只认已落盘文件
// （写事务里必须用这一档）。同一 URL 并发只下载一次；下载名额
// 非阻塞抢不到即放弃（退回远程地址）。
func Localize(ctx context.Context, url string, allowDownload bool, attempts int) string {
	if url == "" || !strings.HasPrefix(url, "http") || !LocalizeEnabled() {
		return ""
	}
	if existing := ExistingLocalPath(url); existing != "" {
		return existing
	}
	if !allowDownload {
		return ""
	}
	path := LocalPath(url)
	mu := lockFor(path)
	mu.Lock()
	defer func() {
		mu.Unlock()
		unlockForget(path, mu)
	}()
	if existing := ExistingLocalPath(url); existing != "" {
		return existing
	}
	select {
	case dlSemaphore <- struct{}{}:
		defer func() { <-dlSemaphore }()
	default:
		return "" // throttled：抢不到名额直接退回远程地址
	}
	content := download(ctx, url, attempts)
	if content == nil {
		return ""
	}
	data, target := content, path
	if webpEnabled() {
		if converted := webpbackfill.ToWebPBytes(content, webpQuality()); converted != nil {
			data, target = converted, webpSibling(path)
		}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return ""
	}
	tmp := target + ".part" + strconv.Itoa(os.Getpid())
	fh, err := os.Create(tmp)
	if err != nil {
		return ""
	}
	if _, err := fh.Write(data); err != nil {
		fh.Close()
		os.Remove(tmp)
		return ""
	}
	if err := fh.Sync(); err != nil {
		fh.Close()
		os.Remove(tmp)
		return ""
	}
	fh.Close()
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return ""
	}
	return target
}

// Prewarm 对应 prewarm：IO 阶段把一批图先落盘，返回成功张数。
// 单批内并行下载（上限 4），全局下载信号量总量不变。
// 注意：prewarm 本体不查 prewarm_enabled（与 Python image_store.prewarm
// 同口径）——开关在抓取侧调用点（prewarm_images 自带门）；janitor
// 图片补下载巡检直调本函数、不受该开关影响。
func Prewarm(ctx context.Context, urls []string) int {
	seen := map[string]bool{}
	var uniq []string
	for _, u := range urls {
		if u != "" && !seen[u] {
			seen[u] = true
			uniq = append(uniq, u)
		}
	}
	if len(uniq) == 0 {
		return 0
	}
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for _, u := range uniq {
		wg.Add(1)
		u := u
		safego.Go(nil, "enrich-prewarm", func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if Localize(ctx, u, true, downloadAttempts()) != "" {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return ok
}

// SetImage 对应 tmdb._set_image：远程地址始终保留（唯一事实来源），
// 本地已预热时同时落本地路径。只在写事务语境调用（不发 HTTP）。
func SetImage(ctx context.Context, it *Item, kind, url string) {
	if kind == "Backdrop" {
		it.Set("backdrop_image_url", url)
	} else {
		it.Set("primary_image_url", url)
	}
	local := Localize(ctx, url, false, 1)
	if local == "" {
		return
	}
	if kind == "Backdrop" {
		it.Set("backdrop_path", local)
	} else {
		it.Set("poster_path", local)
	}
}

// BlurHashForFile 对应 blurhash 计算（与 episodestill 共用同一实现）。
func BlurHashForFile(path string) *string {
	return episodestill.EncodeBlurHashFile(path)
}
