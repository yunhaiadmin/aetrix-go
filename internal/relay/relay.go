package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 本文件是 streaming.py 中继主体的移植：serve_mount_relay_async
// （挂载腿＋Drive 腿共用）与 serve_drive_relay_async（SA failover /
// BYOS / 额度页轮换）。与 Python 的结构差异：Python 用 contextvar
// 注入 Drive 腿上下文，Go 用 MountArgs.Drive 显式传参，语义一一对应。

// DriveLeg 是 Drive 腿上下文（_DriveLegScope 的对应物）。
type DriveLeg struct {
	// CacheKey 是最终 URL 缓存 scope 键（relay:{drive_id}:{file_id}）；
	// 空 = 不落最终 URL 缓存（BYOS 腿）。
	CacheKey string
	// HotIdentity 是热缓存身份（drive:{drive_id}:{file_id}）。
	HotIdentity string
}

// MountArgs 是 ServeMount 的入参（serve_mount_relay_async 的对应物）。
type MountArgs struct {
	// UpstreamURL 是调用方已解析的上游地址（挂载腿 = rcd/直链地址，
	// Drive 腿 = Drive API media 地址）。起始 URL 不做 SSRF 校验
	// （配置侧来源），只有重定向目标校验——与 Python 一致。
	UpstreamURL string
	// Headers 是上游凭据头（Authorization/UA/Cookie 等，只在本机用、
	// 不下发客户端）；X-Pickcode 是内部头、转发前剔除。
	Headers http.Header
	// MediaType 是上游未给 Content-Type 时的回落（默认 video/mp4 由
	// 调用方给）。
	MediaType string
	// HotIdentity 是显式热缓存身份（挂载腿 mount:{drive_file_id}）；
	// 空且 Drive 在位时用 Drive.HotIdentity；两者皆空 → 热缓存完全
	// 不介入。
	HotIdentity string
	// SniffQuotaPage 开启额度页嗅探（仅 Drive SA 腿）。
	SniffQuotaPage bool
	// Drive 非 nil 时启用 Drive 池/熔断/最终 URL 缓存/流内预读。
	Drive *DriveLeg
	// StartupStream 是 Drive 腿的起播流式取数器（ServeDrive 按
	// 本次令牌注入）；挂载腿不用（中继按 UpstreamURL＋Headers
	// 自建）。nil = Drive 腿不起播取数（行为同既往）。
	StartupStream SegmentStreamFetcher
	// OnFinalURL 在重定向跟随完成时回报最终 URL（S7 流编排的
	// stream-resolve 描述符落存用，对齐 Python
	// streaming.capture_relay_final_url）；nil 不回报。
	OnFinalURL func(string)
	// OnPickcodeDead 在上游回 403/404/410 且带 X-Pickcode 时调用
	// （115 直链缓存 + 解析缓存连带失效的挂载侧钩子）；可为 nil。
	OnPickcodeDead func(pickcode string)
	// suppressOutcomeLog 抑制 ServeMount 的 outcome 行（Drive SA
	// failover 中间尝试由 ServeDrive 记 retry/final，避免双记）。
	suppressOutcomeLog bool
	// ResolveMS 是调用方路径查询（resolvePlayTarget）耗时毫秒，
	// 只进首字节分段计时日志；0 = 未测/不适用。
	ResolveMS int64
	// Remux 标记本次取流来自网页 remux 引擎（proto 从 ?mse=1 或
	// X-Aetrix-Client: web-player 识别，见 HasRemuxMarker）：后台预读
	// 按收窄策略执行（Phase 0），日志 req_class=small_range。
	Remux bool
}

// TokenSource 是 Drive 凭据读口（get_token_for_drive / drive_auth 的
// 对应物）。真实 SA 池实现是第 6 步核心的活，本步只定接口形状：
// 选号、按令牌反查邮箱、按值失效/冷却的入口都收在这里，failover
// 逻辑不另起第二套。
type TokenSource interface {
	// Token 取一枚凭据（rotate=true 表示换号轮换）；失败回 error、
	// 无可用凭据回空串。
	Token(driveID string, rotate bool) (string, error)
	// EmailForToken 按令牌反查 SA 邮箱（反查不到回空串）。
	EmailForToken(token string) string
	// NoteUnauthorized 对齐 note_drive_unauthorized（401 入口）。
	NoteUnauthorized(relayURL, token string)
	// NoteCooldown 对齐 403/429 路径：invalidate_drive_bearer_token
	// + note_sa_cooldown(email, status)。email 必须由调用方在失效
	// 前反查好传入（失效清缓存后反查恒空）。
	NoteCooldown(token, email string, status int)
}

// Relay 是中继服务实例。
type Relay struct {
	cfg        Config
	hot        *HotCache
	pin        *pinTable
	mountPool  *pool
	drivePool  *pool
	breaker    *driveBreaker
	finalCache FinalURLCache
	tokens     TokenSource
	log        *slog.Logger

	// RateLimitHook 对齐 _try_drive_api_rate：Drive 腿取流前的全局
	// 限速 try-acquire（快速失败型、拿不到照常直发、永不挡播放）。
	// nil = 不限速（Python 侧限速器异常时同样 fail-open）。
	RateLimitHook func()
}

// NewRelay 组装中继（连接池按 event loop 一份的 Python 口径对应为
// 按 Relay 实例一份，请求路径上绝不关池）。
func NewRelay(cfg Config, hot *HotCache, tokens TokenSource) *Relay {
	pin := newPinTable(cfg.DNSPinningEnabled)
	return &Relay{
		cfg:        cfg,
		hot:        hot,
		pin:        pin,
		mountPool:  newPool(cfg, cfg.MountMaxConns, cfg.MountKeepalive, cfg.PoolTimeout, pin, false),
		drivePool:  newPool(cfg, cfg.DriveMaxConns, cfg.DriveKeepalive, cfg.PoolTimeout, pin, false),
		breaker:    newDriveBreaker(cfg),
		finalCache: newMemoryFinalURLCache(cfg.FinalURLCacheTTL),
		tokens:     tokens,
		log:        slog.Default().With("component", "relay"),
	}
}

func (rl *Relay) newColdPool() *pool {
	return newPool(rl.cfg, redirectMaxConns, redirectKeepalive,
		time.Duration(redirectPoolTimeoutSec*float64(time.Second)), rl.pin, true)
}

// HotCache 暴露热缓存（统计/运维口径用）。
func (rl *Relay) HotCache() *HotCache { return rl.hot }

// ---------------------------------------------------------------------------
// 热缓存命中出流（_try_hot_cache_response 的移植）
// ---------------------------------------------------------------------------

// tryHotCache 是常规大流类别的命中出流包装（兼容既有调用/测试）。
func (rl *Relay) tryHotCache(w http.ResponseWriter, identity, rangeHeader, mediaType string) bool {
	return rl.tryHotCacheClass(w, identity, rangeHeader, mediaType, prefetchClassRegular)
}

// tryHotCacheClass 按请求类别（regular / small_range）记预存取数命中。
func (rl *Relay) tryHotCacheClass(w http.ResponseWriter, identity, rangeHeader, mediaType string, class prefetchClass) bool {
	hot := rl.hot
	if hot == nil || !hot.Enabled() || hot.MaxBytes() <= 0 {
		return false
	}
	meta := hot.GetMeta(identity)
	if meta == nil {
		hot.NoteMiss()
		return false
	}
	start, end, ok := ParseRange(rangeHeader, meta.TotalSize)
	if !ok {
		return false // 解析失败不记 miss（Python 口径）
	}
	if reader := hot.OpenSegments(identity, meta, start, end); reader != nil {
		rl.writeCacheBody(w, reader, meta, start, end, rangeHeader != "", mediaType)
		hot.NoteHit(end - start + 1)
		// 信号预存命中转正：服务区间内的 prefetch 类段转 played 并计数。
		hot.NoteServedClass(identity, start/SegmentSize, end/SegmentSize, class)
		return true
	}
	if rangeHeader != "" && rl.cfg.HotCachePartialEnabled && !RangeIsSuffix(rangeHeader) {
		if reader, coveredEnd := hot.OpenCoveredPrefix(identity, meta, start, end); reader != nil {
			rl.writeCacheBody(w, reader, meta, start, coveredEnd, true, mediaType)
			hot.NotePartial(coveredEnd - start + 1)
			hot.NoteServedClass(identity, start/SegmentSize, coveredEnd/SegmentSize, class)
			return true
		}
	}
	hot.NoteMiss()
	return false
}

func (rl *Relay) writeCacheBody(w http.ResponseWriter, reader *segReader, meta *Meta, start, end int64, hasRange bool, mediaType string) {
	defer reader.Close()
	hdr := w.Header()
	hdr.Set("Accept-Ranges", "bytes")
	hdr.Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	hdr.Set("X-Accel-Buffering", "no")
	if hasRange {
		hdr.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, meta.TotalSize))
	}
	if meta.ETag != nil {
		hdr.Set("ETag", *meta.ETag)
	}
	if meta.LastModified != nil {
		hdr.Set("Last-Modified", *meta.LastModified)
	}
	ct := mediaType
	if meta.ContentType != nil && *meta.ContentType != "" {
		ct = *meta.ContentType
	}
	hdr.Set("Content-Type", ct)
	status := 200
	if hasRange {
		status = 206
	}
	w.WriteHeader(status)
	buf := make([]byte, ReadChunk)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// ---------------------------------------------------------------------------
// 写穿（_hot_cache_tee_plan / _hot_cache_tee 的移植）
// ---------------------------------------------------------------------------

var contentRangeRe = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+)`)

type teeFeeder struct {
	hot      *HotCache
	identity string
	total    int64
	gen      int64
	pos      int64
	buf      []byte
	bufSeg   int64
	bufFrom  int64
	dead     bool
	// onSeg 在一段投递成功后回调（在途登记前沿推进用）；可为 nil。
	onSeg func(idx int64)
}

func (rl *Relay) planTee(identity string, resp *http.Response) *teeFeeder {
	hot := rl.hot
	if hot == nil || !hot.Enabled() || hot.MaxBytes() <= 0 {
		return nil
	}
	ct := resp.Header.Get("Content-Type")
	if strings.HasPrefix(strings.ToLower(ct), "text/html") {
		return nil // 异常 HTML 页绝不写穿
	}
	var start, total int64
	switch resp.StatusCode {
	case 206:
		m := contentRangeRe.FindStringSubmatch(strings.TrimSpace(resp.Header.Get("Content-Range")))
		if m == nil {
			return nil
		}
		start, _ = strconv.ParseInt(m[1], 10, 64)
		total, _ = strconv.ParseInt(m[3], 10, 64)
	case 200:
		cl := resp.Header.Get("Content-Length")
		if cl == "" {
			return nil
		}
		n, err := strconv.ParseInt(strings.TrimSpace(cl), 10, 64)
		if err != nil {
			return nil
		}
		total, start = n, 0
	default:
		return nil
	}
	if total <= 0 {
		return nil
	}
	meta := hot.NoteValidators(identity, total,
		resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"), ct)
	if meta == nil {
		return nil
	}
	return &teeFeeder{
		hot: hot, identity: identity, total: total,
		gen: hot.CurrentGeneration(identity),
		pos: start, bufSeg: start / SegmentSize, bufFrom: start % SegmentSize,
	}
}

// feed 对齐 _hot_cache_tee 的记账段：字节按绝对偏移攒段，流完整覆盖
// 的分段才投递（从段中间进入的首段永不投递）；记账异常立即停记账。
func (t *teeFeeder) feed(chunk []byte) {
	if t.dead || len(chunk) == 0 {
		return
	}
	defer func() {
		if recover() != nil {
			t.dead = true
		}
	}()
	view := chunk
	for len(view) > 0 {
		idx := t.pos / SegmentSize
		if idx != t.bufSeg {
			t.buf = t.buf[:0]
			t.bufSeg = idx
			t.bufFrom = 0
		}
		inSeg := t.pos - idx*SegmentSize
		exp := SegmentExpectedLen(t.total, idx)
		if exp <= 0 {
			t.dead = true
			return
		}
		take := exp - inSeg
		if int64(len(view)) < take {
			take = int64(len(view))
		}
		t.buf = append(t.buf, view[:take]...)
		view = view[take:]
		t.pos += take
		if inSeg+take == exp {
			if t.bufFrom == 0 && int64(len(t.buf)) == exp {
				if t.hot.SubmitSegment(t.identity, idx, t.buf, t.total, t.gen) && t.onSeg != nil {
					t.onSeg(idx)
				}
			}
			t.buf = t.buf[:0]
		}
	}
}

// teeReader 把 tee 记账挂在读路径上（读到多少记多少）。
type teeReader struct {
	src io.Reader
	tee *teeFeeder
}

func (r *teeReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	if n > 0 {
		r.tee.feed(p[:n])
	}
	return n, err
}

// ---------------------------------------------------------------------------
// 额度页嗅探（transfer_variant.is_quota_page_bytes 的移植）
// ---------------------------------------------------------------------------

var quotaMarkers = [][]byte{
	[]byte("quota exceeded"),
	[]byte("quotaexceeded"),
	[]byte("downloadquotaexceeded"),
}

// isQuotaPage 对齐 is_quota_page_bytes(status, content_type, body)：
// status=200、content-type 以 text/html 开头、体内含任一 Quota 标记
// （大小写不敏感）三条件全中才算。
func isQuotaPage(status int, contentType string, first []byte) bool {
	if status != 200 {
		return false
	}
	if !strings.HasPrefix(strings.ToLower(contentType), "text/html") {
		return false
	}
	low := bytes.ToLower(first)
	for _, m := range quotaMarkers {
		if bytes.Contains(low, m) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// ServeMount：中继主体
// ---------------------------------------------------------------------------

// ServeMount 对齐 serve_mount_relay_async。返回值约定：响应未写出前
// 的失败以 *RelayError / *QuotaPageError 返回（调用方/HTTP 层渲染）；
// 响应头已写出后的流中断直接结束流、返回 nil（与 Python 生成器内
// 吞掉 TransportError 的口径一致）。
func (rl *Relay) ServeMount(ctx context.Context, w http.ResponseWriter, r *http.Request, args MountArgs) error {
	start := time.Now()
	cw := &relayCountingWriter{ResponseWriter: w}
	rangeHeader := r.Header.Get("Range")
	policy := rl.cfg.PrefetchPolicyFor(rangeHeader, args.Remux)
	outcome, err := rl.serveMount(ctx, cw, r, args, policy)
	rl.logFirstByte(ctx, args, rangeHeader, cw, outcome, start, policy.class)
	rl.logServeOutcome(ctx, args, rangeHeader, cw, outcome, err, start, policy.class)
	return err
}

func (rl *Relay) serveMount(ctx context.Context, w http.ResponseWriter, r *http.Request, args MountArgs, policy prefetchPolicy) (relayStreamOutcome, error) {
	forward := args.Headers.Clone()
	if forward == nil {
		forward = http.Header{}
	}
	pickcode := forward.Get("X-Pickcode")
	forward.Del("X-Pickcode")
	if forward.Get("User-Agent") == "" {
		forward.Set("User-Agent", rl.cfg.DefaultUA)
	}
	rangeHeader := r.Header.Get("Range")
	if rangeHeader != "" {
		forward.Set("Range", rangeHeader)
	}

	identity := args.HotIdentity
	if identity == "" && args.Drive != nil {
		identity = args.Drive.HotIdentity
	}
	mountPrefetch := args.HotIdentity != "" && args.Drive == nil

	// 起播取数器：挂载腿按上游 URL＋forward 头自建；Drive 腿用
	// 调用方注入的（ServeDrive 按本次令牌构造），未注入则不起播。
	var startupStream SegmentStreamFetcher
	if identity != "" {
		switch {
		case args.Drive == nil:
			rawurl, fwd := args.UpstreamURL, forward
			startupStream = func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
				return rl.fetchMountRangeStream(ctx, rawurl, fwd, start, end, onMeta, emit)
			}
		case args.StartupStream != nil:
			startupStream = args.StartupStream
		}
	}

	var timing relayStreamOutcome
	if identity != "" {
		// 冷启双开流收敛：meta 尚不存在时先由起播流回填 meta 并
		// 合并等待命中出流，首请求不再自付一次冷开；任一步失败
		// 回落下面的既有路径（relay-startup-converge）。
		if rl.coldStartServe(ctx, w, args, identity, rangeHeader, startupStream) {
			if mountPrefetch {
				rl.scheduleMountPrefetch(identity, args.UpstreamURL, forward, rangeHeader, policy)
			}
			rl.maybeStartupFetch(identity, startupStream, policy.class)
			timing.hot = "cold"
			return timing, nil
		}
		// 起播合并等待：所需分段正在被渐进取数取回途中时有界等待
		// 落盘，避免并发 Range 各开一条上游流（relay-startup-boost）。
		awaitStart := time.Now()
		rl.awaitInflightSegments(ctx, identity, rangeHeader)
		timing.awaitMS = time.Since(awaitStart).Milliseconds()
		if rl.tryHotCacheClass(w, identity, rangeHeader, args.MediaType, policy.class) {
			if mountPrefetch {
				rl.scheduleMountPrefetch(identity, args.UpstreamURL, forward, rangeHeader, policy)
			}
			rl.maybeStartupFetch(identity, startupStream, policy.class)
			timing.hot = "hit"
			return timing, nil
		}
		timing.hot = "miss"
	}

	p := rl.mountPool
	if args.Drive != nil {
		if rl.breaker.open() {
			p = rl.newColdPool()
		} else {
			p = rl.drivePool
		}
		if rl.RateLimitHook != nil {
			rl.RateLimitHook()
		}
	}
	startURL := args.UpstreamURL
	usedCachedFinal := false
	cacheKey := ""
	if args.Drive != nil {
		cacheKey = args.Drive.CacheKey
	}
	if cacheKey != "" {
		if cached, ok := rl.finalCache.Get(cacheKey); ok {
			startURL = cached
			usedCachedFinal = true
			forward.Del("Authorization") // 签名 URL 自带授权
		}
	}

	upstreamStart := time.Now()
	resp, finalURL, redirects, ferr := rl.followRedirects(ctx, p, startURL, forward, false)
	timing.upstreamMS = time.Since(upstreamStart).Milliseconds()
	timing.redirects = redirects
	if ferr == nil && args.OnFinalURL != nil {
		args.OnFinalURL(finalURL)
	}
	if ferr != nil {
		var te *transportError
		if errors.As(ferr, &te) {
			if args.Drive != nil {
				rl.breaker.noteTransportFailure()
				if usedCachedFinal {
					rl.finalCache.Delete(cacheKey)
				}
			}
			if te.poolTimeout {
				return relayStreamOutcome{}, &RelayError{Status: 503, Detail: "远程挂载代理繁忙，请稍后重试", RetryAfter: "2"}
			}
			return relayStreamOutcome{}, &RelayError{Status: 502, Detail: "源站不可达"}
		}
		return relayStreamOutcome{}, ferr
	}
	defer resp.Body.Close()

	if args.Drive != nil {
		rl.breaker.noteReached()
		if cacheKey != "" && !usedCachedFinal && finalURL != args.UpstreamURL && resp.StatusCode < 400 {
			rl.finalCache.Put(cacheKey, finalURL)
		}
	}
	if status := resp.StatusCode; status == 403 || status == 404 || status == 410 {
		if pickcode != "" && args.OnPickcodeDead != nil {
			args.OnPickcodeDead(pickcode)
		}
	}
	if resp.StatusCode >= 400 {
		if usedCachedFinal {
			rl.finalCache.Delete(cacheKey)
		}
		status := resp.StatusCode
		if status >= 500 {
			status = 502
		}
		return relayStreamOutcome{}, &RelayError{Status: status, Detail: fmt.Sprintf("源站返回 %d", resp.StatusCode)}
	}

	// 额度页嗅探：预读首块；嗅探失败按未嗅探照常转发。
	var prelude []byte
	if args.SniffQuotaPage && resp.StatusCode == 200 {
		first, rerr := readFirstChunk(resp.Body)
		if rerr == nil || len(first) > 0 {
			if isQuotaPage(resp.StatusCode, resp.Header.Get("Content-Type"), first) {
				if usedCachedFinal {
					rl.finalCache.Delete(cacheKey)
				}
				return relayStreamOutcome{}, &QuotaPageError{}
			}
			prelude = first
		}
	}

	var tee *teeFeeder
	if identity != "" {
		tee = rl.planTee(identity, resp)
	}
	var teeClaim *segClaim
	if tee != nil {
		// 起播大窗与跨请求预读提前到与出流并发调度（不再等本次
		// 响应流完）：起播窗逐段落盘、预读窗随后接续
		// （relay-startup-boost；调度本身有 single-flight 兜底）。
		rl.maybeStartupFetch(identity, startupStream, policy.class)
		if mountPrefetch {
			rl.scheduleMountPrefetch(identity, args.UpstreamURL, forward, rangeHeader, policy)
		}
		// 本流覆盖分段登记为渐进在途：并发 Range 可合并等待本流
		// 逐段投递的字节，不必另开上游流。
		teeClaim = rl.claimPassthrough(identity, tee, rangeHeader)
	}

	setPassthroughHeaders(w, resp, args.MediaType, rl.cfg)
	w.WriteHeader(resp.StatusCode)

	outcome := rl.pumpBody(ctx, w, resp, prelude, tee, args.Drive != nil)
	outcome.hot = timing.hot
	outcome.awaitMS = timing.awaitMS
	outcome.upstreamMS = timing.upstreamMS
	outcome.redirects = timing.redirects
	teeClaim.Release()

	return outcome, nil
}

// awaitInflightSegments 起播合并等待（relay-startup-boost）：带
// Range 的请求若所需分段正在被渐进取数取回途中，有界等待其落盘
// 再走命中判定；后缀 Range（尾部索引等）与整文件请求不等待，
// 等待失败照旧透传（fail-open）。
func (rl *Relay) awaitInflightSegments(ctx context.Context, identity, rangeHeader string) {
	hot := rl.hot
	if hot == nil || rl.cfg.StartupWait <= 0 || rangeHeader == "" || RangeIsSuffix(rangeHeader) {
		return
	}
	if !hot.Enabled() || hot.MaxBytes() <= 0 {
		return
	}
	meta := hot.GetMeta(identity)
	if meta == nil {
		return
	}
	start, end, ok := ParseRange(rangeHeader, meta.TotalSize)
	if !ok {
		return
	}
	first, last := start/SegmentSize, end/SegmentSize
	if last-first+1 > 512 {
		return
	}
	hot.AwaitSegments(ctx, identity, meta, first, last, rl.cfg.StartupWait)
}

// claimPassthrough 把本次透传流覆盖的分段登记为渐进在途，并把
// tee 的逐段投递接到前沿推进上；登记由调用方在流结束后 Release。
// Range 解析失败（畸形/多段，上游处置口径）不登记、回 nil。
func (rl *Relay) claimPassthrough(identity string, tee *teeFeeder, rangeHeader string) *segClaim {
	start, end, ok := ParseRange(rangeHeader, tee.total)
	if !ok {
		return nil
	}
	claim := rl.hot.ClaimSegments(identity, start/SegmentSize, end/SegmentSize, true)
	tee.onSeg = claim.Advance
	return claim
}

// readFirstChunk 读一块（至多 ReadChunk）：返回读到的字节；err 非 nil
// 且无字节时调用方按未嗅探处理。
func readFirstChunk(body io.Reader) ([]byte, error) {
	buf := make([]byte, ReadChunk)
	n, err := body.Read(buf)
	if n <= 0 {
		return nil, err
	}
	return buf[:n], nil
}

// setPassthroughHeaders 对齐透传头口径：content-range / accept-ranges /
// content-length / last-modified / etag 原样带（有才带），Accept-Ranges
// 缺失补 bytes，恒带 X-Accel-Buffering: no，EDGE_CACHE_MODE=
// query_ignore 时带调试头；Content-Type 用上游的、缺失回落 media_type。
func setPassthroughHeaders(w http.ResponseWriter, resp *http.Response, mediaType string, cfg Config) {
	hdr := w.Header()
	for _, name := range []string{"Content-Range", "Accept-Ranges", "Content-Length", "Last-Modified", "ETag"} {
		if v := resp.Header.Get(name); v != "" {
			hdr.Set(name, v)
		}
	}
	if hdr.Get("Accept-Ranges") == "" {
		hdr.Set("Accept-Ranges", "bytes")
	}
	hdr.Set("X-Accel-Buffering", "no")
	if cfg.EdgeCacheMode == edgeCacheModeQueryIgnore {
		hdr.Set(edgeCacheDebugHeader, edgeCacheDebugHeaderValue)
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = mediaType
	}
	hdr.Set("Content-Type", ct)
}

// pumpBody 是出流泵：prelude → tee 记账 →（Drive 腿）流内预读队列 →
// 客户端；带上游读空闲超时（httpx read 超时口径）与客户端停读看门狗。
// 写出后的任何错误都只结束流、不上抛。
func (rl *Relay) pumpBody(ctx context.Context, w http.ResponseWriter, resp *http.Response, prelude []byte, tee *teeFeeder, driveLeg bool) relayStreamOutcome {
	var src io.Reader = resp.Body
	if len(prelude) > 0 {
		src = io.MultiReader(bytes.NewReader(prelude), resp.Body)
	}
	if tee != nil {
		src = &teeReader{src: src, tee: tee}
	}
	var ahead *prefetchReader
	if driveLeg && rl.cfg.StreamPrefetchChunks > 0 {
		ahead = newPrefetchReader(src, rl.cfg.StreamPrefetchChunks)
		src = ahead
	}

	var lastRead, lastWrite atomic.Int64
	now := time.Now()
	lastRead.Store(now.UnixNano())
	lastWrite.Store(now.UnixNano())
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stopWatch:
				return
			case t := <-tick.C:
				if rl.cfg.StallTimeout > 0 && t.Sub(time.Unix(0, lastWrite.Load())) > rl.cfg.StallTimeout {
					_ = resp.Body.Close()
					return
				}
				if t.Sub(time.Unix(0, lastRead.Load())) > rl.cfg.ReadTimeout {
					_ = resp.Body.Close()
					return
				}
			}
		}
	}()

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, ReadChunk)
	var outcome relayStreamOutcome
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			lastRead.Store(time.Now().UnixNano())
			if _, werr := w.Write(buf[:n]); werr != nil {
				outcome.writeErr = werr
				break
			}
			if flusher != nil {
				flusher.Flush()
			}
			lastWrite.Store(time.Now().UnixNano())
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				outcome.readErr = rerr
			}
			break
		}
	}
	if ahead != nil {
		ahead.Close()
	}
	return outcome
}

// ---------------------------------------------------------------------------
// 流内预读（_prefetch_stream_chunks 的移植，Drive 腿专用）
// ---------------------------------------------------------------------------

type prefetchItem struct {
	data []byte
	err  error
}

type prefetchReader struct {
	src  io.Reader
	ch   chan prefetchItem
	done chan struct{}
	cur  []byte
	off  int
	err  error
	once sync.Once
}

func newPrefetchReader(src io.Reader, ahead int) *prefetchReader {
	pr := &prefetchReader{src: src, ch: make(chan prefetchItem, ahead), done: make(chan struct{})}
	go pr.produce()
	return pr
}

func (pr *prefetchReader) produce() {
	buf := make([]byte, ReadChunk)
	for {
		n, err := pr.src.Read(buf)
		if n > 0 {
			cp := make([]byte, n)
			copy(cp, buf[:n])
			select {
			case pr.ch <- prefetchItem{data: cp}:
			case <-pr.done:
				return
			}
		}
		if err != nil {
			select {
			case pr.ch <- prefetchItem{err: err}:
			case <-pr.done:
			}
			return
		}
	}
}

func (pr *prefetchReader) Read(p []byte) (int, error) {
	for pr.off >= len(pr.cur) {
		if pr.err != nil {
			return 0, pr.err
		}
		item, ok := <-pr.ch
		if !ok {
			return 0, io.EOF
		}
		if item.err != nil {
			pr.err = item.err
			if len(item.data) == 0 {
				return 0, item.err
			}
		}
		pr.cur, pr.off = item.data, 0
	}
	n := copy(p, pr.cur[pr.off:])
	pr.off += n
	return n, nil
}

// Close 对齐生产者取消：消费端结束即停生产者。
func (pr *prefetchReader) Close() {
	pr.once.Do(func() { close(pr.done) })
}
