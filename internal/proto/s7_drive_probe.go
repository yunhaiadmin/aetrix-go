package proto

// s7_drive_probe.go · mount_direct 的 Drive usercontent 直链轻探测
//
// 背景（2026-12-25 线上）：mount_direct 在挂载目标不公网可直连
// （线上两个挂载都是 rclone rc 的 host.docker.internal 内网地址）
// 时，会改跳 drive.usercontent.google.com 公网直链。此前是无条件
// 盲跳，不校验该 drive_file_id 是否真能免登录拉流：线上《明日乐园》
// S01E01（id=421577，fid=1QBnHZtk7BJqLqtJbWcFuBmPlmxRM7L9Z）未开
// 公开共享，该地址 302 到 accounts.google.com/ServiceLogin，第三方
// 客户端跟着跳进登录页后无限转圈；而同一条目的挂载中继
// （serveMountRelayProc）经带认证的 rclone 立刻就能出流。
//
// 修法：302 前对 Drive usercontent 目标做一次轻探测（GET + Range:
// bytes=0-0，只看状态行与 Content-Type，不下载文件），结果进有界
// 内存 LRU 缓存并用 singleflight 合并并发探测，再决定下发 302 还是
// 回落 mount_relay：
//
//   - 放行（Allow）：206/200 且 Content-Type 不是 text/html。正缓存
//     20 分钟——热播期间零额外 RTT，照旧 1–5ms 回 302。
//   - 确定性不可直连（!Allow, 非 transient）：3xx（如跳
//     accounts.google.com 登录墙）、401/403/404/429，或 200/206 但
//     Content-Type 为 text/html（登录/病毒扫描/配额拦截页）。负缓存
//     8 分钟——漏开共享的条目期间切集/拖动/重试直接秒走 mount_relay，
//     权限补好后最多 8 分钟自动恢复 302。
//   - 探测本身超时/网络错误/其他未预期上游状态（如 5xx）：结果不
//     确定。这里选 fail-safe 回落 mount_relay，且只写 30 秒极短负
//     缓存：线上两个挂载都是带认证的 rclone，公开与否中继都能出流，
//     比 fail-open 把客户端送回登录墙可靠；30 秒后重新探测，不把一次
//     抖动写成长时间误判，也不会在故障期间每个请求都去打超时探测。
//
// 边界：只对 host 为 drive.usercontent.google.com 且有 id 参数的
// 目标触发；挂载自身解析出的其他公网直链（如 115 直链）不探测、
// 照旧直接下发。drive_direct 的 fast302 路径走另一套存在性校验与
// 换线状态机，不共用本文件，保持行为边界清晰。

import (
	"container/list"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/singleflight"
)

const (
	// driveProbeTimeout 是一次轻探测（含连接、TLS、响应头）的总上限：
	// 2 秒以内，放行时足够 Google 回 206，坏路径时也不至于拖住起播。
	driveProbeTimeout = 1800 * time.Millisecond
	// driveProbePositiveTTL：公开可直连的正缓存时长。
	driveProbePositiveTTL = 20 * time.Minute
	// driveProbeNegativeTTL：确定性不可直连（登录墙/无权限/HTML 拦截页）
	// 的负缓存时长。
	driveProbeNegativeTTL = 8 * time.Minute
	// driveProbeTransientTTL：超时/网络错误/未预期状态的极短负缓存时长，
	// 不做长期误判。
	driveProbeTransientTTL = 30 * time.Second
	// driveProbeMaxEntries 是缓存条数上限（有界内存，防无界增长）。
	driveProbeMaxEntries = 4096
	// driveProbeMaxConcurrent 是全局并发探测上限。探测在 302 限流
	// （redirect302）之前执行，枚举不同 fid 的请求可绕过 302 桶；
	// 没有全局上限时冷条目洪峰会把无界并发探测打向 Google，反招
	// 出口限流（429 后全体回落中继）。打满时新 fid 不探测、直接
	// transient 回落中继且不写缓存，风暴过后下个请求可重探。
	driveProbeMaxConcurrent = 16
	// driveProbe429Cooldown：上游对探测回 429 后，全局暂停新探测的
	// 时长（期间新 fid 直接 transient 回落中继、不打上游），避免在
	// 已被限流时继续打探测加重限流。
	driveProbe429Cooldown = 30 * time.Second

	driveUsercontentHost = "drive.usercontent.google.com"
)

// driveProbeResult 是一次探测（或缓存命中）的判定结果。
type driveProbeResult struct {
	Allow        bool   // true=下发 302；false=回落 mount_relay
	Reason       string // 排查口径：ok_206 / ok_200 / redirect / status_403 / html_interstitial / timeout / network_error / status_502
	Status       int    // 上游 HTTP 状态码（0 = 没拿到响应）
	LocationHost string // 3xx 的 Location 主机名（只留 host，不打完整 URL）
	Transient    bool   // true=结果不确定（超时/网络错误/未预期状态）
}

// driveProbeCacheEntry 是 LRU 链表节点值。
type driveProbeCacheEntry struct {
	fid       string
	res       driveProbeResult
	expiresAt time.Time
}

// driveUsercontentProbe 是 Drive usercontent 直链轻探测器：有界 LRU
// 缓存 + singleflight 同键合并。零值不可用，用 newDriveUsercontentProbe
// 构造；nil 指针的 Check 放行直连（兼容未装配的极简测试 Server）。
type driveUsercontentProbe struct {
	client     *http.Client
	urlFor     func(fid string) string
	now        func() time.Time
	timeout    time.Duration
	positive   time.Duration
	negative   time.Duration
	transient  time.Duration
	maxEntries int

	sf      singleflight.Group
	sem     chan struct{}
	mu      sync.Mutex
	entries map[string]*list.Element
	order   *list.List
	// cooldownUntil 是 429 全局冷却截止（mu 保护，零值=无冷却）。
	cooldownUntil time.Time
}

// newDriveUsercontentProbe 构造进程共享的探测器：独立 http.Transport
// （小连接池、短超时），禁用自动跟随重定向以便把 3xx 登录墙当作
// fallback 判定。
func newDriveUsercontentProbe() *driveUsercontentProbe {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   driveProbeTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   driveProbeTimeout,
		ResponseHeaderTimeout: driveProbeTimeout,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   driveProbeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return newDriveUsercontentProbeWith(client, driveUsercontentDownloadURL, time.Now)
}

// newDriveUsercontentProbeWith 允许测试注入 client / urlFor / 时钟。
// 无论传入什么 client，都强制禁用自动跟随重定向（3xx 登录墙本身
// 就是 fallback 判定依据）。
func newDriveUsercontentProbeWith(client *http.Client, urlFor func(string) string,
	now func() time.Time) *driveUsercontentProbe {
	if urlFor == nil {
		urlFor = driveUsercontentDownloadURL
	}
	if now == nil {
		now = time.Now
	}
	if client != nil {
		c := *client
		c.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &c
	}
	return &driveUsercontentProbe{
		client:     client,
		urlFor:     urlFor,
		now:        now,
		timeout:    driveProbeTimeout,
		positive:   driveProbePositiveTTL,
		negative:   driveProbeNegativeTTL,
		transient:  driveProbeTransientTTL,
		maxEntries: driveProbeMaxEntries,
		sem:        make(chan struct{}, driveProbeMaxConcurrent),
		entries:    map[string]*list.Element{},
		order:      list.New(),
	}
}

// ttlFor 给出某次判定结果的缓存时长。
func (p *driveUsercontentProbe) ttlFor(res driveProbeResult) time.Duration {
	if res.Allow {
		return p.positive
	}
	if res.Transient {
		return p.transient
	}
	return p.negative
}

// driveUsercontentProbeFID 从 302 目标里取要探测的 Drive 文件 id：只有
// host 为 drive.usercontent.google.com、无 userinfo 且带 id 参数的目标
// 才探测；其他公网目标（如挂载自身解析出的直链）回空串，表示不探测
// 直接放行。
func driveUsercontentProbeFID(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.User != nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host != driveUsercontentHost {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("id"))
}

// Check 返回 fid 是否可免登录直连（Allow=true 可下发 302）。
// onFresh 只在真正发起了一次网络探测（缓存未命中且是 singleflight 执行
// 者）并拿到新鲜结果后调用一次，供调用方打一条 WARN，等待同键结果的
// 并发请求不会重复打日志。
func (p *driveUsercontentProbe) Check(ctx context.Context, fid string,
	onFresh func(driveProbeResult)) driveProbeResult {
	if p == nil {
		return driveProbeResult{Allow: true, Reason: "probe_disabled"}
	}
	if res, ok := p.cacheGet(fid, p.now()); ok {
		return res
	}
	v, _, _ := p.sf.Do(fid, func() (any, error) {
		// 双重检查：等待期间上一次探测可能已写入缓存。
		if res, ok := p.cacheGet(fid, p.now()); ok {
			return res, nil
		}
		// 429 全局冷却：上游已对探测出口限流，冷却期内不打新探测，
		// 直接 transient 回落中继且不写缓存。
		p.mu.Lock()
		cooling := p.now().Before(p.cooldownUntil)
		p.mu.Unlock()
		if cooling {
			return driveProbeResult{Reason: "probe_cooldown", Transient: true}, nil
		}
		// 全局并发上限：打满不排队（排队等于把起播拖进探测队列），
		// 直接 transient 回落中继且不写缓存。
		select {
		case p.sem <- struct{}{}:
			defer func() { <-p.sem }()
		default:
			return driveProbeResult{Reason: "probe_busy", Transient: true}, nil
		}
		res := p.probe(ctx, fid)
		if res.Status == http.StatusTooManyRequests {
			p.mu.Lock()
			p.cooldownUntil = p.now().Add(driveProbe429Cooldown)
			p.mu.Unlock()
		}
		p.cacheSet(fid, res, p.now().Add(p.ttlFor(res)))
		if onFresh != nil {
			onFresh(res)
		}
		return res, nil
	})
	if res, ok := v.(driveProbeResult); ok {
		return res
	}
	// 理论上不可达；不放行也不写缓存，宁可本次走中继。
	return driveProbeResult{Reason: "probe_internal_error", Transient: true}
}

// probe 发一次 Range: bytes=0-0 的 GET，只判定首字节是否可免登录拿到。
func (p *driveUsercontentProbe) probe(ctx context.Context, fid string) driveProbeResult {
	if ctx == nil {
		ctx = context.Background()
	}
	// 探测不随调用方请求取消：播放器断开就取消探测会连累同键等待者，
	// 下次请求还得重新冷探。请求本身另带 timeout 上限。
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, p.urlFor(fid), nil)
	if err != nil {
		return driveProbeResult{Reason: "request_error", Transient: true}
	}
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("User-Agent", mountUA)

	resp, err := p.client.Do(req)
	if err != nil {
		reason := "network_error"
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			reason = "timeout"
		}
		return driveProbeResult{Reason: reason, Transient: true}
	}
	defer resp.Body.Close()

	status := resp.StatusCode
	// 206 只带 1 字节，顺手读掉让连接可复用；其余响应不读 body
	// （200 可能是整个文件或大页面），直接关掉连接。
	if status == http.StatusPartialContent {
		_, _ = io.CopyN(io.Discard, resp.Body, 64)
	}

	switch {
	case status >= 300 && status < 400:
		host := ""
		if u, perr := url.Parse(strings.TrimSpace(resp.Header.Get("Location"))); perr == nil {
			host = strings.ToLower(u.Hostname())
		}
		return driveProbeResult{Reason: "redirect", Status: status, LocationHost: host}
	case status == http.StatusUnauthorized || status == http.StatusForbidden ||
		status == http.StatusNotFound || status == http.StatusTooManyRequests:
		return driveProbeResult{Reason: "status_" + itoa(status), Status: status}
	case status == http.StatusOK || status == http.StatusPartialContent:
		ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
		if i := strings.IndexByte(ct, ';'); i >= 0 {
			ct = strings.TrimSpace(ct[:i])
		}
		if strings.HasPrefix(ct, "text/html") || ct == "application/xhtml+xml" {
			return driveProbeResult{Reason: "html_interstitial", Status: status}
		}
		return driveProbeResult{Allow: true, Reason: "ok_" + itoa(status), Status: status}
	default:
		return driveProbeResult{Reason: "status_" + itoa(status), Status: status, Transient: true}
	}
}

// cacheGet 取未过期条目并移到 LRU 队首。
func (p *driveUsercontentProbe) cacheGet(fid string, now time.Time) (driveProbeResult, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	el, ok := p.entries[fid]
	if !ok {
		return driveProbeResult{}, false
	}
	ent := el.Value.(*driveProbeCacheEntry)
	if !ent.expiresAt.After(now) {
		p.order.Remove(el)
		delete(p.entries, fid)
		return driveProbeResult{}, false
	}
	p.order.MoveToFront(el)
	return ent.res, true
}

// cacheSet 写入/刷新条目；超过 maxEntries 时淘汰最久未用的（LRU）。
func (p *driveUsercontentProbe) cacheSet(fid string, res driveProbeResult, expiresAt time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if el, ok := p.entries[fid]; ok {
		ent := el.Value.(*driveProbeCacheEntry)
		ent.res = res
		ent.expiresAt = expiresAt
		p.order.MoveToFront(el)
		return
	}
	el := p.order.PushFront(&driveProbeCacheEntry{fid: fid, res: res, expiresAt: expiresAt})
	p.entries[fid] = el
	for p.order.Len() > p.maxEntries {
		back := p.order.Back()
		if back == nil {
			break
		}
		p.order.Remove(back)
		delete(p.entries, back.Value.(*driveProbeCacheEntry).fid)
	}
}

// cacheLen 是当前缓存条数（测试用）。
func (p *driveUsercontentProbe) cacheLen() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

// driveUsercontentProbe 返回进程共享的 usercontent 轻探测器；未走
// initS7Fields 的极简 Server 回 nil，调用方按放行直链处理。
func (s *Server) driveUsercontentProbe() *driveUsercontentProbe {
	if s == nil || s.s7 == nil {
		return nil
	}
	return s.s7.usercontentProbe
}

// mountDirectProbeAllows 报告 mount_direct 的 302 目标能否直接下发：
// 非 Drive usercontent 目标不探测直接放行；usercontent 目标先查缓存/
// 轻探测。判定回落时只在真正发起探测的那一次打一条 WARN（记录
// item_id、fid、reason、status、location_host，不打完整 URL）。
func (vs *vsCtx) mountDirectProbeAllows(redirectURL string) bool {
	fid := driveUsercontentProbeFID(redirectURL)
	if fid == "" {
		return true
	}
	p := vs.s.driveUsercontentProbe()
	if p == nil {
		return true
	}
	var itemID int64
	if vs.it != nil {
		itemID = vs.it.ID
	}
	res := p.Check(vs.ctx, fid, func(res driveProbeResult) {
		if res.Allow {
			return
		}
		logger := vs.s.log
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("mount_direct usercontent probe failed, fallback to mount_relay",
			"item_id", itemID,
			"fid", fid,
			"reason", res.Reason,
			"status", res.Status,
			"location_host", res.LocationHost,
			"transient", res.Transient,
		)
	})
	return res.Allow
}
