package proto

// S7 · 转存二线与快通道：等流/当场办、Quota 信号与裁决、死副本
// 对账、绑定共享拦截、副本公开自愈、BYOS 绑定行、变体可用性换线、
// 续段描述符、下载闸。对齐 transfer_variant.py / variant_switch.py /
// streaming.py（stream_resolve_cache）/ subscriptions.py（下载）。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

const (
	sharedBlockedDetail    = "转存未就绪，不走共享播放"
	quotaCopyPendingDetail = "请稍候，正在拷到你的盘"
	quotaAutoOffDetail     = "共享盘额度已满，应急自动入队关着，本次不入队、不改播共享原件"
	quotaReadyRetryDetail  = "额度页已命中，不改播共享原件。你的盘里已有副本，请重试播放"
	quotaUnavailableDetail = "共享盘额度已满，未能入队转存，不改播共享原件"
	quotaNoSharedDetail    = "共享盘额度已满，不改播共享原件"
	downloadGateMessage    = "当前站点已关闭下载，仅支持在线观看"
)

var sharedProceedReasons = map[string]bool{
	"master_off": true, "no_user": true, "play_sign_consume": true,
	"byos_item": true, "unknown_provider": true, "no_matching_binding": true,
}

// isNonDriveVariant 对齐 _is_non_drive_variant。
func isNonDriveVariant(v *readyVariant) bool {
	if v == nil {
		return false
	}
	d := v.VariantDriveID
	return strings.HasPrefix(d, "pan115:") || strings.HasPrefix(d, "quark:")
}

// ---- 等流 / 当场办 -------------------------------------------------------------

func waitStreamEnabled() bool { return envOnS5("TRANSFER_WAIT_STREAM_ENABLED", true) }

func waitStreamMaxSec() float64 {
	v := envFloatOrDefault("TRANSFER_WAIT_STREAM_MAX_SEC", 15)
	if v < 1 {
		return 1
	}
	if v > 60 {
		return 60
	}
	return v
}

func waitStreamPollSec() float64 {
	raw := os.Getenv("TRANSFER_WAIT_STREAM_POLL_MS")
	if raw == "" {
		return 0.2
	}
	ms, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0.2
	}
	v := ms / 1000
	if v < 0.05 {
		return 0.05
	}
	if v > 1 {
		return 1
	}
	return v
}

func envFloatOrDefault(name string, def float64) float64 {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	return v
}

// waitForTransferReady 对齐 wait_for_transfer_ready。
func (s *Server) waitForTransferReady(ctx context.Context, initial transferVerdict, reGate func() transferVerdict) transferVerdict {
	gate := initial
	if gate.Verdict != "preparing" {
		return gate
	}
	switch gate.Reason {
	case "job_created", "job_in_flight", "job_retriggered", "job_rebuilt":
	default:
		return gate
	}
	if !waitStreamEnabled() {
		return gate
	}
	deadline := time.Now().Add(time.Duration(waitStreamMaxSec() * float64(time.Second)))
	poll := time.Duration(waitStreamPollSec() * float64(time.Second))
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return gate
		case <-time.After(poll):
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					gate = initial
				}
			}()
			gate = reGate()
		}()
		if gate.Verdict != "preparing" {
			return gate
		}
	}
	return gate
}

// maybeRunPlayInline 对齐 maybe_run_play_inline 的回落面：当场执行
// 核心（工人执行域）未随第 3/4 步移植（与 S5 同口径，见规格 S5 节
// 偏差登记），本口恒按「ineligible 等价回落」原样返回 initial。
func (s *Server) maybeRunPlayInline(initial transferVerdict) transferVerdict {
	return initial
}

// ---- Quota 信号与裁决 ------------------------------------------------------------

type quotaSignal struct {
	Action string
	Reason string
	JobID  *int64
}

func quotaAutoEnqueueEnabled() bool {
	return envOnS5("TRANSFER_VARIANT_AUTO_ENABLED", false) ||
		envOnS5("TRANSFER_VARIANT_QUOTA_AUTO_ENQUEUE", false)
}

// noteQuotaSignal 对齐 note_quota_signal（永不抛）。
func (s *Server) noteQuotaSignal(ctx context.Context, it *readapi.Item, user *readapi.User, playingVariant *readyVariant, driveID string) (out quotaSignal) {
	defer func() {
		if r := recover(); r != nil {
			out = quotaSignal{Action: "error"}
		}
	}()
	s5it := s5ItemOf(it)
	if !s.transferMasterEnabled() {
		return quotaSignal{Action: "ignored", Reason: "master_off"}
	}
	origFid := strings.TrimSpace(derefStr(it.DriveFileID))
	if origFid == "" {
		return quotaSignal{Action: "ignored", Reason: "no_drive_file"}
	}
	if playingVariant != nil {
		_, _ = s.pool.Exec(ctx, `UPDATE emby_transfer_variants
			SET status='stale', last_checked_at=now() WHERE id=$1`, playingVariant.ID)
	}
	var userID *int64
	if user != nil {
		userID = &user.ID
	}
	if userID != nil && s.activeBinding(ctx, *userID, "drive") != nil {
		if ready := s.newestReady(ctx, it.ID, "user", strconv.FormatInt(*userID, 10)); ready != nil {
			return quotaSignal{Action: "skipped", Reason: "has_ready_variant"}
		}
		state, _ := s.userThrottleState(ctx, it.ID, *userID,
			fmt.Sprintf("userdrive:%d", *userID))
		if state == "blocked" || state == "waiver_exhausted" {
			return quotaSignal{Action: "throttled", Reason: "job_within_24h"}
		}
		if !quotaAutoEnqueueEnabled() {
			return quotaSignal{Action: "skipped", Reason: "auto_off"}
		}
		jobID, terr := s.createUserJob(ctx, s5it, *userID, "drive", "auto", false, false)
		if terr != nil {
			if terr.Kind == "throttled" {
				return quotaSignal{Action: "throttled", Reason: "job_within_24h"}
			}
			return quotaSignal{Action: "skipped", Reason: terr.Kind}
		}
		return quotaSignal{Action: "queued", JobID: &jobID}
	}
	var uidArg int64
	if userID != nil {
		uidArg = *userID
	}
	if ready := s.getReadyVariantForUser(ctx, uidArg, it.ID); ready != nil {
		return quotaSignal{Action: "skipped", Reason: "has_ready_variant"}
	}
	if s.recentSourceJobExists(ctx, it.ID) {
		return quotaSignal{Action: "throttled", Reason: "job_within_24h"}
	}
	if !quotaAutoEnqueueEnabled() {
		return quotaSignal{Action: "skipped", Reason: "auto_off"}
	}
	jobID, err := s.createSourceJob(ctx, s5it, driveID)
	if err != nil {
		return quotaSignal{Action: "error"}
	}
	return quotaSignal{Action: "queued", JobID: &jobID}
}

// recentSourceJobExists 对齐 _recent_job_exists（source 桶）。
func (s *Server) recentSourceJobExists(ctx context.Context, itemID int64) bool {
	var exists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM emby_transfer_jobs
		WHERE item_id=$1 AND owner_scope='source'
		AND (cooldown_until > now() OR (cooldown_until IS NULL AND created_at >= now() - make_interval(secs => $2))))`,
		itemID, throttleWindowSec).Scan(&exists)
	return err == nil && exists
}

// createSourceJob 对齐 note_quota_signal 的服主入队（trigger=auto）。
func (s *Server) createSourceJob(ctx context.Context, it *s5Item, driveID string) (int64, error) {
	var jobID int64
	err := s.pool.QueryRow(ctx, `INSERT INTO emby_transfer_jobs
		(item_id, trigger, drive_id, provider, owner_scope, status, attempts,
		 reschedule_count, cooldown_until, created_at)
		VALUES ($1,'auto',$2,'drive','source','pending',0,0,
		 now() + make_interval(secs => $3), now())
		RETURNING id`, it.ID, driveID, throttleWindowSec).Scan(&jobID)
	if err != nil {
		return 0, err
	}
	s.notifyTransferWakeup(ctx, jobID)
	return jobID, nil
}

type quotaDecision struct {
	Failover bool
	Status   int
	Detail   string
}

// quotaPlaybackDecision 对齐 quota_playback_decision。
func quotaPlaybackDecision(sig quotaSignal, bound bool) quotaDecision {
	if !bound {
		return quotaDecision{Failover: true}
	}
	if sig.Action == "error" || sig.Reason == "master_off" || sig.Reason == "internal" {
		return quotaDecision{Status: 503, Detail: quotaUnavailableDetail}
	}
	if sig.Action == "queued" || sig.Action == "throttled" || sig.Reason == "job_within_24h" {
		return quotaDecision{Status: 409, Detail: quotaCopyPendingDetail}
	}
	if sig.Reason == "auto_off" {
		return quotaDecision{Status: 409, Detail: quotaAutoOffDetail}
	}
	if sig.Reason == "has_ready_variant" {
		return quotaDecision{Status: 409, Detail: quotaReadyRetryDetail}
	}
	return quotaDecision{Status: 409, Detail: quotaNoSharedDetail}
}

// boundSharedPlayBlocked 对齐 bound_shared_play_blocked。
func boundSharedPlayBlocked(gate transferVerdict, hasBinding bool, playVariant *readyVariant) bool {
	if !hasBinding {
		return false
	}
	if playVariant != nil && playVariant.OwnerScope == "user" {
		return false
	}
	switch gate.Verdict {
	case "preparing", "failed", "error", "serve_115_copy", "serve_quark_copy":
		return false
	}
	if gate.Verdict == "proceed" && sharedProceedReasons[gate.Reason] {
		return false
	}
	return true
}

// ---- 死副本对账 -------------------------------------------------------------------

// markVariantStaleOnce 对齐 mark_variant_stale_once。
func (s *Server) markVariantStaleOnce(ctx context.Context, variantID int64) {
	var count int
	err := s.pool.QueryRow(ctx, `UPDATE emby_transfer_variants
		SET stale_count = COALESCE(stale_count,0) + 1,
			status = CASE WHEN COALESCE(stale_count,0) + 1 >= 2 THEN 'stale' ELSE status END
		WHERE id=$1 RETURNING stale_count`, variantID).Scan(&count)
	_ = err
}

// rebuildDeadDriveCopy 对齐 rebuild_dead_drive_copy。
func (s *Server) rebuildDeadDriveCopy(ctx context.Context, it *readapi.Item, userID int64) map[string]any {
	s5it := s5ItemOf(it)
	provider := s.itemProvider(ctx, s5it)
	if provider == "" {
		return map[string]any{"verdict": "failed", "reason": "unknown_provider"}
	}
	cross := provider != "drive"
	dest := ""
	if cross {
		dest = fmt.Sprintf("userdrive:%d", userID)
	}
	if !s.gateRetriggerBudgetOK(ctx, it.ID, userID, dest) {
		return map[string]any{"verdict": "preparing", "reason": "throttled"}
	}
	var newID int64
	var terr *transferError
	if cross {
		newID, terr = s.createCrossProviderJob(ctx, s5it, userID, provider, "playback", true, destProviderOfDest(dest), true)
	} else {
		newID, terr = s.createUserJob(ctx, s5it, userID, provider, "playback", true, true)
	}
	if terr != nil {
		if terr.Kind == "throttled" {
			return map[string]any{"verdict": "preparing", "reason": "throttled"}
		}
		return map[string]any{"verdict": "failed", "reason": terr.Kind}
	}
	return map[string]any{"verdict": "preparing", "reason": "job_rebuilt", "job_id": newID}
}

// reconcileDeadDriveCopy 对齐 reconcile_dead_drive_copy（永不抛）。
func (s *Server) reconcileDeadDriveCopy(ctx context.Context, it *readapi.Item, user *readapi.User, variant *readyVariant) map[string]any {
	defer func() { _ = recover() }()
	if variant != nil && user != nil {
		fid := strings.TrimSpace(variant.VariantFileID)
		if fid != "" {
			s.copyPublicCacheDrop(ctx, user.ID, fid)
			if s.ensureUserCopyPublic(ctx, user.ID, fid) {
				return map[string]any{"action": "healed"}
			}
		}
	}
	if variant != nil {
		s.markVariantStaleOnce(ctx, variant.ID)
	}
	if user == nil {
		return map[string]any{"action": "failed"}
	}
	out := s.rebuildDeadDriveCopy(ctx, it, user.ID)
	if out["reason"] == "throttled" {
		return map[string]any{"action": "throttled"}
	}
	if out["verdict"] == "preparing" {
		return map[string]any{"action": "rebuilding", "job_id": out["job_id"]}
	}
	return map[string]any{"action": "failed"}
}

// ---- 副本公开自愈（ensure_user_copy_public + drive_share.ensure_shared） -----------

func copyPublicCacheTTL() int {
	raw := strings.TrimSpace(os.Getenv("COPY_PUBLIC_CACHE_TTL_SEC"))
	if raw == "" {
		return 6 * 3600
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 6 * 3600
	}
	return v
}

func copyPublicKey(userID int64, fid string) string {
	return fmt.Sprintf("usercopy_public:%d:%s", userID, fid)
}

func (s *Server) copyPublicCacheDrop(ctx context.Context, userID int64, fid string) {
	s.cacheDelete(ctx, copyPublicKey(userID, fid), "playback")
}

func (s *Server) copyPublicCachePut(ctx context.Context, userID int64, fid string) {
	ttl := copyPublicCacheTTL()
	if ttl <= 0 {
		return
	}
	s.cacheSet(ctx, copyPublicKey(userID, fid),
		time.Now().Format("2006-01-02T15:04:05.999999"), ttl, "playback")
}

// copyPublicCacheValid 对齐 _copy_public_cache_valid（命中 + 回库核对）。
func (s *Server) copyPublicCacheValid(ctx context.Context, userID int64, fid string) bool {
	if copyPublicCacheTTL() <= 0 {
		return false
	}
	raw, ok := s.cacheGet(ctx, copyPublicKey(userID, fid), "playback")
	if !ok || raw == "" {
		return false
	}
	cachedAt, err := time.ParseInLocation("2006-01-02T15:04:05.999999", raw, time.Local)
	if err != nil {
		if t2, err2 := time.Parse(time.RFC3339, raw); err2 == nil {
			cachedAt = t2
		} else {
			return false
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT COALESCE(status,''), share_revoked_at
		FROM emby_transfer_variants
		WHERE owner_scope='user' AND owner_ref=$1
			AND variant_drive_id LIKE 'userdrive:%' AND variant_file_id=$2`,
		strconv.FormatInt(userID, 10), fid)
	if err != nil {
		return false
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		found = true
		var status string
		var revoked *time.Time
		if err := rows.Scan(&status, &revoked); err != nil {
			return false
		}
		if status != "ready" {
			return false
		}
		if revoked != nil && !revoked.Before(cachedAt) {
			return false
		}
	}
	return found && rows.Err() == nil
}

// ensureShared 对齐 drive_share.ensure_shared 的状态映射。
func ensureShared(ctx context.Context, fileID, bearer string) string {
	if fileID == "" || bearer == "" {
		return "failed"
	}
	u := "https://www.googleapis.com/drive/v3/files/" + url.PathEscape(fileID) +
		"/permissions?supportsAllDrives=true"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u,
		strings.NewReader(`{"type":"anyone","role":"reader"}`))
	if err != nil {
		return "failed"
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "failed"
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	code := resp.StatusCode
	switch {
	case code == 200 || code == 201:
		return "ok"
	case code == 404:
		return "not_found"
	case code == 409:
		return "already"
	case code == 403 || code == 429:
		if isRateLimitBody(string(body)) {
			return "rate_limited"
		}
		return "failed"
	}
	return "failed"
}

func isRateLimitBody(body string) bool {
	return strings.Contains(body, "rateLimitExceeded") ||
		strings.Contains(body, "userRateLimitExceeded") ||
		strings.Contains(body, "quotaExceeded")
}

// ensureUserCopyPublic 对齐 ensure_user_copy_public（永不抛、恒回 bool）。
// DV-24：S5 侧同名判定未移植、恒回 False；本片按 Python 现行实现
// 落地（缓存核对 + 本人令牌补授），夹具凭据不可用时终态与 DV-24
// 的 False 一致（无绑定/令牌失效均回 False）。
func (s *Server) ensureUserCopyPublic(ctx context.Context, userID int64, fileID string) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			ok = false
		}
	}()
	fid := strings.TrimSpace(fileID)
	if fid == "" {
		return false
	}
	var binding byosBinding
	// oauth_client 可空口径：指针中转扫，NULL 按空串落值（R7 硬化）。
	var oauthClient *string
	err := s.pool.QueryRow(ctx, `SELECT id, user_id, provider, status,
		credential_id, oauth_client FROM user_storage_bindings
		WHERE user_id=$1 AND provider='drive' AND status='active'
		ORDER BY id LIMIT 1`, userID).Scan(&binding.ID, &binding.UserID,
		&binding.Provider, &binding.Status, &binding.CredentialID,
		&oauthClient)
	if oauthClient != nil {
		binding.OAuthClient = *oauthClient
	}
	if err != nil {
		return false
	}
	if s.copyPublicCacheValid(ctx, userID, fid) {
		return true
	}
	token, oerr := s.getBindingDriveAccessToken(ctx, &binding)
	if oerr != nil || token == "" {
		return false
	}
	res := ensureShared(ctx, fid, token)
	if res == "ok" || res == "already" {
		s.copyPublicCachePut(ctx, userID, fid)
		return true
	}
	return false
}

// ---- BYOS 绑定行 -----------------------------------------------------------------

type byosBinding struct {
	ID           int64
	UserID       int64
	Provider     string
	Status       string
	CredentialID *int64
	OAuthClient  string
}

// byosBindingRow 对齐 _byos_binding_row：回 (id 解析成功否, 行或 nil)。
// id 为 nil 表示路径畸形（byos://<非数字>）。
func (s *Server) byosBindingRow(ctx context.Context, filePath string) (*int64, *byosBinding) {
	path := strings.TrimSpace(filePath)
	if !strings.HasPrefix(path, "byos://") {
		return nil, nil
	}
	rest := path[len("byos://"):]
	head := strings.SplitN(rest, "/", 2)[0]
	id, err := strconv.ParseInt(head, 10, 64)
	if err != nil {
		return nil, nil
	}
	var b byosBinding
	err = s.pool.QueryRow(ctx, `SELECT id, user_id, COALESCE(provider,''),
		COALESCE(status,''), credential_id, COALESCE(oauth_client,'')
		FROM user_storage_bindings WHERE id=$1`, id).
		Scan(&b.ID, &b.UserID, &b.Provider, &b.Status, &b.CredentialID, &b.OAuthClient)
	if err != nil {
		return &id, nil
	}
	return &id, &b
}

// hasActiveBindingAny 对齐 playback_gate.has_active_binding：
// 有效账号（子账号归主账号）名下有 active drive 绑定。
func (s *Server) hasActiveBindingAny(ctx context.Context, user *readapi.User) bool {
	if user == nil {
		return false
	}
	eff := s.effectiveUserID(ctx, user)
	if eff == 0 {
		eff = user.ID
	}
	return s.activeBinding(ctx, eff, "drive") != nil
}

// ---- 变体可用性换线（variant_switch） ----------------------------------------------

func variantKeyFor(name string, mountID *int64) string {
	if name == "mount_relay" && mountID != nil {
		return fmt.Sprintf("mount_relay:%d", *mountID)
	}
	return name
}

func (s *Server) isVariantAvailable(ctx context.Context, key string) bool {
	var status string
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(availability_status,'') FROM variant_availability WHERE variant_key=$1`,
		key).Scan(&status)
	if err != nil {
		return true // 无记录当可用
	}
	return status == "available"
}

// driveRouteChoice 对齐 drive_route_choice：回 (首选名或 "", 可用组)。
func (s *Server) driveRouteChoice(ctx context.Context) (string, []string) {
	candidates := []string{variantDriveDirect, variantDriveRelay}
	var avail, unavail []string
	for _, name := range candidates {
		if s.isVariantAvailable(ctx, variantKeyFor(name, nil)) {
			avail = append(avail, name)
		} else {
			unavail = append(unavail, name)
		}
	}
	_ = unavail
	first := ""
	if len(avail) > 0 {
		first = avail[0]
	}
	return first, avail
}

// ---- 续段描述符（streaming.stream_resolve_cache） -----------------------------------

type streamResolveDesc struct {
	Kind          string  `json:"kind"`
	FinalURL      string  `json:"final_url,omitempty"`
	DriveID       string  `json:"drive_id,omitempty"`
	FileID        string  `json:"file_id,omitempty"`
	AccessToken   string  `json:"access_token,omitempty"`
	RotateOnQuota *bool   `json:"rotate_on_quota,omitempty"`
	MaxAttempts   *int    `json:"max_attempts,omitempty"`
	Exp           float64 `json:"exp,omitempty"`
}

func streamResolveCacheTTL() int {
	raw := strings.TrimSpace(os.Getenv("STREAM_RESOLVE_CACHE_TTL_SEC"))
	if raw == "" {
		return 240
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 240
	}
	if v < 0 {
		return 0
	}
	if v > 600 {
		return 600
	}
	return v
}

func streamResolveKey(userID int64, itemGUID, variant string) string {
	return fmt.Sprintf("stream_resolve:%d:%s:%s", userID, itemGUID, variant)
}

func (s *Server) streamResolveCacheGet(ctx context.Context, userID int64, itemGUID, variant string) *streamResolveDesc {
	if itemGUID == "" || variant == "" || streamResolveCacheTTL() <= 0 {
		return nil
	}
	raw, ok := s.cacheGet(ctx, streamResolveKey(userID, itemGUID, variant), "playback")
	if !ok || !strings.HasPrefix(raw, "{") {
		return nil
	}
	var desc streamResolveDesc
	if err := json.Unmarshal([]byte(raw), &desc); err != nil {
		return nil
	}
	switch desc.Kind {
	case "drive_final", "drive_token", "drive_sa":
	default:
		return nil
	}
	if desc.Exp <= float64(time.Now().Unix()) {
		return nil
	}
	if desc.Kind == "drive_final" &&
		!strings.HasPrefix(desc.FinalURL, "http://") &&
		!strings.HasPrefix(desc.FinalURL, "https://") {
		return nil
	}
	if desc.Kind != "drive_final" && (desc.DriveID == "" || desc.FileID == "") {
		return nil
	}
	if desc.Kind == "drive_token" && desc.AccessToken == "" {
		return nil
	}
	return &desc
}

func (s *Server) streamResolveCachePut(ctx context.Context, userID int64, itemGUID, variant string, desc *streamResolveDesc, signCapSeconds *float64) {
	defer func() { _ = recover() }()
	ttl := streamResolveCacheTTL()
	if itemGUID == "" || variant == "" || ttl <= 0 || desc == nil {
		return
	}
	switch desc.Kind {
	case "drive_final", "drive_token", "drive_sa":
	default:
		return
	}
	if signCapSeconds != nil {
		if int(*signCapSeconds) < ttl {
			ttl = int(*signCapSeconds)
		}
	}
	if ttl < 10 {
		return
	}
	payload := *desc
	payload.Exp = float64(time.Now().Unix()) + float64(ttl)
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	s.cacheSet(ctx, streamResolveKey(userID, itemGUID, variant), string(raw), ttl, "playback")
}

func (s *Server) streamResolveCacheInvalidate(ctx context.Context, userID int64, itemGUID, variant string) {
	if itemGUID == "" || variant == "" {
		return
	}
	s.cacheDelete(ctx, streamResolveKey(userID, itemGUID, variant), "playback")
}

// storeStreamResolve 对齐 _store_stream_resolve（永不抛）。
func (s *Server) storeStreamResolve(ctx context.Context, r *http.Request, user *readapi.User, itemGUID, variant string, driveID, fileID string, captureFinalURL string, accessToken string, rotateOnQuota *bool, maxAttempts *int) {
	defer func() { _ = recover() }()
	if user == nil {
		return
	}
	var desc *streamResolveDesc
	if captureFinalURL != "" {
		apiURL := relayDriveAPIMediaURL(driveUsercontentDownloadURL(fileID))
		if apiURL != "" && captureFinalURL != apiURL {
			desc = &streamResolveDesc{Kind: "drive_final", FinalURL: captureFinalURL}
		}
	}
	if desc == nil && accessToken != "" {
		desc = &streamResolveDesc{Kind: "drive_token", DriveID: driveID,
			FileID: fileID, AccessToken: accessToken}
	}
	if desc == nil && accessToken == "" {
		rot := false
		if rotateOnQuota != nil {
			rot = *rotateOnQuota
		}
		desc = &streamResolveDesc{Kind: "drive_sa", DriveID: driveID,
			FileID: fileID, RotateOnQuota: &rot, MaxAttempts: maxAttempts}
	}
	var signCap *float64
	if expRaw := r.URL.Query().Get("exp"); expRaw != "" {
		if exp, err := strconv.ParseInt(expRaw, 10, 64); err == nil {
			rem := float64(exp - time.Now().Unix())
			signCap = &rem
		}
	}
	s.streamResolveCachePut(ctx, user.ID, itemGUID, variant, desc, signCap)
}

// relayDriveAPIMediaURL 对齐 drive_auth.drive_api_media_url 的地址拼装
// （与 internal/relay 的 DriveAPIMediaURL 同口径，经 relay 包导出面
// 复算：usercontent 地址 → www.googleapis.com/drive/v3/files/{id}
// ?alt=media）。
func relayDriveAPIMediaURL(usercontentURL string) string {
	fid := usercontentFileID(usercontentURL)
	if fid == "" {
		return ""
	}
	return "https://www.googleapis.com/drive/v3/files/" + fid + "?alt=media"
}

// ---- 下载闸（subscriptions.ensure_download_allowed） --------------------------------

// downloadAllowed 对齐 download_allowed：全局 allow_download 配置
// （缺省允许）+ 该服策略（server_realms.allow_download，非空为准）。
func (s *Server) downloadAllowed(ctx context.Context) bool {
	// Python _config_value 直查 DB（无缓存层）：此处同口径直查，
	// 不走 readapi 的 60 秒配置缓存。
	var rawPtr *string
	_ = s.pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key='allow_download'`).
		Scan(&rawPtr)
	raw := ""
	if rawPtr != nil {
		raw = *rawPtr
	}
	global := true
	if strings.TrimSpace(raw) != "" {
		global = strings.ToLower(strings.TrimSpace(raw)) == "true"
	}
	if !global {
		return false
	}
	// 进程服（process realm）：S2/S5 口径取 EMBY_PUBLIC_URL 对应 realm
	// 或默认 realm 1 行的策略；无行/空策略跟随全局。
	var policy *bool
	err := s.pool.QueryRow(ctx,
		`SELECT allow_download FROM server_realms WHERE id=1`).Scan(&policy)
	if err == nil && policy != nil {
		return *policy
	}
	return true
}

// ensureDownloadAllowed 对齐 ensure_download_allowed（路由级；
// DownloadGuardMiddleware 的网关结论复用属装配层，见规格 §18）。
func (s *Server) ensureDownloadAllowed(ctx context.Context, user *readapi.User) *s7HTTPError {
	if user != nil && user.IsStaff {
		return nil
	}
	if s.downloadAllowed(ctx) {
		return nil
	}
	return s7Err(403, downloadGateMessage)
}
