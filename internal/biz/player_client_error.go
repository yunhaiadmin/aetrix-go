package biz

// 网页播放器客户端失败上报（2026-12-30，线 5）+ 播放量测落库
// （2026-12-31，包 A，见 player_gate.go）：同源 POST
// /api/user/player/client-error。
//
// 目的：网页播放器（user_frontend WebPlayerView）在关键失败点（L1
// remux 失败回落、起播超时、15s 停滞看门狗、fatal media error、
// 音频 WASM 解码扩展加载失败）把一条结构化诊断报到服务端，让
// 线上失败有服务端日志可查，不再只散落在用户浏览器控制台。
//
// 口径（legacy 失败事件只打日志；量测事件落 web_player_attempts）：
//   - 鉴权：要求已登录用户。标准路走 Authorization: Bearer <门户
//     access JWT>（与 currentUser 同口径）；sendBeacon 带不了自定义
//     头，允许把同一张 JWT 放在 body.token 里（只用不记，绝不入日志）；
//   - 限流：按 user 每分钟 60 条 + 按 IP 每分钟 120 条（滑动窗口，
//     量测每 attempt 至少 started+终态 2 条，旧 12/30 会把正常
//     切集的 attempt 限掉、污染门槛样本；
//     与仓内 s.limiter 同源）；超限 429 + Retry-After；
//   - 字段白名单 + 长度截断：itemId / mediaSourceId ≤64 字符，
//     pipeline ∈ {remux, softdecode, native, audio_transcode}，
//     event ∈ {remux_fallback, start_timeout, stall_timeout,
//     media_error, wasm_load_fail}（legacy 诊断）∪
//     {attempt_started, success, failure, abandoned, gate_blocked}
//     （量测，必填 attemptId，另收 firstFrameMs/audioOk/frameSource），
//     reason ≤256 字符，elapsedMs
//     夹到 [0, 1h]，appVersion ≤32 字符；未知字段一律忽略；
//     ua 优先取服务端请求头（客户端自带只作缺失兜底，同样截断）；
//     control 字符（含换行/制表符）在落日志前一律压成空格，杜绝日志注入；
//   - legacy 事件只打一条 slog.Warn("player_client_error", ...)
//     并返回 204；量测事件（及带 attemptId 的 legacy 诊断）另
//     幂等落 web_player_attempts 一行（player_gate.go），落库
//     失败回 503 不冒充已记录；
//   - staff 带 {"query":"web_player_gate"} 时回 7 天门槛汇总
//     JSON（最小侵入读取面，口径见 player_gate.go）。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
)

const (
	// playerErrMaxBodyBytes：请求体硬上限（正常载荷几百字节，256 字符
	// 的 reason + 256 字符 ua 也远小于 1 KiB；4 KiB 给足余量）。
	playerErrMaxBodyBytes = 4096
	// playerErrRatePerUser / playerErrRatePerIP：每分钟条数上限。
	playerErrRatePerUser = 60
	playerErrRatePerIP   = 120
	// playerErrRateWindowSec：限流窗口（秒）。
	playerErrRateWindowSec = 60

	playerErrMaxIDRunes      = 64
	playerErrMaxReasonRunes  = 256
	playerErrMaxUARunes      = 256
	playerErrMaxAppVerRunes  = 32
	playerErrMaxElapsedMs    = 3_600_000 // 1 小时，超过夹到这里
	playerErrMaxTokenRunes   = 4096
	playerErrLogMessage      = "player_client_error"
	playerErrInvalidPipeline = "pipeline 不在允许集合内"
	playerErrInvalidEvent    = "event 不在允许集合内"
)

var playerErrPipelines = map[string]bool{
	// unknown 只许量测事件用（attempt_started 时管线未定）；
	// legacy 诊断事件仍须报真实管线，handler 内另行把关。
	"unknown":         true,
	"remux":           true,
	"softdecode":      true,
	"native":          true,
	"audio_transcode": true,
}

var playerErrEvents = map[string]bool{
	"remux_fallback": true,
	"start_timeout":  true,
	"stall_timeout":  true,
	"media_error":    true,
	"wasm_load_fail": true,
}

// hPlayerClientError 是网页播放器客户端失败上报端点。
func (s *Server) hPlayerClientError(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	raw, err := io.ReadAll(io.LimitReader(r.Body, playerErrMaxBodyBytes+1))
	if err != nil {
		writeDetail(w, http.StatusBadRequest, "请求体读取失败")
		return
	}
	if len(raw) == 0 || len(raw) > playerErrMaxBodyBytes {
		writeDetail(w, http.StatusBadRequest, "请求体为空或过大")
		return
	}
	body, ok := playerErrParseBody(raw)
	if !ok {
		writeDetail(w, http.StatusBadRequest, "请求体不是合法的 JSON 对象")
		return
	}

	// —— 鉴权：Authorization 头优先；头缺席时认 body.token（sendBeacon 路） ——
	var user *webUser
	if _, hasHeader := bearerToken(r); hasHeader {
		u, herr := s.currentUser(ctx, r)
		if herr != nil {
			writeDetail(w, herr.Status, herr.Detail)
			return
		}
		user = u
	} else {
		tok, ok := playerErrStringField(body, "token")
		tok = strings.TrimSpace(tok)
		if !ok || tok == "" || len([]rune(tok)) > playerErrMaxTokenRunes {
			writeDetail(w, http.StatusUnauthorized, "未提供认证凭证")
			return
		}
		u, herr := s.playerErrUserFromToken(ctx, tok)
		if herr != nil {
			writeDetail(w, herr.Status, herr.Detail)
			return
		}
		user = u
	}

	// —— 限流：按用户 + 按 IP 双桶（先于字段校验，防刷爆日志） ——
	clientIP := s.authlogClientIP(r)
	if allowed, retry := s.playerErrRateAllow(user.ID, clientIP); !allowed {
		if retry > 0 {
			w.Header().Set("Retry-After", itoa(retry))
		}
		writeDetail(w, http.StatusTooManyRequests, "上报过于频繁，请稍后再试")
		return
	}

	// —— 门槛汇总读取面（staff 专属，口径见 player_gate.go） ——
	if q, qok := playerErrStringField(body, "query"); qok && q == "web_player_gate" {
		s.writePlayerGateSummary(w, r, user)
		return
	}

	// —— 字段白名单 + 截断 ——
	pipeline, ok := playerErrStringField(body, "pipeline")
	if !ok || !playerErrPipelines[pipeline] {
		writeDetail(w, http.StatusBadRequest, playerErrInvalidPipeline)
		return
	}
	event, ok := playerErrStringField(body, "event")
	isAttemptEvent := playerAttemptEvents[event]
	if !ok || (!playerErrEvents[event] && !isAttemptEvent) {
		writeDetail(w, http.StatusBadRequest, playerErrInvalidEvent)
		return
	}
	if pipeline == "unknown" && !isAttemptEvent {
		// unknown 只许量测事件（attempt_started 管线未定）；
		// legacy 诊断必须报真实管线，不许拿 unknown 蒙混。
		writeDetail(w, http.StatusBadRequest, playerErrInvalidPipeline)
		return
	}
	attempt, ok := parsePlayerAttemptFields(body, isAttemptEvent)
	if !ok {
		writeDetail(w, http.StatusBadRequest, "量测字段非法（attemptId/firstFrameMs/audioOk/frameSource/prewarmHit）")
		return
	}
	itemIDRaw, ok := playerErrStringField(body, "itemId")
	if !ok {
		writeDetail(w, http.StatusBadRequest, "itemId 类型非法")
		return
	}
	mediaSourceIDRaw, ok := playerErrStringField(body, "mediaSourceId")
	if !ok {
		writeDetail(w, http.StatusBadRequest, "mediaSourceId 类型非法")
		return
	}
	reasonRaw, ok := playerErrStringField(body, "reason")
	if !ok {
		writeDetail(w, http.StatusBadRequest, "reason 类型非法")
		return
	}
	appVerRaw, ok := playerErrStringField(body, "appVersion")
	if !ok {
		writeDetail(w, http.StatusBadRequest, "appVersion 类型非法")
		return
	}
	elapsedMs, ok := playerErrElapsedField(body, "elapsedMs")
	if !ok {
		writeDetail(w, http.StatusBadRequest, "elapsedMs 类型非法")
		return
	}
	itemID := playerErrClean(itemIDRaw, playerErrMaxIDRunes)
	mediaSourceID := playerErrClean(mediaSourceIDRaw, playerErrMaxIDRunes)
	reason := playerErrClean(reasonRaw, playerErrMaxReasonRunes)
	appVersion := playerErrClean(appVerRaw, playerErrMaxAppVerRunes)
	// ua 优先服务端请求头（不信任客户端超长字符串），头缺失才用 body.ua 兜底。
	uaRaw := strings.TrimSpace(r.Header.Get("User-Agent"))
	if uaRaw == "" {
		if v, okUA := playerErrStringField(body, "ua"); okUA {
			uaRaw = v
		}
	}
	ua := playerErrClean(uaRaw, playerErrMaxUARunes)
	ip := playerErrClean(clientIP, playerErrMaxIDRunes)

	// —— 量测落库：量测事件必落；legacy 带 attemptId 时把诊断
	// 挂到 attempt 行（不改状态）；无 attemptId 的 legacy 维持
	// 只打日志的旧口径。落库失败回 503，不冒充已记录。 ——
	if attempt.AttemptID != "" {
		if s.pool == nil {
			writeDetail(w, http.StatusServiceUnavailable, "量测落库不可用")
			return
		}
		storePipeline := pipeline
		if storePipeline == "unknown" {
			storePipeline = ""
		}
		if err := s.recordPlayerAttempt(ctx, playerAttemptRecord{
			UserID:        user.ID,
			AttemptID:     attempt.AttemptID,
			ItemID:        itemID,
			MediaSourceID: mediaSourceID,
			Pipeline:      storePipeline,
			Event:         event,
			Reason:        reason,
			ElapsedMs:     elapsedMs,
			FirstFrameMs:  attempt.FirstFrameMs,
			AudioOK:       attempt.AudioOK,
			FrameSource:   attempt.FrameSource,
			PrewarmHit:    attempt.PrewarmHit,
			AppVersion:    appVersion,
			UA:            ua,
		}); err != nil {
			log := s.log
			if log == nil {
				log = slog.Default()
			}
			log.Error("player attempt record failed",
				"user_id", user.ID, "attempt_id", attempt.AttemptID,
				"event", event, "error", err)
			writeDetail(w, http.StatusServiceUnavailable, "量测落库失败")
			return
		}
	}

	log := s.log
	if log == nil {
		log = slog.Default()
	}
	// 量测的正常事件（started/success/abandoned/gate）不是故障，
	// 降到 Info 防 Warn 日志被正常播放量淹没；failure 与 legacy
	// 诊断维持 Warn。字段集同旧口径 + attempt_id 串联。
	logFn := log.Warn
	if isAttemptEvent && event != "failure" {
		logFn = log.Info
	}
	logFn(playerErrLogMessage,
		"user_id", user.ID,
		"attempt_id", attempt.AttemptID,
		"item_id", itemID,
		"media_source_id", mediaSourceID,
		"pipeline", pipeline,
		"event", event,
		"reason", reason,
		"elapsed_ms", elapsedMs,
		"ua", ua,
		"app_version", appVersion,
		"ip", ip,
	)
	w.WriteHeader(http.StatusNoContent)
}

// playerErrUserFromToken 与 currentUser 同口径校验一张裸门户 access
// JWT（body.token 的 sendBeacon 路用）：解码 → sub 取用户 → 存在且
// 启用 → 新鲜度/吊销/令牌版本（全部委托 webauth 唯一实现）。
func (s *Server) playerErrUserFromToken(ctx context.Context, token string) (*webUser, *httpError) {
	payload := s.jwtDecode(token, "access")
	if payload == nil {
		return nil, &httpError{Status: 401, Detail: "无效或已过期的凭证"}
	}
	uid, ok := pyIntLoose(payload["sub"])
	if !ok {
		return nil, &httpError{Status: 401, Detail: "无效或已过期的凭证"}
	}
	user, err := s.userByID(ctx, uid)
	if err != nil {
		return nil, &httpError{Status: 401, Detail: "用户不存在"}
	}
	if !user.IsActive {
		return nil, &httpError{Status: 403, Detail: "用户已被禁用"}
	}
	if herr := s.enforceTokenFreshness(ctx, payload, user); herr != nil {
		return nil, herr
	}
	return user, nil
}

// playerErrRateAllow 消耗一次限流额度：用户桶与 IP 桶都放行才通过，
// 任一桶已满即拒并回报 Retry-After 秒数（用户桶满直接拒；用户桶
// 放行后 IP 桶满也会拒，已消耗的用户令牌不回退——更严不漏限）。
func (s *Server) playerErrRateAllow(userID int64, ip string) (bool, int) {
	if s.limiter == nil {
		return true, 0
	}
	userKey := fmt.Sprintf("player_client_error:u:%d", userID)
	if allowed, retry := s.limiter.Check(userKey, playerErrRatePerUser, playerErrRateWindowSec); !allowed {
		return false, retry
	}
	if ip != "" && ip != "unknown" {
		if allowed, retry := s.limiter.Check("player_client_error:ip:"+ip, playerErrRatePerIP, playerErrRateWindowSec); !allowed {
			return false, retry
		}
	}
	return true, 0
}

// playerErrParseBody 解析 JSON 对象请求体：数字保留字面（UseNumber），
// 顶层非对象 / 带尾随垃圾一律判非法。
func playerErrParseBody(raw []byte) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var body map[string]any
	if err := dec.Decode(&body); err != nil || body == nil {
		return nil, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	return body, true
}

// playerErrStringField 取字符串字段：缺省/null → ("", true)；字符串原样；
// 数字字面 → 其文本（itemId 偶有数字形态）；其它类型非法。
func playerErrStringField(body map[string]any, key string) (string, bool) {
	v, ok := body[key]
	if !ok || v == nil {
		return "", true
	}
	switch t := v.(type) {
	case string:
		return t, true
	case json.Number:
		return t.String(), true
	}
	return "", false
}

// playerErrElapsedField 取 elapsedMs：缺省 → 0；数字才认（负数/超大夹到
// [0, 1h] 并四舍五入）；字符串/布尔/对象等非法类型判 400。
func playerErrElapsedField(body map[string]any, key string) (int64, bool) {
	v, ok := body[key]
	if !ok || v == nil {
		return 0, true
	}
	n, isNum := v.(json.Number)
	if !isNum {
		return 0, false
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	if f < 0 {
		f = 0
	}
	if f > playerErrMaxElapsedMs {
		f = playerErrMaxElapsedMs
	}
	return int64(math.Round(f)), true
}

// playerErrClean 日志字段清洗：控制字符（含 \r \n \t、U+2028/U+2029、
// BOM）一律压成空格，按 rune 截断到 maxRunes，去首尾空白。杜绝通过
// 换行/分隔符伪造日志行。
func playerErrClean(s string, maxRunes int) string {
	if s == "" || maxRunes <= 0 {
		return ""
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxRunes {
			break
		}
		if r < 0x20 || r == 0x7f || r == 0x2028 || r == 0x2029 || r == '\ufeff' {
			r = ' '
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}
