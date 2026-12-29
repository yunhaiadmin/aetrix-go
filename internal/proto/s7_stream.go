package proto

// S7 · video_stream 全链编排（api.py video_stream 逐段移植）：
// 快路径 → 两层门 → 路径授权 → 防盗链 → 租约 → 源健康 → 变体
// 解析 → 选路 → 转存门禁/配额 → pace → BYOS 三分支 → 共享中继
// → 挂载直读 → fast302 → _play_target 回落。出字节与计量口径见
// s7_serve（进程内中继 + egress 替换）。

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
	"github.com/yunhaiadmin/aetrix-go/internal/relay"
)

var startRangeRe = regexp.MustCompile(`(?i)^bytes=(\d+)-`)

// isWebRemuxStreamRequest 识别网页 remux 引擎（Phase 1 L1/L2 MSE 播放器）
// 的取流标记：query ?mse=1 / mse=true（不触发 CORS 预检；play_sign 只签
// uid/exp/sign，不校验额外 query 字段，追加它不影响验签）或既有网页
// 播放器头 X-Aetrix-Client: web-player（CORS Allow-Headers 已包含）。
// 命中后 relay 按 Phase 0 收窄策略执行后台预读（窗口 128MB→16MB、
// 并发 4→1），并把请求记为 req_class=small_range；第三方客户端不带
// 标记，行为零变化。识别逻辑收敛在 relay.HasRemuxMarker。
func isWebRemuxStreamRequest(r *http.Request) bool {
	return relay.HasRemuxMarker(r)
}

// isStartRange 对齐 traffic_gate.is_start_range。
func isStartRange(rangeHeader string) bool {
	text := strings.TrimSpace(rangeHeader)
	if text == "" {
		return true
	}
	if m := startRangeRe.FindStringSubmatch(text); m != nil {
		return m[1] == "0"
	}
	if strings.HasPrefix(strings.ToLower(text), "bytes=-") {
		return false
	}
	return true
}

// raiseIfTrafficExhausted 对齐 _raise_if_traffic_exhausted
// （本机文件腿：请求用户本人 id 口径，非归属口径）。
func (s *Server) raiseIfTrafficExhausted(ctx context.Context, userID int64, rangeHeader string) *s7HTTPError {
	if isStartRange(rangeHeader) && s.userTrafficExhausted(ctx, userID) {
		return s7Err(http.StatusForbidden, trafficExhaustedMessage)
	}
	return nil
}

func msPtr(t time.Time) *int {
	v := int(time.Since(t) / time.Millisecond)
	return &v
}

func msVal(t time.Time) *int { return msPtr(t) }

// vsCtx 是 video_stream 一次请求的编排状态。
type vsCtx struct {
	s         *Server
	w         http.ResponseWriter
	r         *http.Request
	ctx       context.Context
	user      *readapi.User
	it        *readapi.Item
	s5it      *s5Item
	tc        *s7TrafficCtx
	start     time.Time
	mediaType string

	requestedVariant string
	fid              string // 原件 drive_file_id
	driveSwitchOn    bool
	playFID          string
	playVariant      *readyVariant
	onUserCopy       bool
	viewerBound      bool
	rotateOnQuota    bool
	personalCopy     bool
	switchAttempted  bool
	written          bool
	fast302OK        bool
	fast302SegStart  time.Time
}

func (vs *vsCtx) noteStart(method, variant, result, errorKind string, segStart time.Time) {
	var uid *int64
	if vs.user != nil {
		uid = &vs.user.ID
	}
	ev := playStartEvent{
		UserID: uid, Method: method, Variant: variant, Result: result,
		ErrorKind: errorKind, TotalMs: msPtr(vs.start),
	}
	if !segStart.IsZero() {
		ev.ResolveMs = msPtr(segStart)
	}
	vs.s.notePlayStartSafe(vs.it, ev)
}

func (vs *vsCtx) fail(e *s7HTTPError) {
	writeS7Error(vs.w, e)
}

func (vs *vsCtx) failGate(ge *gateError) {
	writeS7Error(vs.w, gateToS7(ge))
}

// tryFastpathRelay 对齐 _try_fastpath_relay：命中出流回 true。
func (s *Server) tryFastpathRelay(w http.ResponseWriter, r *http.Request,
	user *readapi.User, it *readapi.Item, variantName string,
	tc *s7TrafficCtx, start time.Time) bool {
	ctx := r.Context()
	desc := s.streamResolveCacheGet(ctx, user.ID, it.GUID, variantName)
	if desc == nil {
		return false
	}
	query := queryMap(r)
	grantOK := false
	if query["sign"] != "" {
		if !s.requestUsesIssuedPlaySign(ctx, query, it.GUID) {
			return false
		}
	} else {
		grantOK = s.hasPlayGrant(ctx, user)
		if !grantOK {
			return false
		}
	}
	if desc.Kind == "drive_sa" && !grantOK {
		if !s.hasPlayGrant(ctx, user) {
			return false
		}
	}
	mediaType := "video/mp4"
	if c := derefStr(it.Container); c != "" {
		mediaType = "video/" + c
	}
	segStart := time.Now()
	var out s7RelayOutcome
	var err error
	switch desc.Kind {
	case "drive_final":
		out, err = s.serveMountRelayProc(ctx, w, r, tc, desc.FinalURL,
			map[string]string{}, mediaType, "", nil, nil)
	case "drive_token":
		out, err = s.serveDriveRelayProc(ctx, w, r, tc, desc.DriveID,
			desc.FileID, mediaType, desc.AccessToken, true, 0)
	case "drive_sa":
		rotate := true
		if desc.RotateOnQuota != nil {
			rotate = *desc.RotateOnQuota
		}
		maxAttempts := 0
		if desc.MaxAttempts != nil {
			maxAttempts = *desc.MaxAttempts
		}
		out, err = s.serveDriveRelayProc(ctx, w, r, tc, desc.DriveID,
			desc.FileID, mediaType, "", rotate, maxAttempts)
	default:
		return false
	}
	if err != nil {
		s.streamResolveCacheInvalidate(ctx, user.ID, it.GUID, variantName)
		return false
	}
	result := "ok"
	errorKind := ""
	if out.Status >= 400 {
		result = "error"
		errorKind = "upstream_" + itoa(out.Status)
	}
	s.notePlayStartSafe(it, playStartEvent{
		UserID: &user.ID, Method: "relay", Variant: variantName,
		Result: result, ErrorKind: errorKind,
		ResolveMs: msPtr(segStart), TotalMs: msPtr(start),
	})
	s.noteWatchActivity(r, user, it, out.Status)
	return true
}

// mountTargetDirectEligible 判断挂载源解析出的 target 能否让客户端
// 直接 302 跳过去：必须是公网可达的 http(s) 地址，且不依赖只有服务端
// 才拿得到的请求头（Authorization/Cookie/Referer 等私有头）。rclone rc
// 模式返回的 host.docker.internal:5574 这类内网地址、带鉴权头的目标
// 均不满足，交回服务器中继出字节（serveMountRelayProc）。
func mountTargetDirectEligible(t playTarget) bool {
	if t.Kind != "url" {
		return false
	}
	for k := range t.Headers {
		if !strings.EqualFold(k, "User-Agent") {
			return false
		}
	}
	u, err := url.Parse(strings.TrimSpace(t.Value))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Hostname() == "" || u.User != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "localhost" || host == "host.docker.internal" ||
		strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".localhost") || !strings.Contains(host, ".") {
		return false
	}
	if isPrivateHost(host) {
		return false
	}
	return true
}

// mountDirectRedirectURL 给出 mount_direct 的 302 目标：挂载解析出的
// 目标本身公网可直连就用它；否则（如线上两个 rclone 挂载的 rc_url
// 都是 host.docker.internal:5574 内网地址，第三方在外网够不着）
// 条目有 Drive fid 时改跳 Drive usercontent 公网直链——全库 mount
// 条目均带 drive_file_id，这是第三方真走 302 的路径。两者皆无回
// 空串，调用方回落挂载中继出字节（网页软解的 mount_relay 不受影响）。
func mountDirectRedirectURL(t playTarget, fid string) string {
	if mountTargetDirectEligible(t) {
		return t.Value
	}
	if fid = strings.TrimSpace(fid); fid != "" {
		return driveUsercontentDownloadURL(fid)
	}
	return ""
}

// isByosPath 对齐 byos_scan.is_byos_path。
func isByosPath(p string) bool {
	return strings.HasPrefix(strings.TrimSpace(p), "byos://")
}

func asMountServingUnavailable(err error, target **mountServingUnavailable) bool {
	return errors.As(err, target)
}

// videoStream 是全链主体（user/item 已由入口鉴权与可见性校验）。
func (s *Server) videoStream(w http.ResponseWriter, r *http.Request,
	user *readapi.User, it *readapi.Item) {
	ctx := r.Context()
	start := time.Now()
	// 流量计量上下文（归属用户 + 入口 host + Range）。
	attr := s.usageAttributionUserID(ctx, user)
	var attrPtr *int64
	if attr > 0 {
		attrPtr = &attr
	}
	tc := &s7TrafficCtx{
		UserID:    attrPtr,
		EntryHost: s.requestEntryHost(r),
		Range:     r.Header.Get("Range"),
	}
	vs := &vsCtx{
		s: s, w: w, r: r, ctx: ctx, user: user, it: it,
		s5it: s5ItemOf(it), tc: tc, start: start,
		rotateOnQuota: true,
	}
	query := queryMap(r)

	// 续段快速通道。
	if variantName, mismatch := parseRequestedVariant(query); variantName != "" && !mismatch {
		if s.tryFastpathRelay(w, r, user, it, variantName, tc, start) {
			return
		}
	}

	// 付费墙（第一层）。
	if ge := s.ensurePlaybackAllowedReq(ctx, r, user); ge != nil {
		vs.failGate(ge)
		return
	}
	// 资格门（第二层）：403 旁路记 gate_reject 事件后原样抛。
	if ge := s.ensureBindingPlaybackAllowedForItem(ctx, user, query, it.GUID); ge != nil {
		if ge.Status == 403 {
			s.notePlayAccessFull(ctx, &user.ID, &it.ID,
				"video_stream", "gate_reject", "denied", ge.Detail, nil)
		}
		vs.failGate(ge)
		return
	}
	// 三层路径授权。
	if reason := s.checkPathAccess(ctx, &user.ID, it); reason != "" {
		vs.fail(s7Err(403, reason))
		return
	}
	// 防盗链 Referer。
	if herr := s.checkReferer(ctx, r); herr != nil {
		vs.fail(herr)
		return
	}
	// 同时播放租约。
	if herr := s.enforceStreamLimit(ctx, r, user, it, it.GUID); herr != nil {
		vs.fail(herr)
		return
	}
	// 源健康隐藏。
	if !s.itemSourceAvailable(ctx, vs.s5it) {
		vs.fail(s7Err(503, "库源健康表已隐藏该源，暂时不可播"))
		return
	}
	// 变体解析。
	if _, mismatch := parseRequestedVariant(query); mismatch {
		vs.fail(s7Err(404, "播放变体不存在：variant 与 MediaSourceId 不一致"))
		return
	}
	if name, _ := parseRequestedVariant(query); name != "" {
		avail := s.availableVariantNames(ctx, it, user)
		resolved, code := resolveRequestedVariant(query, avail)
		if code == 404 {
			vs.fail(s7Err(404, "播放变体不存在"))
			return
		}
		if code == 409 {
			vs.fail(s7Err(409, "播放变体当前不可用，请选择其他变体"))
			return
		}
		vs.requestedVariant = resolved
	}
	// 媒体类型：只认原始 container 列（api.py:7740），不做
	// 扩展名推导（推导只用于裸流后缀判定）。
	vs.mediaType = "video/mp4"
	if c := derefStr(it.Container); c != "" {
		vs.mediaType = "video/" + c
	}
	vs.fid = strings.TrimSpace(derefStr(it.DriveFileID))
	vs.driveSwitchOn = vs.fid != "" && s.driveDirectEnabled(ctx)
	vs.playFID = vs.fid

	// 选路：交付计划 → resolve_play_file_id。
	if vs.fid != "" {
		if pf, pv := s.planReadyLeg(ctx, it, user); pv != nil {
			vs.playFID, vs.playVariant = pf, pv
		} else {
			vs.playFID, vs.playVariant = s.resolvePlayFileID(ctx, user.ID, vs.s5it)
		}
		var detail map[string]any
		result := "miss"
		if vs.playVariant != nil {
			result = "hit"
			detail = map[string]any{
				"variant_id":  vs.playVariant.ID,
				"owner_scope": vs.playVariant.OwnerScope,
			}
		}
		s.notePlayAccessFull(ctx, &user.ID, &it.ID,
			"video_stream", "copy_resolve", result, "", detail)
	}

	// 转存门禁段（显式 BYOS 三变体跳过）。
	if vs.requestedVariant != variantByosDriveRelay &&
		vs.requestedVariant != variantByos115Direct &&
		vs.requestedVariant != variantByosDriveDirect {
		if !vs.transferGateSegment() {
			return
		}
	}

	// pace（共享 Drive 起播限速）。
	vs.personalCopy = vs.playVariant != nil && vs.playVariant.OwnerScope == "user"
	if isSharedDriveStart(it, vs.requestedVariant, vs.playVariant) {
		paceFID := vs.playFID
		if paceFID == "" {
			paceFID = vs.fid
		}
		if herr := s.admitSharedStart(ctx, user, paceFID); herr != nil {
			vs.fail(herr)
			return
		}
	}

	// 显式变体分支。
	switch vs.requestedVariant {
	case variantByosDriveDirect:
		vs.byosDriveDirect()
		return
	case variantByosDriveRelay:
		vs.byosDriveRelay()
		return
	case variantUsercopyRelay:
		vs.usercopyRelay()
		return
	}

	// byos:// 路径中继（无变体 / drive_relay 变体）。
	if isByosPath(derefStr(it.FilePath)) && s.driveRelayEnabled(ctx) &&
		(vs.requestedVariant == "" || vs.requestedVariant == variantDriveRelay) {
		vs.byosPathRelay()
		return
	}

	// 共享 Drive 中继块。
	if vs.driveSwitchOn && s.driveRelayEnabled(ctx) &&
		(vs.requestedVariant == "" || vs.requestedVariant == variantDriveRelay) {
		if vs.sharedDriveRelay() {
			return
		}
		// sharedDriveRelay 内部已写出响应或错误时回 true；
		// 回 false 表示跳过中继落 fast302（换线首选直链）。
		if vs.written {
			return
		}
	}

	// 挂载直读（仅无变体且未解析到转存变体）。
	if vs.requestedVariant == "" && vs.playVariant == nil {
		localPath, uerr := s.resolveLocalFile(ctx, it)
		if uerr != nil {
			var unavail *mountServingUnavailable
			if asMountServingUnavailable(uerr, &unavail) {
				vs.fail(s7Err(503, unavail.msg))
				return
			}
			vs.fail(s7Err(503, uerr.Error()))
			return
		}
		if localPath != "" {
			if herr := s.raiseIfTrafficExhausted(ctx, user.ID, tc.Range); herr != nil {
				vs.fail(herr)
				return
			}
			s.serveFile(w, r, localPath, vs.mediaType,
				cacheControlFor(r.URL.Path), tc)
			return
		}
	}

	// 非 Drive 副本护栏。
	if isNonDriveVariant(vs.playVariant) && vs.requestedVariant != variantByos115Direct {
		vs.fail(s7Err(409, "播放副本不在谷歌盘，已拦截串线取流"))
		return
	}

	// fast302（Drive 直链 + 存在性校验）。
	if vs.driveSwitchOn {
		if !vs.fast302() {
			return
		}
	}
	if vs.switchAttempted && !vs.fast302OK {
		s.notePlayAccessFull(ctx, &user.ID, &it.ID,
			"video_stream", "switch_failed", "error",
			"换线后直链不可定位（挂载不可定位）",
			map[string]any{"from": "drive_relay", "to": "drive_direct"})
		vs.fail(s7Err(409, "变体切换后仍失败（drive_relay→drive_direct）：挂载不可定位"))
		return
	}
	if vs.requestedVariant == variantDriveDirect && !vs.fast302OK {
		vs.fail(s7Err(409, "播放变体当前不可用：drive_direct"))
		return
	}
	if vs.fast302OK {
		// drive_direct（driveSwitchOn）路径走的是存在性校验与换线状态机，
		// 不共用 mount_direct 的 usercontent 轻探测（见 s7_drive_probe.go
		// 文件头「边界」）；线上 drive_direct_play_enabled=false 时挂载
		// 条目不会走到这里。
		if vs.redirect302(driveUsercontentDownloadURL(vs.playFID)) {
			vs.noteStart("direct_302", variantDriveDirect, "ok", "", vs.fast302SegStart)
		} else {
			vs.noteStart("direct_302", variantDriveDirect, "error", stream302ErrorCode, time.Time{})
		}
		return
	}

	// _play_target 回落 + 变体不变量。
	var streamUserID *int64
	if user != nil {
		streamUserID = &user.ID
	}
	target, ge := s.playTargetFor(ctx, streamUserID, it, vs.requestedVariant)
	if ge != nil {
		vs.failGate(ge)
		return
	}
	if vs.requestedVariant != "" && vs.requestedVariant != variantMountRelay &&
		vs.requestedVariant != variantMountDirect &&
		vs.requestedVariant != variantLocalFile {
		vs.fail(s7Err(409, "播放变体当前不可用"))
		return
	}
	if vs.requestedVariant == variantMountRelay && target.Kind != "url" {
		vs.fail(s7Err(409, "播放变体当前不可用：mount_relay"))
		return
	}
	if vs.requestedVariant == variantMountDirect && target.Kind != "url" {
		vs.fail(s7Err(409, "播放变体当前不可用：mount_direct"))
		return
	}
	if vs.requestedVariant == variantLocalFile && target.Kind == "url" {
		vs.fail(s7Err(409, "播放变体当前不可用：local_file"))
		return
	}
	if target.Kind == "url" {
		if vs.driveSwitchOn {
			vs.redirect302(driveUsercontentDownloadURL(vs.playFID))
			return
		}
		// maybe_direct_url：现行 get_strategy 恒 relay → 恒空（见
		// s7_target 注释），此处不设分支。
		if isMountPath(derefStr(it.FilePath)) {
			// 挂载直链（mount_direct）：开关开启时，显式 mount_direct 或
			// 无变体默认主线都先试 302。目标公网可直连就跳目标本身；
			// 线上 rclone rc 目标是 host.docker.internal 内网地址、第三方
			// 够不着，改跳 Drive usercontent 公网直链（见
			// mountDirectRedirectURL）；无 fid 才回落挂载中继出字节。
			// 115/yun139 活 API 换链未移植（s7_target_115.go /
			// s7_target_139.go），在 resolve 阶段即报错，不会走到这里。
			wantDirect := s.mountDirectPlayEnabled(ctx) &&
				(vs.requestedVariant == variantMountDirect || vs.requestedVariant == "")
			if wantDirect {
				// 目标是 Drive usercontent 公网直链时，302 前先经轻探测
				// （正负缓存 + singleflight）确认该 fid 真能免登录拉流：
				// 未公开/登录墙/HTML 拦截页回落下面的挂载中继出字节，
				// 不再盲跳把客户端送进 Google 登录页无限转圈（见
				// s7_drive_probe.go）。
				if redirectURL := mountDirectRedirectURL(target, vs.fid); redirectURL != "" &&
					vs.mountDirectProbeAllows(redirectURL) {
					vs.redirect302(redirectURL)
					return
				}
			}
			hotIdentity := ""
			if fid := derefStr(it.DriveFileID); strings.TrimSpace(fid) != "" {
				hotIdentity = "mount:" + strings.TrimSpace(fid)
			}
			out, err := s.serveMountRelayProc(ctx, w, r, tc, target.Value,
				target.Headers, vs.mediaType, hotIdentity, nil, nil, target.resolveMS)
			if err != nil {
				vs.fail(relayErrToS7(err))
				return
			}
			s.noteWatchActivity(r, user, it, out.Status)
			return
		}
		vs.fail(s7Err(410, "relay removed"))
		return
	}
	// kind=local。
	if herr := s.raiseIfTrafficExhausted(ctx, user.ID, tc.Range); herr != nil {
		vs.fail(herr)
		return
	}
	status := s.serveFile(w, r, target.Value, vs.mediaType,
		cacheControlFor(r.URL.Path), tc)
	s.noteWatchActivity(r, user, it, status)
}

// transferGateSegment 是转存门禁段：回 false 表示响应已写出。
func (vs *vsCtx) transferGateSegment() bool {
	s := vs.s
	ctx := vs.ctx
	user := vs.user
	playSignConsume := s.requestUsesIssuedPlaySign(ctx, queryMap(vs.r), vs.it.GUID)
	gate := s.ensureUserCopyGate(ctx, vs.s5it, &user.ID, playSignConsume)
	if gate.Verdict == "preparing" {
		gate = s.maybeRunPlayInline(gate)
	}
	if gate.Verdict == "preparing" {
		gate = s.waitForTransferReady(ctx, gate, func() transferVerdict {
			return s.ensureUserCopyGate(ctx, vs.s5it, &user.ID, playSignConsume)
		})
	}
	if ge := raiseForTransferGate(gate.Verdict, gate.Detail); ge != nil {
		vs.failGate(ge)
		return false
	}
	vs.playFID, vs.playVariant = preferUserVariant(gate, vs.playFID, vs.playVariant)
	vs.onUserCopy = vs.playVariant != nil && vs.playVariant.OwnerScope == "user"

	// 本人 Drive 副本配额探测链。
	quotaCached := false
	quotaVerdict := ""
	var probeDetail map[string]string
	if vs.onUserCopy && vs.playFID != "" && isUserDriveCopyVariant(vs.playVariant) {
		quotaCached = s.usercopyQuotaProbeCached(ctx, user.ID, vs.playFID)
		quotaVerdict = s.probeUserCopyQuotaDecision(ctx, user.ID, vs.playFID)
	}
	_ = quotaCached
	probeDetail = s.usercopyQuotaProbeDetail(ctx, user.ID, vs.playFID)
	quotaPage := probeDetail["page"] == "quota"
	if quotaVerdict == "quota" || quotaVerdict == "interstitial" || quotaPage {
		divert := quotaVerdict == "quota" || usercopyQuotaDivert(probeDetail)
		if divert {
			if vs.usercopyQuotaRelayAttempt() {
				return false // 已出流
			}
			signalVerdict := quotaVerdict
			if quotaVerdict == "quota" || quotaPage {
				signalVerdict = "quota"
			}
			blockDetail := usercopyInterstitialDetail
			blockKind := "usercopy_interstitial"
			if signalVerdict == "quota" {
				blockDetail = usercopyQuotaDetail
				blockKind = "usercopy_quota"
			}
			vs.noteStart("direct_302", variantDriveDirect, "error", blockKind, time.Time{})
			vs.fail(s7Err(409, blockDetail))
			return false
		}
	}
	// 本人副本之外才查绑定（共享原件轮换口径）。
	if !vs.onUserCopy && vs.fid != "" {
		vs.viewerBound = s.hasActiveBindingAny(ctx, user)
		if vs.viewerBound {
			vs.rotateOnQuota = false
		}
	}
	if boundSharedPlayBlocked(gate, vs.viewerBound, vs.playVariant) {
		vs.fail(s7Err(409, sharedBlockedDetail))
		return false
	}
	return true
}

// usercopyQuotaRelayAttempt 对齐 _usercopy_quota_relay_attempt：
// 成功出流回 true；任何失败回 false（回现行 quota 口径）。
func (vs *vsCtx) usercopyQuotaRelayAttempt() bool {
	s := vs.s
	ctx := vs.ctx
	if !s.usercopyQuotaRelayFallbackEnabled(ctx) {
		return false
	}
	token, err := s.getTokenForUser(ctx, vs.user.ID)
	if err != nil || token == "" {
		return false
	}
	driveID := ""
	if vs.playVariant != nil {
		driveID = vs.playVariant.VariantDriveID
	}
	if driveID == "" {
		driveID = "userdrive:" + itoa(int(vs.user.ID))
	}
	// 描述符先行落存（drive_token）。
	s.storeStreamResolve(ctx, vs.r, vs.user, vs.it.GUID,
		variantByosDriveRelay, driveID, vs.playFID, "", token, nil, nil)
	out, rerr := s.serveDriveRelayProc(ctx, vs.w, vs.r, vs.tc, driveID,
		vs.playFID, vs.mediaType, token, true, 0)
	if rerr != nil {
		vs.noteStart("relay", variantByosDriveRelay, "error",
			"usercopy_quota_relay_"+itoa(relayErrToS7(rerr).Status), time.Time{})
		return false
	}
	vs.noteStart("relay", variantByosDriveRelay, "ok", "", time.Time{})
	s.noteWatchActivity(vs.r, vs.user, vs.it, out.Status)
	if out.Status < 400 {
		s.storeStreamResolve(ctx, vs.r, vs.user, vs.it.GUID,
			variantByosDriveRelay, driveID, vs.playFID, out.FinalURL,
			token, nil, nil)
	}
	return true
}

// byosBindingCheck 是 BYOS 三分支共同的绑定行校验：回 (id, row,
// err)；err 非 nil 表示已可直接写出。
func (vs *vsCtx) byosBindingCheck(suffix, suffix403 string) (int64, *byosBinding, *s7HTTPError) {
	bid, row := vs.s.byosBindingRow(vs.ctx, derefStr(vs.it.FilePath))
	if bid == nil {
		return 0, nil, s7Err(409, "BYOS 路径无法解析绑定：byos://<绑定 id> 格式错误")
	}
	if row == nil {
		return *bid, nil, s7Err(409, "BYOS Drive 绑定不存在，无法"+suffix)
	}
	if row.UserID != vs.user.ID {
		return *bid, row, s7Err(403, "BYOS 绑定不属于当前用户，无法"+suffix403)
	}
	return *bid, row, nil
}

func (vs *vsCtx) byosProviderStatusCheck(row *byosBinding, direct bool) *s7HTTPError {
	if row.Provider != "drive" {
		if direct {
			return s7Err(409, "BYOS 直链只支持 Drive 绑定，其他 provider 暂不支持")
		}
		return s7Err(409, "BYOS 中继只支持 Drive 绑定：pan115 请走 byos115_direct 变体，其他 provider 暂不支持")
	}
	if row.Status != "active" {
		return s7Err(409, "BYOS Drive 绑定当前不可用（状态："+row.Status+"），请重新绑定后再播")
	}
	return nil
}

// byosDriveDirect 对齐 BYOS_DRIVE_DIRECT 显式变体分支。
func (vs *vsCtx) byosDriveDirect() {
	s := vs.s
	ctx := vs.ctx
	segStart := time.Now()
	if !s.byosDirectGrayEnabled(ctx) {
		vs.fail(s7Err(409, "播放变体当前不可用：byos_drive_direct（灰度开关关着）"))
		return
	}
	_, row, herr := vs.byosBindingCheck("下发直链", "下发直链")
	if herr != nil {
		vs.fail(herr)
		return
	}
	if herr := vs.byosProviderStatusCheck(row, true); herr != nil {
		vs.fail(herr)
		return
	}
	if vs.fid == "" {
		vs.fail(s7Err(409, "BYOS Drive 条目缺少 drive_file_id，无法下发直链"))
		return
	}
	if !s.ensureUserCopyPublic(ctx, vs.user.ID, vs.fid) {
		vs.noteStart("direct_302", variantByosDriveDirect, "error",
			"byos_direct_ensure_failed", segStart)
		vs.fail(s7Err(503, "BYOS Drive 直链准备失败：文件公开授权未完成，请改选「我的 Drive 中继」或稍后重试"))
		return
	}
	if !vs.redirect302(driveUsercontentDownloadURL(vs.fid)) {
		vs.noteStart("direct_302", variantByosDriveDirect, "error", stream302ErrorCode, segStart)
		return
	}
	vs.noteStart("direct_302", variantByosDriveDirect, "ok", "", segStart)
}

// byosTokenOrFail 取绑定令牌并按 BYOS 口径加工错误：成功回
// token；失败已写出响应回 ""。
func (vs *vsCtx) byosTokenOrFail(row *byosBinding, variant string, segStart time.Time) string {
	token, err := vs.s.getBindingDriveAccessToken(vs.ctx, row)
	if err == nil {
		return token
	}
	if oe, ok := err.(*driveOAuthError); ok {
		vs.noteStart("relay", variant, "error", "byos_token_"+oe.Kind, segStart)
		vs.fail(s7Err(503, byosTokenErrorDetail(oe)))
		return ""
	}
	// BindingError（父类）穿透 500。
	vs.fail(s7InternalError())
	return ""
}

// byosDriveRelay 对齐 BYOS_DRIVE_RELAY 显式变体分支。
func (vs *vsCtx) byosDriveRelay() {
	s := vs.s
	ctx := vs.ctx
	segStart := time.Now()
	bid, row, herr := vs.byosBindingCheck("用用户令牌中继", "用他人令牌中继")
	if herr != nil {
		vs.fail(herr)
		return
	}
	if herr := vs.byosProviderStatusCheck(row, false); herr != nil {
		vs.fail(herr)
		return
	}
	if vs.fid == "" {
		vs.fail(s7Err(409, "BYOS Drive 条目缺少 drive_file_id，无法中继"))
		return
	}
	if !s.driveRelayEnabled(ctx) {
		vs.fail(s7Err(409, "播放变体当前不可用：byos_drive_relay（中继开关关着）"))
		return
	}
	token := vs.byosTokenOrFail(row, variantByosDriveRelay, segStart)
	if token == "" {
		return
	}
	driveID := "byos:" + itoa(int(bid))
	s.storeStreamResolve(ctx, vs.r, vs.user, vs.it.GUID,
		variantByosDriveRelay, driveID, vs.fid, "", token, nil, nil)
	out, err := s.serveDriveRelayProc(ctx, vs.w, vs.r, vs.tc, driveID,
		vs.fid, vs.mediaType, token, true, 0)
	if err != nil {
		he := relayErrToS7(err)
		vs.noteStart("relay", variantByosDriveRelay, "error",
			"upstream_"+itoa(he.Status), segStart)
		vs.fail(he)
		return
	}
	result, kind := "ok", ""
	if out.Status >= 400 {
		result, kind = "error", "upstream_"+itoa(out.Status)
	}
	vs.noteStart2("relay", variantByosDriveRelay, result, kind, segStart)
	s.noteWatchActivity(vs.r, vs.user, vs.it, out.Status)
	if out.Status < 400 {
		s.storeStreamResolve(ctx, vs.r, vs.user, vs.it.GUID,
			variantByosDriveRelay, driveID, vs.fid, out.FinalURL,
			token, nil, nil)
	}
}

func (vs *vsCtx) noteStart2(method, variant, result, kind string, segStart time.Time) {
	ev := playStartEvent{
		UserID: &vs.user.ID, Method: method, Variant: variant,
		Result: result, ErrorKind: kind, TotalMs: msPtr(vs.start),
		ResolveMs: msPtr(segStart),
	}
	vs.s.notePlayStartSafe(vs.it, ev)
}

// usercopyRelay 对齐 USERCOPY_RELAY 显式变体分支。
func (vs *vsCtx) usercopyRelay() {
	s := vs.s
	ctx := vs.ctx
	segStart := time.Now()
	if !vs.onUserCopy || vs.playFID == "" || !isUserDriveCopyVariant(vs.playVariant) {
		vs.noteStart("relay", variantUsercopyRelay, "error", "no_user_drive_copy", time.Time{})
		vs.fail(s7Err(409, "播放变体当前不可用：usercopy_relay（无本人 Drive 副本）"))
		return
	}
	token, err := s.getTokenForUser(ctx, vs.user.ID)
	if err != nil {
		vs.noteStart("relay", variantUsercopyRelay, "error", "drive_oauth_error", time.Time{})
		vs.fail(s7Err(503, "Drive 授权不可用，暂时无法播放"))
		return
	}
	driveID := vs.playVariant.VariantDriveID
	s.storeStreamResolve(ctx, vs.r, vs.user, vs.it.GUID,
		variantUsercopyRelay, driveID, vs.playFID, "", token, nil, nil)
	out, rerr := s.serveDriveRelayProc(ctx, vs.w, vs.r, vs.tc, driveID,
		vs.playFID, vs.mediaType, token, true, 0)
	if rerr != nil {
		he := relayErrToS7(rerr)
		vs.noteStart2("relay", variantUsercopyRelay, "error",
			"upstream_"+itoa(he.Status), segStart)
		vs.fail(he)
		return
	}
	result, kind := "ok", ""
	if out.Status >= 400 {
		result, kind = "error", "upstream_"+itoa(out.Status)
	}
	vs.noteStart2("relay", variantUsercopyRelay, result, kind, segStart)
	s.noteWatchActivity(vs.r, vs.user, vs.it, out.Status)
	if out.Status < 400 {
		s.storeStreamResolve(ctx, vs.r, vs.user, vs.it.GUID,
			variantUsercopyRelay, driveID, vs.playFID, out.FinalURL,
			token, nil, nil)
	}
}

// byosPathRelay 对齐 byos:// 路径中继分支（DRIVE_RELAY 描述符口径）。
func (vs *vsCtx) byosPathRelay() {
	s := vs.s
	ctx := vs.ctx
	segStart := time.Now()
	bid, row, herr := vs.byosBindingCheck("用用户令牌中继", "用他人令牌中继")
	if herr != nil {
		vs.fail(herr)
		return
	}
	if herr := vs.byosProviderStatusCheck(row, false); herr != nil {
		vs.fail(herr)
		return
	}
	if vs.fid == "" {
		vs.fail(s7Err(409, "BYOS Drive 条目缺少 drive_file_id，无法中继"))
		return
	}
	token := vs.byosTokenOrFail(row, variantDriveRelay, segStart)
	if token == "" {
		return
	}
	driveID := "byos:" + itoa(int(bid))
	s.storeStreamResolve(ctx, vs.r, vs.user, vs.it.GUID,
		variantDriveRelay, driveID, vs.fid, "", token, nil, nil)
	out, err := s.serveDriveRelayProc(ctx, vs.w, vs.r, vs.tc, driveID,
		vs.fid, vs.mediaType, token, true, 0)
	if err != nil {
		he := relayErrToS7(err)
		vs.noteStart2("relay", variantDriveRelay, "error",
			"upstream_"+itoa(he.Status), segStart)
		vs.fail(he)
		return
	}
	result, kind := "ok", ""
	if out.Status >= 400 {
		result, kind = "error", "upstream_"+itoa(out.Status)
	}
	vs.noteStart2("relay", variantDriveRelay, result, kind, segStart)
	s.noteWatchActivity(vs.r, vs.user, vs.it, out.Status)
	if out.Status < 400 {
		s.storeStreamResolve(ctx, vs.r, vs.user, vs.it.GUID,
			variantDriveRelay, driveID, vs.fid, out.FinalURL,
			token, nil, nil)
	}
}

// sharedDriveRelay 对齐共享 Drive 中继块：回 true 表示已出流
// （响应完成）；回 false 表示未出流（跳过中继或已写错误——以
// vs.written 区分）。
func (vs *vsCtx) sharedDriveRelay() bool {
	s := vs.s
	ctx := vs.ctx
	if isNonDriveVariant(vs.playVariant) {
		vs.fail(s7Err(409, "播放副本不在谷歌盘，已拦截串线取流"))
		vs.written = true
		return true
	}
	segStart := time.Now()
	relayDriveID := ""
	if vs.playVariant != nil && vs.playVariant.VariantDriveID != "" {
		relayDriveID = vs.playVariant.VariantDriveID
	} else {
		relayDriveID = s.driveMountIDForItem(ctx, vs.s5it)
	}
	if vs.requestedVariant == variantDriveRelay && relayDriveID == "" {
		vs.fail(s7Err(409, "播放变体当前不可用：drive_relay"))
		vs.written = true
		return true
	}
	if relayDriveID == "" {
		return false
	}
	// 阶段 6 换线首选（仅无变体）。
	if vs.requestedVariant == "" {
		first, _ := s.driveRouteChoice(ctx)
		if first == "" {
			vs.noteStart("relay", variantDriveRelay, "error",
				"all_variants_unavailable", segStart)
			vs.fail(s7Err(409, "播放变体均不可用：drive_relay、drive_direct（可用性表）"))
			vs.written = true
			return true
		}
		if first != variantDriveRelay {
			vs.switchAttempted = true
			return false // 跳过中继落 fast302
		}
	}
	maxAttempts := s.driveRelaySAFailoverMaxAttempts(ctx)
	out, err := s.serveDriveRelayProc(ctx, vs.w, vs.r, vs.tc, relayDriveID,
		vs.playFID, vs.mediaType, "", vs.rotateOnQuota, maxAttempts)
	if err != nil {
		// 额度页。
		var quotaErr *relay.QuotaPageError
		if isQuotaPageErr(err, &quotaErr) {
			return vs.quotaPageFlow(segStart, relayDriveID, maxAttempts)
		}
		he := relayErrToS7(err)
		// 已知 quota HTTP → pace 转存要求。
		if isKnownDriveQuotaHTTP(he.Status, he.Detail) {
			if forced := s.paceTransferRequired(ctx, vs.personalCopy); forced != nil {
				vs.fail(forced)
				vs.written = true
				return true
			}
		}
		// 换线（仅无变体 + {502,403}）。
		if vs.requestedVariant == "" &&
			(he.Status == 502 || he.Status == 403) {
			kind := "upstream_502"
			if he.Status == 403 {
				kind = "upstream_403_after_rotation"
			}
			vs.noteStart("relay", variantDriveRelay, "error", kind, segStart)
			_, avail := s.driveRouteChoice(ctx)
			directAvail := false
			for _, n := range avail {
				if n == variantDriveDirect {
					directAvail = true
				}
			}
			if !directAvail {
				vs.fail(s7Err(409, "变体切换失败：drive_relay 上游不可用（"+
					itoa(he.Status)+"），且 drive_direct 在可用性表中不可用"))
				vs.written = true
				return true
			}
			vs.switchAttempted = true
			return false // 落 fast302
		}
		vs.fail(he)
		vs.written = true
		return true
	}
	// 成功出流（含上游 <400 的全部状态）。
	result, kind := "ok", ""
	if out.Status >= 400 {
		result, kind = "error", "upstream_"+itoa(out.Status)
	}
	vs.noteStart2("relay", variantDriveRelay, result, kind, segStart)
	if out.Status == 404 && vs.onUserCopy && isUserDriveCopyVariant(vs.playVariant) {
		rec := s.reconcileDeadDriveCopy(ctx, vs.it, vs.user, vs.playVariant)
		switch rec["action"] {
		case "healed":
			vs.fail(s7Err(409, "Drive 副本权限已恢复，正在生效中，请稍后重试"))
		case "throttled":
			vs.fail(s7Err(409, "Drive 副本已失效，重新转存已达 24 小时上限，请稍后重试"))
		case "rebuilding":
			vs.fail(s7Err(409, "Drive 副本已失效，正在重新转存到你的绑定盘，转存完成后可播"))
		default:
			vs.fail(s7Err(503, "Drive 副本已失效且暂时无法重建，请稍后重试或重新绑定网盘后重试"))
		}
		vs.written = true
		return true
	}
	s.noteWatchActivity(vs.r, vs.user, vs.it, out.Status)
	if out.Status < 400 {
		rotate := vs.rotateOnQuota
		ma := maxAttempts
		s.storeStreamResolve(ctx, vs.r, vs.user, vs.it.GUID,
			variantDriveRelay, relayDriveID, vs.playFID, out.FinalURL,
			"", &rotate, &ma)
	}
	vs.written = true
	return true
}

// quotaPageFlow 对齐共享中继块的 QuotaPageError 分支。
func (vs *vsCtx) quotaPageFlow(segStart time.Time, relayDriveID string, maxAttempts int) bool {
	s := vs.s
	ctx := vs.ctx
	origDriveID := s.driveMountIDForItem(ctx, vs.s5it)
	sig := s.noteQuotaSignal(ctx, vs.it, vs.user, vs.playVariant, origDriveID)
	vs.noteStart("relay", variantDriveRelay, "error", "quota_page", segStart)
	boundNow := vs.viewerBound
	if !boundNow {
		boundNow = s.hasActiveBindingAny(ctx, vs.user)
	}
	decision := quotaPlaybackDecision(sig, boundNow)
	if !decision.Failover {
		vs.fail(s7Err(decision.Status, decision.Detail))
		vs.written = true
		return true
	}
	if forced := s.paceTransferRequired(ctx, vs.personalCopy); forced != nil {
		vs.fail(forced)
		vs.written = true
		return true
	}
	vs.playFID = vs.fid
	if !vs.driveSwitchOn {
		vs.fail(s7Err(502, "文件公开额度已耗尽，转存已入队，下次播放走副本"))
		vs.written = true
		return true
	}
	return false // 落 fast302（_play_fid 已指回原件）
}

// fast302 对齐 fast302 存在性校验段：回 false 表示已写出错误；
// 回 true 表示继续（vs.fast302OK 标记是否 302 就绪）。
func (vs *vsCtx) fast302() bool {
	s := vs.s
	ctx := vs.ctx
	segStart := time.Now()
	vs.fast302SegStart = segStart
	force := s.driveExistsRapidRetry(ctx, vs.r, vs.user, vs.playFID)
	goneRetried := false
	for {
		ok, herr := s.ensureDriveFilePlayable(ctx, vs.it, vs.playFID,
			force || goneRetried)
		if herr == nil {
			vs.fast302OK = ok
			return true
		}
		ge := gateToS7(herr)
		// 本人副本 404 对账。
		if vs.onUserCopy && isUserDriveCopyVariant(vs.playVariant) &&
			ge.Status == 404 {
			vs.noteStart("direct_302", variantDriveDirect, "error",
				"drive_copy_dead", segStart)
			if goneRetried {
				vs.fail(s7Err(409, "Drive 副本权限已恢复，正在生效中，请稍后重试"))
				return false
			}
			goneRetried = true
			rec := s.reconcileDeadDriveCopy(ctx, vs.it, vs.user, vs.playVariant)
			switch rec["action"] {
			case "healed":
				continue
			case "throttled":
				vs.fail(s7Err(409, "Drive 副本已失效，重新转存已达 24 小时上限，请稍后重试"))
			case "rebuilding":
				vs.fail(s7Err(409, "Drive 副本已失效，正在重新转存到你的绑定盘，转存完成后可播"))
			default:
				vs.fail(s7Err(503, "Drive 副本已失效且暂时无法重建，请稍后重试或重新绑定网盘后重试"))
			}
			return false
		}
		// 已知 quota HTTP → pace。
		if isKnownDriveQuotaHTTP(ge.Status, ge.Detail) {
			if forced := s.paceTransferRequired(ctx, vs.personalCopy); forced != nil {
				vs.fail(forced)
				return false
			}
		}
		// 换线后仍失败：带切换上下文。
		if vs.switchAttempted {
			s.notePlayAccessFull(ctx, &vs.user.ID, &vs.it.ID,
				"video_stream", "switch_failed", "error",
				"换线后直链仍失败（上游 "+itoa(ge.Status)+"）",
				map[string]any{"from": "drive_relay", "to": "drive_direct",
					"status": ge.Status})
			vs.fail(s7Err(ge.Status,
				"变体切换后仍失败（drive_relay→drive_direct）："+ge.Detail))
			return false
		}
		vs.fail(ge)
		return false
	}
}

// driveRelaySAFailoverMaxAttempts 对齐
// playback_strategy.drive_relay_sa_failover_max_attempts。
func (s *Server) driveRelaySAFailoverMaxAttempts(ctx context.Context) int {
	raw := strings.TrimSpace(s.shared.ConfigString(ctx,
		"drive_relay_sa_failover_max_attempts", ""))
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 3
	}
	if n < 1 {
		return 1
	}
	if n > 10 {
		return 10
	}
	return int(n)
}
