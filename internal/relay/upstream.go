package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// 本文件是 streaming.py 上游连接层的移植：URL 安全校验（重定向目标
// reject_private 口径）、DNS pinning、连接池、手动重定向跟随与凭据
// 剥离、Drive 池熔断、Drive 最终 URL 缓存、Drive URL 构造。

// RelayError 是中继的对外错误形状：渲染为 {"detail": Detail} 的 JSON，
// 与 FastAPI HTTPException 的线形一致。
type RelayError struct {
	Status     int
	Detail     string
	RetryAfter string // 非空时带 Retry-After 头（池超时 503 用 "2"）
}

func (e *RelayError) Error() string { return fmt.Sprintf("relay error %d: %s", e.Status, e.Detail) }

// QuotaPageError 对齐 transfer_variant.QuotaPageError：上游 200 回的是
// 额度页而非文件字节。不是 HTTP 错误形状——由 Drive 腿调用方处置
// （换号重试或原样上抛），独立 relay 服务的 HTTP 层映射见 cmd/relay。
type QuotaPageError struct{}

func (*QuotaPageError) Error() string { return "上游响应为 Quota 额度页" }

// mountError 对齐 playback_security.MountError：serve 层映射 403、
// detail=str(exc)。
type mountError struct{ msg string }

func (e *mountError) Error() string { return e.msg }

// transportError 是传输层失败（建连/池等待/读写）：silent 跟随里被吞、
// 非 silent 由 serve 层按类型映射（池超时 503、其余 502 源站不可达），
// Drive 腿另有熔断计数与最终 URL 缓存失效的连带动作。
type transportError struct {
	poolTimeout bool
	err         error
}

func (e *transportError) Error() string { return e.err.Error() }

// ---------------------------------------------------------------------------
// URL 校验与 DNS pinning（playback_security.validate_url 的 reject_private
// 口径；只用于重定向目标——起始 URL 是配置侧来源、不在此校验）
// ---------------------------------------------------------------------------

var blockedCIDRs = []string{"0.0.0.0/8", "240.0.0.0/4"}

func isBlockedIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsPrivate() {
		return true
	}
	// Python ipaddress 的 is_reserved / is_private 覆盖而 Go 标准分类
	// 未覆盖的段（0.0.0.0/8、240.0.0.0/4），手工补齐；其余边缘网段
	// （如 192.0.0.0/29 等 IETF 特殊登记段）的分类差异记在规格未知项。
	for _, c := range blockedCIDRs {
		_, n, err := net.ParseCIDR(c)
		if err == nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

// pinTable 是 DNS pinning 快照表（TTL 300 秒、上限 4096 条）：校验时
// 解析到的 IP 集合按主机钉住，建连时直连 IP，堵 DNS rebinding 的
// TOCTOU 窗口。总开关 EMBY_DNS_PINNING（默认开）关时不存不查。
type pinTable struct {
	mu      sync.RWMutex
	m       map[string]pinEntry
	enabled bool
}

type pinEntry struct {
	ips []net.IP
	at  time.Time
}

func newPinTable(enabled bool) *pinTable {
	return &pinTable{m: make(map[string]pinEntry), enabled: enabled}
}

func normPinHost(host string) string { return strings.TrimRight(strings.ToLower(host), ".") }

func (p *pinTable) store(host string, ips []net.IP) {
	if len(ips) == 0 || !p.enabled {
		return
	}
	p.mu.Lock()
	if len(p.m) >= 4096 {
		p.m = make(map[string]pinEntry)
	}
	p.m[normPinHost(host)] = pinEntry{ips: ips, at: time.Now()}
	p.mu.Unlock()
}

func (p *pinTable) lookup(host string) []net.IP {
	if !p.enabled {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.m[normPinHost(host)]
	if !ok || time.Since(e.at) > pinCacheTTLSeconds*time.Second {
		return nil
	}
	return e.ips
}

// validateRedirectTarget 对齐 _next_redirect → validate_remote_url
// (reject_private=True)：
//   - 协议/凭据/主机缺失类问题 → mountError（403）
//   - 指向受保护地址 → mountError（403）
//   - URL 本身解析畸形 → 普通 error（serve 层 502 源站不可达）
//   - DNS 解析失败 fail-open、不 pin（生产事故教训）
//   - allowlist 命中主机 → 跳过私网检查（也不 pin）
func validateRedirectTarget(ctx context.Context, rawurl string, allowlist []string, pin *pinTable) error {
	u, err := url.Parse(rawurl)
	if err != nil {
		return err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return &mountError{msg: "播放地址必须是 http 或 https URL"}
	}
	if u.User != nil {
		return &mountError{msg: "播放地址禁止携带内嵌凭据"}
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return &mountError{msg: "播放地址禁止携带内嵌凭据"}
	}
	for _, allowed := range allowlist {
		if host == allowed {
			return nil
		}
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return &mountError{msg: "播放地址指向受保护的内部地址"}
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip) {
			return &mountError{msg: "播放地址指向受保护的内部地址"}
		}
		pin.store(host, []net.IP{ip})
		return nil
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil // 解析失败 fail-open、不 pin
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		if isBlockedIP(a.IP) {
			return &mountError{msg: "播放地址指向受保护的内部地址"}
		}
		ips = append(ips, a.IP)
	}
	pin.store(host, ips)
	return nil
}

// dialContext 是 pinning 感知的拨号：主机有未过期 pin 时直连钉住的 IP
// （TLS 的 ServerName 仍由 http.Transport 按 URL 主机名设置）；pin 住
// 的 IP 全连不上 → 报错不回退 DNS（pinning 的意义即在此；Python
// httpx-dns-pinning 传输层同口径，差异记规格未知项）。
func (p *pinTable) dialContext(dialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips := p.lookup(strings.ToLower(host))
		if len(ips) == 0 {
			return dialer.DialContext(ctx, network, addr)
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

// ---------------------------------------------------------------------------
// 连接池（httpx Limits/Timeout 的 Go 映射 + 池等待信号量）
// ---------------------------------------------------------------------------

// pool 是一个上游连接池：http.Client（不自动跟随重定向）+ 并发信号量。
// 信号量模拟 httpx 的连接数上限与 pool 超时：等待超过 poolTimeout →
// transportError{poolTimeout:true}（serve 层映射 503+Retry-After: 2）。
// 许可在响应体关闭时归还（与 httpx 连接占用期一致）。
type pool struct {
	client      *http.Client
	sem         chan struct{}
	poolTimeout time.Duration
	transport   *http.Transport
	oneShot     bool // 一次性冷客户端：响应体关后清闲置连接
}

func newPool(cfg Config, maxConns, keepalive int, poolTimeout time.Duration, pin *pinTable, oneShot bool) *pool {
	dialer := &net.Dialer{Timeout: cfg.ConnectTimeout}
	tr := &http.Transport{
		Proxy:                 nil, // 与 httpx 默认 trust_env=False 的生产口径一致：不吃环境代理
		DialContext:           pin.dialContext(dialer),
		MaxConnsPerHost:       maxConns,
		MaxIdleConnsPerHost:   keepalive,
		IdleConnTimeout:       cfg.KeepaliveExpiry,
		TLSHandshakeTimeout:   cfg.ConnectTimeout,
		ResponseHeaderTimeout: cfg.ReadTimeout,
		DisableKeepAlives:     keepalive <= 0,
		ForceAttemptHTTP2:     false, // httpx 默认 http2=False
	}
	return &pool{
		client: &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		sem:         make(chan struct{}, maxConns),
		poolTimeout: poolTimeout,
		transport:   tr,
		oneShot:     oneShot,
	}
}

type permitBody struct {
	io.ReadCloser
	release func()
	once    sync.Once
}

func (b *permitBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}

// do 发起一次请求（占用池许可到响应体关闭为止）。
func (p *pool) do(ctx context.Context, req *http.Request) (*http.Response, error) {
	timer := time.NewTimer(p.poolTimeout)
	select {
	case p.sem <- struct{}{}:
		timer.Stop()
	case <-timer.C:
		return nil, &transportError{poolTimeout: true, err: errors.New("connection pool timeout")}
	case <-ctx.Done():
		timer.Stop()
		return nil, &transportError{err: ctx.Err()}
	}
	release := func() {
		<-p.sem
		if p.oneShot {
			p.transport.CloseIdleConnections()
		}
	}
	resp, err := p.client.Do(req.WithContext(ctx))
	if err != nil {
		release()
		if isPoolWaitError(err) {
			return nil, &transportError{poolTimeout: true, err: err}
		}
		return nil, &transportError{err: err}
	}
	resp.Body = &permitBody{ReadCloser: resp.Body, release: release}
	return resp, nil
}

// isPoolWaitError 识别 Go 侧的连接等待超时：http.Transport 的
// MaxConnsPerHost 等待没有独立错误类型；请求 ctx 里带池等待期限时
// 超时表现为 ctx deadline。当前实现以信号量先行拦截，本函数只作
// 兜底（不命中任何已知签名时回 false）。
func isPoolWaitError(error) bool { return false }

// ---------------------------------------------------------------------------
// 重定向跟随（_follow_redirects / _redirect_headers 的移植）
// ---------------------------------------------------------------------------

var driveHosts = map[string]bool{
	"drive.google.com":             true,
	"drive.usercontent.google.com": true,
	"docs.google.com":              true,
	"www.googleapis.com":           true,
}

func hostOf(rawurl string) string {
	u, err := url.Parse(rawurl)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// driveRedirectHeaderAllowlist 是跨主机跳转到 Drive 域名白名单时
// 允许保留的请求头（白名单而非黑名单：Cookie/Proxy-Authorization/
// X-Custom 等其他头一律不带过去）。
//
// 审计 M-1：302 到 Drive/usercontent 时旧实现只保留 Authorization，
// 把客户端 Range 丢掉，Drive 侧只能回 200 整文件，拖动进度条 /
// 分段起播被迫整段下载。Range/If-Range 必须随跳转保留；
// User-Agent/Accept-Encoding 是普通传输头，一并放行。
var driveRedirectHeaderAllowlist = []string{
	"Authorization",
	"Range",
	"If-Range",
	"User-Agent",
	"Accept-Encoding",
}

// redirectHeaders 对齐 _redirect_headers：同主机全保留；跨主机剥
// authorization/cookie/proxy-authorization；目标在 Drive 域名白名单
// 时只保留白名单头（授权 + 传输/断点续传相关头）。
func redirectHeaders(h http.Header, current, target string) http.Header {
	if hostOf(current) == hostOf(target) {
		return h
	}
	out := http.Header{}
	if driveHosts[hostOf(target)] {
		for _, name := range driveRedirectHeaderAllowlist {
			if vs := h.Values(name); len(vs) > 0 {
				out[name] = append([]string(nil), vs...)
			}
		}
		return out
	}
	for k, vs := range h {
		switch strings.ToLower(k) {
		case "authorization", "cookie", "proxy-authorization":
			continue
		}
		out[k] = vs
	}
	return out
}

var redirectStatuses = map[int]bool{301: true, 302: true, 303: true, 307: true, 308: true}

// followRedirects 对齐 _follow_redirects：手动逐跳（range(MAX+1) 共
// 6 次 send），每跳先经 _next_redirect 校验（MountError → 非 silent
// 时 403、解析畸形 → 非 silent 时 502 源站不可达；silent 时两者都回
// (nil, current, hops)）再剥凭据；6 跳全是重定向 → 跳转超限
// （非 silent 时 502 源站重定向次数过多）。传输失败 silent 时吞掉、
// 非 silent 时以 transportError 上抛给 serve 层映射。
func (rl *Relay) followRedirects(ctx context.Context, p *pool, startURL string, headers http.Header, silent bool) (*http.Response, string, int, error) {
	current := startURL
	forward := headers
	hops := 0
	for attempt := 0; attempt <= maxRedirects; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current, nil)
		if err != nil {
			return nil, current, hops, &transportError{err: err}
		}
		req.Header = forward
		resp, err := p.do(ctx, req)
		if err != nil {
			if silent {
				return nil, current, hops, nil
			}
			return nil, current, hops, err
		}
		location := resp.Header.Get("Location")
		if !redirectStatuses[resp.StatusCode] || location == "" {
			return resp, current, hops, nil
		}
		base, berr := url.Parse(current)
		var target string
		var verr error
		if berr != nil {
			verr = berr
		} else if loc, lerr := url.Parse(location); lerr != nil {
			verr = lerr
		} else {
			target = base.ResolveReference(loc).String()
			verr = validateRedirectTarget(ctx, target, rl.cfg.MediaURLAllowlist, rl.pin)
		}
		_ = resp.Body.Close()
		if verr != nil {
			var me *mountError
			if errors.As(verr, &me) {
				if silent {
					return nil, current, hops, nil
				}
				return nil, current, hops, &RelayError{Status: 403, Detail: me.msg}
			}
			if silent {
				return nil, current, hops, nil
			}
			return nil, current, hops, &RelayError{Status: 502, Detail: "源站不可达"}
		}
		forward = redirectHeaders(forward, current, target)
		current = target
		hops++
	}
	if silent {
		return nil, current, hops, nil
	}
	return nil, current, hops, &RelayError{Status: 502, Detail: "源站重定向次数过多"}
}

// ---------------------------------------------------------------------------
// Drive 池熔断（_DRIVE_POOL_STATE 的移植）
// ---------------------------------------------------------------------------

type driveBreaker struct {
	mu        sync.Mutex
	failures  int
	openUntil time.Time
	threshold int
	cooldown  time.Duration
}

func newDriveBreaker(cfg Config) *driveBreaker {
	return &driveBreaker{threshold: cfg.BreakerThreshold, cooldown: cfg.BreakerCooldown}
}

func (b *driveBreaker) open() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return time.Now().Before(b.openUntil)
}

// noteReached 对齐 _drive_pool_note_reached：拿到任何终态响应即复位。
func (b *driveBreaker) noteReached() {
	b.mu.Lock()
	b.failures = 0
	b.openUntil = time.Time{}
	b.mu.Unlock()
}

// noteTransportFailure 对齐 _drive_pool_note_transport_failure。
func (b *driveBreaker) noteTransportFailure() {
	b.mu.Lock()
	b.failures++
	if b.failures >= b.threshold {
		b.openUntil = time.Now().Add(b.cooldown)
	}
	b.mu.Unlock()
}

func (b *driveBreaker) failureCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failures
}

// ---------------------------------------------------------------------------
// Drive 最终 URL 缓存（CacheManager playback 域的进程内实现）
// ---------------------------------------------------------------------------

// FinalURLCache 是最终 URL 缓存读口。Python 生产实现走 CacheManager
// （Redis 优先、内存回退，键 drive_final_url:{scope}、域 playback），
// 跨进程共享；Go 侧本步先落进程内实现，接口形状一致，部署半步接
// Redis 时只换实现（差异记在规格里）。
type FinalURLCache interface {
	Get(scope string) (string, bool)
	Put(scope, rawurl string)
	Delete(scope string)
}

// finalURLCacheMaxEntries 是进程内最终 URL 缓存的条目上限（审计 M-2）：
// 旧实现只写不删过期键，按 scope 无限增长。满时先清过期键，仍满则
// 淘汰最早过期的条目。
const finalURLCacheMaxEntries = 10000

type memoryFinalURLCache struct {
	mu  sync.Mutex
	ttl time.Duration
	m   map[string]finalURLEntry
	// max 缺省 finalURLCacheMaxEntries；留字段供单测压小上限。
	max int
}

type finalURLEntry struct {
	url string
	exp time.Time
}

func newMemoryFinalURLCache(ttl time.Duration) *memoryFinalURLCache {
	return &memoryFinalURLCache{ttl: ttl, m: make(map[string]finalURLEntry), max: finalURLCacheMaxEntries}
}

func (c *memoryFinalURLCache) Get(scope string) (string, bool) {
	if scope == "" || c.ttl <= 0 {
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[scope]
	if !ok {
		return "", false
	}
	if time.Now().After(e.exp) {
		delete(c.m, scope)
		return "", false
	}
	if !strings.HasPrefix(e.url, "http://") && !strings.HasPrefix(e.url, "https://") {
		return "", false
	}
	return e.url, true
}

// evictLocked 清理过期条目；仍达上限则淘汰最早过期的条目。调用方持锁。
func (c *memoryFinalURLCache) evictLocked(now time.Time) {
	max := c.max
	if max <= 0 {
		max = finalURLCacheMaxEntries
	}
	if len(c.m) < max {
		return
	}
	for k, e := range c.m {
		if now.After(e.exp) {
			delete(c.m, k)
		}
	}
	for len(c.m) >= max {
		var oldestKey string
		var oldestExp time.Time
		first := true
		for k, e := range c.m {
			if first || e.exp.Before(oldestExp) {
				oldestKey, oldestExp, first = k, e.exp, false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(c.m, oldestKey)
	}
}

func (c *memoryFinalURLCache) Put(scope, rawurl string) {
	if scope == "" || rawurl == "" || c.ttl <= 0 {
		return
	}
	now := time.Now()
	c.mu.Lock()
	if _, exists := c.m[scope]; !exists {
		c.evictLocked(now)
	}
	c.m[scope] = finalURLEntry{url: rawurl, exp: now.Add(c.ttl)}
	c.mu.Unlock()
}

func (c *memoryFinalURLCache) Delete(scope string) {
	if scope == "" {
		return
	}
	c.mu.Lock()
	delete(c.m, scope)
	c.mu.Unlock()
}

// ---------------------------------------------------------------------------
// Drive URL 构造（drive_auth 的两个纯函数）
// ---------------------------------------------------------------------------

// DriveUsercontentDownloadURL 对齐 drive_usercontent_download_url
// （confirm=t 是契约，不许删）。
func (c Config) DriveUsercontentDownloadURL(fileID string) string {
	return c.DriveUsercontentBase + "/download?id=" + fileID + "&export=download&confirm=t"
}

// DriveAPIMediaURL 对齐 drive_api_media_url：usercontent /download 与
// drive.google.com /uc 两种入口转 Drive API media 地址，其余原样。
func (c Config) DriveAPIMediaURL(rawurl string) string {
	u, err := url.Parse(rawurl)
	if err != nil {
		return rawurl
	}
	host := strings.ToLower(u.Hostname())
	id := u.Query().Get("id")
	if id == "" {
		return rawurl
	}
	if host == hostOf(c.DriveUsercontentBase) && u.Path == "/download" {
		return c.DriveAPIBase + "/drive/v3/files/" + id + "?alt=media&supportsAllDrives=true"
	}
	if host == "drive.google.com" && u.Path == "/uc" {
		return c.DriveAPIBase + "/drive/v3/files/" + id + "?alt=media"
	}
	return rawurl
}
