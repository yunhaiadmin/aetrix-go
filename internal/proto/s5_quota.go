package proto

// S5 用户副本额度探针（transfer_variant 的 usercopy_quota_* 簇对齐）
// 与签发侧流量门（traffic_gate.py 对齐）。探针两腿均为免凭据 HTTP
// 只读探测（Range 腿 + 整拉腿并行），判定缓存走 Redis 的
// CacheManager 口径（rb: 前缀 + playback 域）。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/period"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// ---- CacheManager 口径（database.py） -----------------------------------
//
// get：无域读 rb:{key}；带域先读 rb:d:{domain}:{key}、未命中回退旧键。
// set：SETEX rb:{logical}。delete：带域时新旧键一并删。

func (s *Server) cacheGet(ctx context.Context, key, domain string) (string, bool) {
	if s.s5Redis == nil {
		return "", false
	}
	if domain == "" {
		v, ok, err := s.s5Redis.Get(ctx, "rb:"+key)
		return v, err == nil && ok
	}
	v, ok, err := s.s5Redis.Get(ctx, "rb:d:"+domain+":"+key)
	if err == nil && ok {
		return v, true
	}
	v, ok, err = s.s5Redis.Get(ctx, "rb:"+key)
	return v, err == nil && ok
}

func (s *Server) cacheSet(ctx context.Context, key, value string, ttlSec int, domain string) {
	if s.s5Redis == nil {
		return
	}
	logical := key
	if domain != "" {
		logical = "d:" + domain + ":" + key
	}
	_ = s.s5Redis.SetEX(ctx, "rb:"+logical, value, ttlSec)
}

func (s *Server) cacheDelete(ctx context.Context, key, domain string) {
	if s.s5Redis == nil {
		return
	}
	if domain == "" {
		_, _ = s.s5Redis.Del(ctx, "rb:"+key)
		return
	}
	_, _ = s.s5Redis.Del(ctx, "rb:d:"+domain+":"+key, "rb:"+key)
}

// ---- 额度探针 --------------------------------------------------------------

func usercopyQuotaProbeEnabled() bool {
	return envx.FlagPresentLookup("TRANSFER_USERCOPY_QUOTA_PROBE_ENABLED", true)
}

func usercopyQuotaProbeTTL() int {
	raw := strings.TrimSpace(os.Getenv("TRANSFER_USERCOPY_QUOTA_PROBE_TTL_SEC"))
	if raw == "" {
		raw = "600"
	}
	ttl, err := strconv.Atoi(raw)
	if err != nil || ttl <= 0 {
		return 600
	}
	return ttl
}

func usercontentDownloadURL(fid string) string {
	if fid == "" {
		return ""
	}
	return "https://drive.usercontent.google.com/download?id=" + fid + "&export=download&confirm=t"
}

var quotaMarkers = []string{"quota exceeded", "quotaexceeded", "downloadquotaexceeded"}
var scanPageMarkers = []string{"virus scan", "virusscan", "too large for google to scan", "cannot scan this file", "can't scan this file"}

func isQuotaPageBytes(status int, contentType string, body []byte) bool {
	if status != 200 {
		return false
	}
	if !strings.HasPrefix(strings.ToLower(contentType), "text/html") {
		return false
	}
	text := strings.ToLower(string(body))
	for _, m := range quotaMarkers {
		if strings.Contains(text, m) {
			return true
		}
	}
	return false
}

// htmlPageKind 对齐 _html_page_kind：quota / scan / html / ""。
func htmlPageKind(status int, contentType string, body []byte) string {
	if status != 200 {
		return ""
	}
	if !strings.HasPrefix(strings.ToLower(contentType), "text/html") {
		return ""
	}
	if isQuotaPageBytes(status, contentType, body) {
		return "quota"
	}
	text := strings.ToLower(string(body))
	for _, m := range scanPageMarkers {
		if strings.Contains(text, m) {
			return "scan"
		}
	}
	return "html"
}

var probeHTTPClient = &http.Client{
	Timeout: 3 * time.Second,
}

// probeLeg 发一腿探测：withRange 时带 Range: bytes=0-4095（有界
// 前段，与 HTML 判定读 4096 字节对齐，不让上游按整文件长度
// 准备响应）；整拉腿不带 Range（口径不动）。读前段字节
// （HTML 4096、其余 512）即停。返回 (status, contentType, head)。
func probeLeg(ctx context.Context, url string, withRange bool) (int, string, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, "", nil, err
	}
	if withRange {
		req.Header.Set("Range", "bytes=0-4095")
	}
	resp, err := probeHTTPClient.Do(req)
	if err != nil {
		return 0, "", nil, err
	}
	defer resp.Body.Close()
	ctype := resp.Header.Get("Content-Type")
	limit := int64(512)
	if strings.HasPrefix(strings.ToLower(ctype), "text/html") {
		limit = 4096
	}
	head, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
	return resp.StatusCode, ctype, head, nil
}

func (s *Server) publishDriveExistsOK(ctx context.Context, fid string) {
	fid = strings.TrimSpace(fid)
	if fid == "" || s.s5Redis == nil {
		return
	}
	ttl := 600
	if raw := strings.TrimSpace(os.Getenv("DRIVE_EXISTS_CACHE_TTL_SEC")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			ttl = v
		}
	}
	if ttl <= 0 {
		return
	}
	_ = s.s5Redis.SetEX(ctx, "aetrix:drive_exists:ok:"+fid, "1", ttl)
	_, _ = s.s5Redis.Del(ctx, "aetrix:drive_exists:inv:"+fid)
}

// probeUserCopyQuota 对齐 probe_user_copy_quota：两腿并行，返回值只认
// Range 腿（quota / ok / error），GET 腿信号只进明细缓存。
func (s *Server) probeUserCopyQuota(ctx context.Context, userID int64, fid string) string {
	if !usercopyQuotaProbeEnabled() {
		return "ok"
	}
	fid = strings.TrimSpace(fid)
	if fid == "" {
		return "error"
	}
	url := usercontentDownloadURL(fid)
	type legResult struct {
		status int
		ctype  string
		head   []byte
		err    error
	}
	getCh := make(chan legResult, 1)
	safego.Go(s.log, "proto-usercopy-quota-get-leg", func() {
		// panic 也把结果（带错）发回，避免读方阻塞在 ->getCh。
		res := legResult{err: errors.New("usercopy quota probe leg panicked")}
		defer func() { getCh <- res }()
		defer safego.Recover(s.log, "proto-usercopy-quota-get-leg")
		st, ct, head, err := probeLeg(ctx, url, false)
		res = legResult{st, ct, head, err}
	})
	status, ctype, head, err := probeLeg(ctx, url, true)
	if err != nil {
		s.storeQuotaErrorVerdict(ctx, userID, fid)
		return "error"
	}
	var verdict, shape, page string
	if isQuotaPageBytes(status, ctype, head) {
		verdict, shape, page = "quota", "range", "quota"
	} else if status != 200 && status != 206 {
		s.storeQuotaErrorVerdict(ctx, userID, fid)
		return "error"
	}
	if verdict == "" {
		gr := <-getCh
		if gr.err != nil {
			verdict, shape = "ok", "range"
		} else if kind := htmlPageKind(gr.status, gr.ctype, gr.head); kind != "" {
			verdict, shape, page = "ok", "get", kind
		} else {
			verdict, shape = "ok", "get"
		}
	}
	if verdict == "ok" {
		s.publishDriveExistsOK(ctx, fid)
	}
	ttl := usercopyQuotaProbeTTL()
	s.cacheSet(ctx, usercopyQuotaCacheKey(userID, fid), verdict, ttl, "playback")
	s.cacheSet(ctx, usercopyQuotaDetailKey(userID, fid), shape+":"+page, ttl, "playback")
	return verdict
}

// storeQuotaErrorVerdict 把 error 判定落 Redis 判定缓存
// （A 单 P2③）：此前 ok/quota 落缓存、error 只删不写，判定
// 缓存被清后每个新进程/重启后首请求都要重打两腿探针；
// error 是 fail-open 短负缓存，TTL 与进程内 quotaErrorNegTTL
// 同口径（10 秒），上游恢复后自动重探。明细缓存一并删，
// 防旧 quota 明细与 error 判定拼出假改道。
func (s *Server) storeQuotaErrorVerdict(ctx context.Context, userID int64, fid string) {
	if fid == "" {
		return
	}
	s.cacheSet(ctx, usercopyQuotaCacheKey(userID, fid), "error",
		int(quotaErrorNegTTL/time.Second), "playback")
	s.cacheDelete(ctx, usercopyQuotaDetailKey(userID, fid), "playback")
}

func usercopyQuotaCacheKey(userID int64, fid string) string {
	return "usercopy_quota:" + strconv.FormatInt(userID, 10) + ":" + fid
}

func usercopyQuotaDetailKey(userID int64, fid string) string {
	return "usercopy_quota_detail:" + strconv.FormatInt(userID, 10) + ":" + fid
}

// usercopyQuotaProbeCached 对齐 usercopy_quota_probe_cached（只读）。
func (s *Server) usercopyQuotaProbeCached(ctx context.Context, userID int64, fid string) bool {
	fid = strings.TrimSpace(fid)
	if fid == "" {
		return false
	}
	v, ok := s.cacheGet(ctx, usercopyQuotaCacheKey(userID, fid), "playback")
	return ok && (v == "ok" || v == "quota" || v == "interstitial")
}

// usercopyQuotaProbeDetail 对齐 usercopy_quota_probe_detail（只读）。
func (s *Server) usercopyQuotaProbeDetail(ctx context.Context, userID int64, fid string) map[string]string {
	out := map[string]string{}
	fid = strings.TrimSpace(fid)
	if fid == "" {
		return out
	}
	raw, ok := s.cacheGet(ctx, usercopyQuotaDetailKey(userID, fid), "playback")
	if !ok || raw == "" {
		return out
	}
	shape, page, _ := strings.Cut(raw, ":")
	if shape != "" {
		out["shape"] = shape
	}
	if page != "" {
		out["page"] = page
	}
	return out
}

// usercopyQuotaDivert 对齐 usercopy_quota_divert。
func usercopyQuotaDivert(detail map[string]string) bool {
	return detail["page"] == "quota"
}

// ---- ok 复用层 / 秒级短缓存 -------------------------------------------------

func (s *Server) probeOKReuseTTL(ctx context.Context) int {
	raw := s.shared.ExactConfigValue(ctx, "usercopy_probe_ok_reuse_ttl_sec", "")
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < 0 {
		return 600
	}
	if v > 3600 {
		return 3600
	}
	return v
}

func (s *Server) probeOKReuseHit(ctx context.Context, userID int64, fid string) bool {
	if s.probeOKReuseTTL(ctx) <= 0 || s.s5Redis == nil {
		return false
	}
	v, ok, err := s.s5Redis.Get(ctx, "aetrix:usercopy_probe_ok:"+strconv.FormatInt(userID, 10)+":"+fid)
	return err == nil && ok && v == "1"
}

func (s *Server) probeOKReuseStore(ctx context.Context, userID int64, fid string) {
	ttl := s.probeOKReuseTTL(ctx)
	if ttl <= 0 || s.s5Redis == nil {
		return
	}
	_ = s.s5Redis.SetEX(ctx, "aetrix:usercopy_probe_ok:"+strconv.FormatInt(userID, 10)+":"+fid, "1", ttl)
}

func (s *Server) probeOKReuseClear(ctx context.Context, userID int64, fid string) {
	if s.s5Redis == nil {
		return
	}
	_, _ = s.s5Redis.Del(ctx, "aetrix:usercopy_probe_ok:"+strconv.FormatInt(userID, 10)+":"+fid)
}

func probeBurstTTL() int {
	raw := strings.TrimSpace(os.Getenv("TRANSFER_USERCOPY_PROBE_BURST_TTL_SEC"))
	if raw == "" {
		return 5
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 5
	}
	if v < 0 {
		return 0
	}
	if v > 30 {
		return 30
	}
	return v
}

func (s *Server) probeBurstHit(ctx context.Context, userID int64, fid string) string {
	if probeBurstTTL() <= 0 {
		return ""
	}
	v, ok := s.cacheGet(ctx, "usercopy_quota_burst:"+strconv.FormatInt(userID, 10)+":"+fid, "playback")
	if ok && (v == "ok" || v == "interstitial") {
		return v
	}
	return ""
}

func (s *Server) probeBurstStore(ctx context.Context, userID int64, fid string, verdict string) {
	if verdict != "ok" && verdict != "interstitial" {
		return
	}
	ttl := probeBurstTTL()
	if ttl <= 0 {
		return
	}
	s.cacheSet(ctx, "usercopy_quota_burst:"+strconv.FormatInt(userID, 10)+":"+fid, verdict, ttl, "playback")
}

// probeUserCopyQuotaDecision 对齐 probe_user_copy_quota_decision。
func (s *Server) probeUserCopyQuotaDecision(ctx context.Context, userID int64, fid string) string {
	fid = strings.TrimSpace(fid)
	if fid != "" && usercopyQuotaProbeEnabled() {
		cached, ok := s.cacheGet(ctx, usercopyQuotaCacheKey(userID, fid), "playback")
		if ok && cached == "quota" {
			return "quota"
		}
		if ok && cached == "ok" && usercopyQuotaDivert(s.usercopyQuotaProbeDetail(ctx, userID, fid)) {
			return "ok"
		}
		if ok && cached == "error" {
			// error 判定已落缓存（10 秒短负缓存）：期内直接
			// fail-open，不重打两腿探针。
			return "error"
		}
		if s.probeOKReuseHit(ctx, userID, fid) {
			return "ok"
		}
		if burst := s.probeBurstHit(ctx, userID, fid); burst != "" {
			return burst
		}
	}
	if fid == "" || !usercopyQuotaProbeEnabled() {
		if fid != "" {
			s.cacheDelete(ctx, usercopyQuotaCacheKey(userID, fid), "playback")
			s.cacheDelete(ctx, usercopyQuotaDetailKey(userID, fid), "playback")
		}
		verdict := s.probeUserCopyQuota(ctx, userID, fid)
		if usercopyQuotaProbeEnabled() {
			s.probeBurstStore(ctx, userID, fid, verdict)
		}
		if verdict == "ok" && usercopyQuotaProbeEnabled() {
			s.probeOKReuseStore(ctx, userID, fid)
		} else if verdict == "quota" {
			s.probeOKReuseClear(ctx, userID, fid)
		}
		return verdict
	}
	// 冷判定合并：同用户同 fid 并发只跑一次两腿探针，等待者
	// 共享同一判定；清旧缓存/写 burst/ok 复用只由执行者做
	// 一次（此前每个并发调用方各删各探，后到者会删掉先行者
	// 刚写好的判定缓存）。
	return s.quotaDecisionCoalesced(ctx, userID, fid,
		func(ctx context.Context) string {
			s.cacheDelete(ctx, usercopyQuotaCacheKey(userID, fid), "playback")
			s.cacheDelete(ctx, usercopyQuotaDetailKey(userID, fid), "playback")
			verdict := s.probeUserCopyQuota(ctx, userID, fid)
			s.probeBurstStore(ctx, userID, fid, verdict)
			if verdict == "ok" {
				s.probeOKReuseStore(ctx, userID, fid)
			} else if verdict == "quota" {
				s.probeOKReuseClear(ctx, userID, fid)
			}
			return verdict
		})
}

// quotaErrorNegTTL 是额度探针 error 判定的短负缓存时长
// （进程内表与 Redis 判定缓存共用此口径）：error 是
// fail-open（不拦播放），负缓存只省重复探针、不改变判定
// 语义；10 秒挡故障期间重试风暴，上游恢复后最多 10 秒
// 自动重探。ok/quota/interstitial 已有 burst/复用/判定缓存，
// 不进进程内表。
const quotaErrorNegTTL = 10 * time.Second

// quotaDecisionCoalesced 是额度冷判定的 singleflight 合并 +
// error 短负缓存。probe 为注入缝，生产传清缓存+两腿探针+
// 写缓存的闭包。执行者 ctx 剥离取消（首个请求方断开不连累
// 等待者）；探针本体两腿各有 3 秒客户端超时，不再叠加总上限。
func (s *Server) quotaDecisionCoalesced(ctx context.Context, userID int64,
	fid string, probe func(ctx context.Context) string) string {
	key := strconv.FormatInt(userID, 10) + ":" + fid
	if s.quotaErrorNegHit(key) {
		return "error"
	}
	v, _, _ := s.quotaSF.Do(key, func() (any, error) {
		// 双重检查：等合并期间上一轮可能刚写 error 负缓存。
		if s.quotaErrorNegHit(key) {
			return "error", nil
		}
		verdict := probe(context.WithoutCancel(ctx))
		if verdict == "error" {
			s.quotaErrorNegPut(key)
		}
		return verdict, nil
	})
	if verdict, ok := v.(string); ok && verdict != "" {
		return verdict
	}
	return "error"
}

func (s *Server) quotaErrorNegHit(key string) bool {
	s.quotaErrMu.Lock()
	defer s.quotaErrMu.Unlock()
	exp, ok := s.quotaErrCache[key]
	if !ok {
		return false
	}
	if !exp.After(time.Now()) {
		delete(s.quotaErrCache, key)
		return false
	}
	return true
}

func (s *Server) quotaErrorNegPut(key string) {
	s.quotaErrMu.Lock()
	defer s.quotaErrMu.Unlock()
	if s.quotaErrCache == nil {
		s.quotaErrCache = map[string]time.Time{}
	}
	if len(s.quotaErrCache) >= 10000 {
		now := time.Now()
		for k, exp := range s.quotaErrCache {
			if !exp.After(now) {
				delete(s.quotaErrCache, k)
			}
		}
		if len(s.quotaErrCache) >= 10000 {
			s.quotaErrCache = map[string]time.Time{}
		}
	}
	s.quotaErrCache[key] = time.Now().Add(quotaErrorNegTTL)
}

// ---- 流量门（traffic_gate.py） ----------------------------------------------

const trafficExhaustedMessage = "本月流量已用完：中继和本站文件播放先停了。可以去概览页的流量区购买流量，或用订阅时长换流量；也可以改走直链线路播放（直链不耗本站流量）。"

type trafficCacheEntry struct {
	value   bool
	expires time.Time
}

// userTrafficExhausted 对齐 traffic_gate.user_traffic_exhausted
// （30 秒进程内缓存；异常一律限流且不进缓存——批 8b fail-closed：
// 判定出错时按已用完处理，拒绝播放）。
func (s *Server) userTrafficExhausted(ctx context.Context, userID int64) bool {
	s.s5TrafficMu.Lock()
	if e, ok := s.s5TrafficCache[userID]; ok && time.Now().Before(e.expires) {
		s.s5TrafficMu.Unlock()
		return e.value
	}
	s.s5TrafficMu.Unlock()
	exhausted, ok := s.trafficExhaustedUncached(ctx, userID)
	if !ok {
		return true
	}
	s.s5TrafficMu.Lock()
	if s.s5TrafficCache == nil {
		s.s5TrafficCache = map[int64]trafficCacheEntry{}
	}
	s.s5TrafficCache[userID] = trafficCacheEntry{exhausted, time.Now().Add(30 * time.Second)}
	s.s5TrafficMu.Unlock()
	return exhausted
}

// trafficExhaustedUncached 返回 (结论, 是否可信)；不可信 = 判定异常，
// 按已用完处理（fail-closed，批 8b）：调用方拒绝播放且不进缓存。
// 判定出错时记一条 Error 级结构化日志（含 request_id 与失败原因）。
func (s *Server) trafficExhaustedUncached(ctx context.Context, userID int64) (bool, bool) {
	// 拦截总开关：默认开，只有明确 false/0/no/off 才关。
	raw := s.shared.ExactConfigValue(ctx, "traffic_enforce_enabled", "")
	text := strings.ToLower(strings.TrimSpace(raw))
	if text != "" {
		switch text {
		case "0", "false", "no", "off":
			return false, true
		}
	}
	exhausted, err := s.usageExhausted(ctx, userID)
	if err != nil {
		s.logTrafficGateError(ctx, userID, err)
		return true, false
	}
	return exhausted, true
}

// logTrafficGateError 记门禁判定失败的 Error 日志（fail-closed 的
// 可观测性：无此日志则限流看起来像“无故播不了”）。log 未设时静默
// 跳过——日志绝不许打断一次请求。
func (s *Server) logTrafficGateError(ctx context.Context, userID int64, err error) {
	if s.log == nil {
		return
	}
	args := []any{"user_id", userID, "error", err}
	if rid := httpx.RequestIDFromContext(ctx); rid != "" {
		args = append(args, "request_id", rid)
	}
	s.log.Error("traffic gate decision failed, failing closed", args...)
}

// usageExhausted 对齐 traffic_quota.usage_summary 的 exhausted 结论：
// 团队池口径优先，否则个人口径（套餐权益 monthly_traffic_bytes →
// 配置 traffic_default_monthly_bytes → 未启用）。
func (s *Server) usageExhausted(ctx context.Context, userID int64) (bool, error) {
	team, ok, err := s.eligibleTeamRow(ctx, userID)
	if err != nil {
		return false, err
	}
	if ok {
		quota := team.PlanTrafficBytes
		if quota == nil {
			return false, nil
		}
		start, end := teamPeriod(team, time.Now())
		pool, err := s.teamPoolUserIDs(ctx, team.ID, team.OwnerID)
		if err != nil {
			return false, err
		}
		used, err := s.trafficUsageSum(ctx, pool, start, end)
		if err != nil {
			return false, err
		}
		return used >= *quota, nil
	}
	effUID := userID
	if u := s.userByID(ctx, userID); u != nil {
		effUID = s.effectiveUserID(ctx, u)
	}
	quota, err := s.trafficQuotaBytes(ctx, effUID)
	if err != nil {
		return false, err
	}
	if quota == nil {
		return false, nil
	}
	start, end, err := s.currentTrafficPeriod(ctx, effUID)
	if err != nil {
		return false, err
	}
	used, err := s.trafficUsedBytes(ctx, effUID, start, end)
	if err != nil {
		return false, err
	}
	return used >= *quota, nil
}

// trafficQuotaBytes 对齐 quota_bytes_for（权益声明 → 配置默认 → None）。
// 配额读不到与“未配置配额”是两回事：权益/配置读失败、配置值解析
// 失败都上抛（调用方 fail-closed）；只有两路都确认无配额才回
// (nil, nil)。旧口径把读失败与解析失败都吞成 nil，死库时门禁按
// “无限额”放行（批 10 #239 第 8 项）。
func (s *Server) trafficQuotaBytes(ctx context.Context, userID int64) (*int64, error) {
	if v, ok, err := s.userEntitlement(ctx, userID, "monthly_traffic_bytes"); err != nil {
		return nil, err
	} else if ok {
		return &v, nil
	}
	raw, err := s.shared.ExactConfigValueErr(ctx, "traffic_default_monthly_bytes", "")
	if err != nil {
		return nil, err
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// currentTrafficPeriod 对齐 current_period + period_bounds：锚点＝
// 当前有效订阅 start_date 之日，无订阅回退自然月（锚点 1）。
// 订阅查询出错时返回错误（调用方 fail-closed 限流）；查无订阅
// （pgx.ErrNoRows）不是错，回退锚点 1。
func (s *Server) currentTrafficPeriod(ctx context.Context, userID int64) (time.Time, time.Time, error) {
	anchor := 1
	var startDate *time.Time
	err := s.pool.QueryRow(ctx, `SELECT start_date FROM user_subscriptions
		WHERE user_id=$1 AND status='active' AND end_date > now()
		ORDER BY end_date DESC LIMIT 1`, userID).Scan(&startDate)
	if err != nil && err != pgx.ErrNoRows {
		return time.Time{}, time.Time{}, err
	}
	if err == nil && startDate != nil {
		anchor = startDate.Day()
	}
	start, end := period.Bounds(anchor, time.Now())
	return start, end, nil
}

// periodBounds 是 period.Bounds 的包内别名（批 8b 统一口径；旧实现
// 用 time.Local、与展示口径打架，已删）。保留本别名只因既有用例
// 与 teamPeriod 直接调用它；计算只在 internal/period 一处。
func periodBounds(anchorDay int, ref time.Time) (time.Time, time.Time) {
	return period.Bounds(anchorDay, ref)
}

// dayWindowForPeriod 把上海周期 [start, end) 换算成日键查询窗口
// [fromDay, toDay)。日键只有日期精度、且新旧两代写法并存：
//   - 新写侧（批 10 起）按上海日期写日键：周期内的上海日键恰为
//     [start 日期, end 日期)，窗口全覆盖、不多不少；
//   - 旧写侧按容器 UTC 日期写日键：一次播放 t 的 UTC 日键是 t 所在
//     的 UTC 日期，上海零点 S 对应 UTC 前一日 16:00——只按上海日期
//     查会把北京时间 00:00–08:00 的播放（UTC 日键是前一日）整段
//     漏掉（批 10 #239 第 7 项的 legacy 行正是如此）。
//
// 读侧取两者并集：fromDay = start 的 UTC 日期，toDay = end 前一瞬
// 的 UTC 日期 +1 天（end 若恰为 UTC 零点则 toDay = end 的 UTC 日
// 期）。代价只落在旧行：起止两条边界日的旧 UTC 日键行会被相邻两
// 周期各计一次（日粒度无日内时刻，无法再分；多计方向是 fail-closed，
// 且旧行随时间滑出当前周期窗口后自然消失）。不存在既不丢 legacy
// 行、又不在边界日多计的方案——本函数取“宁可多计边界日、不漏计”
// 这一侧，与测试断言一致。
func dayWindowForPeriod(start, end time.Time) (string, string) {
	fromDay := start.In(time.UTC).Format("2006-01-02")
	toDay := end.In(time.UTC).Add(-time.Nanosecond).AddDate(0, 0, 1).Format("2006-01-02")
	return fromDay, toDay
}

// trafficUsedBytes 对齐个人口径已用：日账 relay+local 合计 − 本周期
// 抵扣（抵扣封顶为毛已用）。日账窗口走 dayWindowForPeriod：上海
// 周期边界换算到日键域，兼容旧 UTC 日键行（批 10 第 7 项）。
// 抵扣行 period_start 仍按周期起点的上海日期匹配（写侧同口径）。
func (s *Server) trafficUsedBytes(ctx context.Context, userID int64, start, end time.Time) (int64, error) {
	fromDay, toDay := dayWindowForPeriod(start, end)
	var gross int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(COALESCE(relay_bytes,0)+COALESCE(local_bytes,0)),0)
		FROM user_traffic_usage_daily WHERE user_id=$1 AND day >= $2 AND day < $3`,
		userID, fromDay, toDay).Scan(&gross)
	if err != nil {
		return 0, err
	}
	var credit int64
	err = s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(COALESCE(bytes_credited,0)),0)
		FROM user_traffic_exchange_logs WHERE user_id=$1 AND period_start = $2`,
		userID, start.Format("2006-01-02")).Scan(&credit)
	if err != nil {
		return 0, err
	}
	applied := credit
	if applied > gross {
		applied = gross
	}
	return gross - applied, nil
}

// trafficUsageSum 团队池口径已用（池内全员日账合计）。日账窗口与
// trafficUsedBytes 同口径（dayWindowForPeriod，兼容旧 UTC 日键行）。
func (s *Server) trafficUsageSum(ctx context.Context, pool []int64, start, end time.Time) (int64, error) {
	if len(pool) == 0 {
		return 0, nil
	}
	fromDay, toDay := dayWindowForPeriod(start, end)
	var used int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(SUM(COALESCE(relay_bytes,0)+COALESCE(local_bytes,0)),0)
		FROM user_traffic_usage_daily WHERE user_id = ANY($1) AND day >= $2 AND day < $3`,
		pool, fromDay, toDay).Scan(&used)
	return used, err
}

// variantNameOf 对齐 traffic_gate._variant_name_of。
func variantNameOf(source map[string]any) string {
	sid, _ := source["Id"].(string)
	if i := strings.LastIndex(sid, ":"); i >= 0 {
		name := strings.TrimSpace(sid[i+1:])
		if _, ok := variantTable[name]; ok {
			return name
		}
	}
	for _, key := range []string{"DirectStreamUrl", "DirectPlayUrl"} {
		url, _ := source[key].(string)
		if strings.Contains(url, "variant=") {
			tail := strings.SplitN(url, "variant=", 2)[1]
			name := strings.TrimSpace(strings.SplitN(tail, "&", 2)[0])
			if _, ok := variantTable[name]; ok {
				return name
			}
		}
	}
	return ""
}

// variantIsMetered 对齐 traffic_gate.variant_is_metered。
func variantIsMetered(name string) bool {
	if name == "" {
		return false
	}
	v, ok := variantTable[name]
	return ok && !v.IsRemote
}

// classifySource 对齐 traffic_gate.classify_source。
func classifySource(source map[string]any) string {
	if name := variantNameOf(source); name != "" {
		if variantIsMetered(name) {
			return "metered"
		}
		return "direct"
	}
	if remote, _ := source["IsRemote"].(bool); remote {
		return "direct"
	}
	if h, ok := source["RequiredHttpHeaders"]; ok && h != nil {
		if hm, ok := h.(map[string]any); ok && len(hm) == 0 {
			// 空 dict 在 Python 里是 falsy → 不算 direct。
		} else {
			return "direct"
		}
	}
	return "unknown"
}

// dropMeteredSources 对齐 traffic_gate.drop_metered_sources。
func dropMeteredSources(sources []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(sources))
	for _, src := range sources {
		if classifySource(src) != "metered" {
			out = append(out, src)
		}
	}
	return out
}

var _ = sync.Mutex{}
