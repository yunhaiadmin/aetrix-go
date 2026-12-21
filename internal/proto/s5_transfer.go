package proto

// S5 转存门禁（transfer_variant.py 的 ensure_user_copy_gate 子集对齐）：
// 裁决机、建单、节流/豁免、决策留痕。PlaybackInfo 只消费裁决；执行工人
// 不在本步范围（第 3/4 步已收口），maybe_run_play_inline 的当场执行按
// 「ineligible 等价回落」处理——见规格 S5 节偏差登记。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// ---- 基础口径 ----------------------------------------------------------

// sysConfigBool 对齐 transfer_variant._system_config_bool（store 热读）。
func (s *Server) sysConfigBool(ctx context.Context, key string, def bool) bool {
	raw := s.shared.ExactConfigValue(ctx, key, "")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		return false
	case "1", "true", "yes", "on":
		return true
	}
	return def
}

// sysConfigInt 对齐 _system_config_int：解析失败或 <=0 回 nil。
func (s *Server) sysConfigInt(ctx context.Context, key string) *int64 {
	raw := s.shared.ExactConfigValue(ctx, key, "")
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v <= 0 {
		return nil
	}
	return &v
}

func clampI64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func (s *Server) transferMasterEnabled() bool {
	return envx.FlagPresentLookup("TRANSFER_VARIANT_ENABLED", false)
}

func (s *Server) crossProviderEnabled(ctx context.Context) bool {
	return s.sysConfigBool(ctx, "cross_provider_transfer_enabled", true)
}

const (
	crossProviderDisabledKind   = "cross_provider_relay_disabled"
	crossProviderDisabledDetail = "跨 provider 转存已停用（总开关关），只支持同 provider 转存"
	providerRemovedKind         = "provider_removed"
	providerRemovedDetail       = "该网盘已下线，请改绑 Google Drive。"
	waiverExhaustedDetail       = "你近期的换绑放行次数已用完，本片需等 24 小时节流窗过后才能转存到新盘"
	usercopyQuotaDetail         = "你的谷歌盘今日下载额度已满，约 24 小时后恢复"
	usercopyInterstitialDetail  = "你的谷歌盘副本被谷歌拦截页挡住，暂时无法直接播放，请稍后重试"
)

var transferTerminalJobKinds = map[string]bool{
	"dead": true, "auth_error": true, "unsupported": true, "retriable": true,
	"copy_unresolved": true, "orphan": true, "item_gone": true, "no_drive": true,
	"file_only_copy_unavailable": true,
}

var transferAuthTerminalKinds = map[string]bool{"no_binding": true, "auth_error": true}

func providerLabel(p string) string {
	switch strings.TrimSpace(p) {
	case "drive":
		return "谷歌盘"
	case "pan115":
		return "115 网盘"
	case "quark":
		return "夸克网盘"
	}
	if p == "" {
		return "?"
	}
	return p
}

// ---- 条目/挂载/绑定 ------------------------------------------------------

type s5Item struct {
	ID          int64
	GUID        string
	Type        string
	FilePath    string
	DriveFileID string
	LibraryID   *int64
	SeriesID    *int64
	ParentID    *int64
}

func isMountPath(p string) bool { return strings.HasPrefix(p, "mount://") }

// parseMountPath 对齐 mounts.parse_mount_path。
func parseMountPath(p string) (int64, string, bool) {
	if !isMountPath(p) {
		return 0, "", false
	}
	rest := p[len("mount://"):]
	idPart, rel, _ := strings.Cut(rest, "/")
	if idPart == "" {
		return 0, "", false
	}
	for _, ch := range idPart {
		if ch < '0' || ch > '9' {
			return 0, "", false
		}
	}
	id, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil {
		return 0, "", false
	}
	if rel == "" {
		return id, "/", true
	}
	return id, "/" + rel, true
}

type s5Mount struct {
	ID        int64
	MountType string
	Path      string
	Config    string
	Enabled   bool
	DriveID   *int64 // drive_mounts 关联（mount path drive:<id> 解析在 driveMountIDForItem）
}

type mountCacheEntry struct {
	mount *s5Mount
	at    time.Time
}

// mountByID 带 15 秒进程缓存：PlaybackInfo 一次请求内变体信号
// 三处 + 转存门 itemProvider 重复查同一挂载行（4 次往返）；
// 挂载配置变更可见延迟上限 15 秒（与门禁缓存同量级）。
func (s *Server) mountByID(ctx context.Context, id int64) *s5Mount {
	if s.s5 != nil {
		s.s5.mountMu.Lock()
		if e, ok := s.s5.mountCache[id]; ok && time.Since(e.at) < 15*time.Second {
			s.s5.mountMu.Unlock()
			return e.mount
		}
		s.s5.mountMu.Unlock()
	}
	m := s.mountByIDFresh(ctx, id)
	if s.s5 != nil {
		s.s5.mountMu.Lock()
		if len(s.s5.mountCache) > 512 {
			s.s5.mountCache = map[int64]mountCacheEntry{}
		}
		s.s5.mountCache[id] = mountCacheEntry{m, time.Now()}
		s.s5.mountMu.Unlock()
	}
	return m
}

func (s *Server) mountByIDFresh(ctx context.Context, id int64) *s5Mount {
	var m s5Mount
	var cfg *string
	err := s.pool.QueryRow(ctx, `SELECT id, mount_type, COALESCE(path,''), config, COALESCE(is_enabled,true) FROM storage_mounts WHERE id=$1`, id).
		Scan(&m.ID, &m.MountType, &m.Path, &cfg, &m.Enabled)
	if err != nil {
		return nil
	}
	if cfg != nil {
		m.Config = *cfg
	}
	return &m
}

// mountConfig 对齐 mounts.parse_config（坏 JSON 回空）。
func mountConfig(m *s5Mount) map[string]any {
	if m == nil || strings.TrimSpace(m.Config) == "" {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(m.Config), &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

type driveBinding struct {
	ID           int64
	Provider     string
	CredentialID int64
}

// activeBinding 对齐 transfer_variant._active_binding：pan115/quark 恒
// None（已下线）；drive 取最早一条 active（user_storage_bindings）。
func (s *Server) activeBinding(ctx context.Context, userID int64, provider string) *driveBinding {
	if provider == "pan115" || provider == "quark" {
		return nil
	}
	var b driveBinding
	err := s.pool.QueryRow(ctx, `SELECT id, provider, credential_id
		FROM user_storage_bindings WHERE user_id=$1 AND provider=$2 AND status='active'
		ORDER BY id ASC LIMIT 1`, userID, provider).
		Scan(&b.ID, &b.Provider, &b.CredentialID)
	if err != nil {
		return nil
	}
	return &b
}

// itemProvider 对齐 transfer_variant._item_provider。
func (s *Server) itemProvider(ctx context.Context, it *s5Item) string {
	path := strings.TrimSpace(it.FilePath)
	if strings.HasPrefix(path, "115:/") {
		return "pan115"
	}
	mountID, _, ok := parseMountPath(path)
	if !ok {
		return ""
	}
	m := s.mountByID(ctx, mountID)
	if m == nil {
		return ""
	}
	if m.MountType == "drive" {
		return "drive"
	}
	if m.MountType == "115" {
		return "pan115"
	}
	return ""
}

// sourceDriveID 对齐 transfer_variant._source_drive_id。
func (s *Server) sourceDriveID(ctx context.Context, it *s5Item, provider string) string {
	path := strings.TrimSpace(it.FilePath)
	if provider == "pan115" {
		if id, _, ok := parseMountPath(path); ok {
			return fmt.Sprintf("pan115:mount-%d", id)
		}
		return ""
	}
	mountID, _, ok := parseMountPath(path)
	if !ok {
		return ""
	}
	m := s.mountByID(ctx, mountID)
	if m == nil {
		return ""
	}
	mp := strings.TrimSpace(m.Path)
	if strings.HasPrefix(mp, "drive:") {
		return strings.TrimSpace(strings.TrimPrefix(mp, "drive:"))
	}
	return mp
}

// ---- 变体行 --------------------------------------------------------------

type readyVariant struct {
	ID             int64
	VariantDriveID string
	VariantFileID  string
	OwnerScope     string
	StaleCount     int64
}

func destIsRemoved(variantDriveID string) bool {
	return strings.HasPrefix(variantDriveID, "quark:") || strings.HasPrefix(variantDriveID, "pan115:")
}

// newestReady 对齐 _newest_ready：user scope 取近 20 行逐行跳已下线
// 落点；其它 scope 直接取第一行。
func (s *Server) newestReady(ctx context.Context, itemID int64, ownerScope, ownerRef string) *readyVariant {
	q := `SELECT id, COALESCE(variant_drive_id,''), COALESCE(variant_file_id,''), owner_scope, COALESCE(stale_count,0)
		FROM emby_transfer_variants WHERE item_id=$1 AND owner_scope=$2 AND status='ready'`
	args := []any{itemID, ownerScope}
	if ownerScope == "user" {
		q += ` AND owner_ref=$3`
		args = append(args, ownerRef)
	}
	q += ` ORDER BY id DESC`
	if ownerScope == "user" {
		q += ` LIMIT 20`
	} else {
		q += ` LIMIT 1`
	}
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var v readyVariant
		if err := rows.Scan(&v.ID, &v.VariantDriveID, &v.VariantFileID, &v.OwnerScope, &v.StaleCount); err != nil {
			return nil
		}
		if ownerScope == "user" && destIsRemoved(v.VariantDriveID) {
			continue
		}
		return &v
	}
	return nil
}

// newestReadyForScheme 对齐 _newest_ready_for_scheme（前缀过滤取第一行）。
func (s *Server) newestReadyForScheme(ctx context.Context, userID, itemID int64, scheme string) *readyVariant {
	var v readyVariant
	err := s.pool.QueryRow(ctx, `SELECT id, COALESCE(variant_drive_id,''), COALESCE(variant_file_id,''), owner_scope, COALESCE(stale_count,0)
		FROM emby_transfer_variants WHERE item_id=$1 AND owner_scope='user' AND owner_ref=$2 AND status='ready'
		AND variant_drive_id LIKE $3 ORDER BY id DESC LIMIT 1`,
		itemID, strconv.FormatInt(userID, 10), scheme+"%").Scan(&v.ID, &v.VariantDriveID, &v.VariantFileID, &v.OwnerScope, &v.StaleCount)
	if err != nil {
		return nil
	}
	return &v
}

// getReadyVariantForUser 对齐 get_ready_variant_for_user：本人 ready
// 优先；本人无 active drive 绑定时回落服主 source 副本。
func (s *Server) getReadyVariantForUser(ctx context.Context, userID, itemID int64) *readyVariant {
	if v := s.newestReady(ctx, itemID, "user", strconv.FormatInt(userID, 10)); v != nil {
		return v
	}
	if s.activeBinding(ctx, userID, "drive") == nil {
		return s.newestReady(ctx, itemID, "source", "")
	}
	return nil
}

// resolvePlayFileID 对齐 resolve_play_file_id。
func (s *Server) resolvePlayFileID(ctx context.Context, userID int64, it *s5Item) (string, *readyVariant) {
	orig := strings.TrimSpace(it.DriveFileID)
	if !s.transferMasterEnabled() || orig == "" {
		return orig, nil
	}
	v := s.getReadyVariantForUser(ctx, userID, it.ID)
	if v == nil || strings.TrimSpace(v.VariantFileID) == "" {
		return orig, nil
	}
	return v.VariantFileID, v
}

// preferUserVariant 对齐 prefer_user_variant。
func preferUserVariant(gate transferVerdict, origFid string, variant *readyVariant) (string, *readyVariant) {
	if gate.Verdict == "proceed" && gate.Reason == "has_ready_variant" && variant != nil &&
		variant.OwnerScope == "user" && strings.TrimSpace(variant.VariantFileID) != "" {
		return variant.VariantFileID, variant
	}
	return origFid, variant
}

// ---- 任务行 ---------------------------------------------------------------

type transferJob struct {
	ID           int64
	Status       string
	Trigger      string
	ErrorKind    string
	ErrorDetail  string
	DestDriveID  string
	Provider     string
	GateRebuild  bool
	CreatedAt    time.Time
	CooldownTill *time.Time
}

const throttleWindowSec = 86400

func (s *Server) latestJob(ctx context.Context, itemID, userID int64, statuses []string) *transferJob {
	q := `SELECT id, status, COALESCE(trigger,''), COALESCE(error_kind,''), COALESCE(error_detail,''),
		COALESCE(dest_drive_id,''), COALESCE(provider,''), COALESCE(gate_rebuild,false), created_at, cooldown_until
		FROM emby_transfer_jobs WHERE item_id=$1 AND owner_scope='user' AND owner_ref=$2`
	args := []any{itemID, strconv.FormatInt(userID, 10)}
	if len(statuses) > 0 {
		q += ` AND status = ANY($3)`
		args = append(args, statuses)
	}
	q += ` ORDER BY id DESC LIMIT 1`
	var j transferJob
	// created_at 可空口径：指针中转扫，NULL 按零值时间落值（R7 硬化）。
	var createdAt *time.Time
	err := s.pool.QueryRow(ctx, q, args...).Scan(&j.ID, &j.Status, &j.Trigger, &j.ErrorKind,
		&j.ErrorDetail, &j.DestDriveID, &j.Provider, &j.GateRebuild, &createdAt, &j.CooldownTill)
	if createdAt != nil {
		j.CreatedAt = *createdAt
	}
	if err != nil {
		return nil
	}
	return &j
}

// recentUserJobs 对齐 _recent_user_jobs（节流窗：cooldown_until 未到，或
// 存量 NULL 行按 created_at 现算）。
func (s *Server) recentUserJobs(ctx context.Context, itemID, userID int64) []transferJob {
	rows, err := s.pool.Query(ctx, `SELECT id, status, COALESCE(trigger,''), COALESCE(error_kind,''), COALESCE(error_detail,''),
		COALESCE(dest_drive_id,''), COALESCE(provider,''), COALESCE(gate_rebuild,false), created_at, cooldown_until
		FROM emby_transfer_jobs WHERE item_id=$1 AND owner_scope='user' AND owner_ref=$2
		AND (cooldown_until > now() OR (cooldown_until IS NULL AND created_at >= now() - make_interval(secs => $3)))
		ORDER BY id ASC`, itemID, strconv.FormatInt(userID, 10), throttleWindowSec)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []transferJob
	for rows.Next() {
		var j transferJob
		// created_at 可空口径：指针中转扫，NULL 按零值时间落值（R7 硬化）。
		var createdAt *time.Time
		if err := rows.Scan(&j.ID, &j.Status, &j.Trigger, &j.ErrorKind, &j.ErrorDetail,
			&j.DestDriveID, &j.Provider, &j.GateRebuild, &createdAt, &j.CooldownTill); err != nil {
			return out
		}
		if createdAt != nil {
			j.CreatedAt = *createdAt
		}
		out = append(out, j)
	}
	return out
}

func destScheme(dest string) string {
	dest = strings.TrimSpace(dest)
	switch {
	case strings.HasPrefix(dest, "pan115:"):
		return "pan115:"
	case strings.HasPrefix(dest, "userdrive:"):
		return "userdrive:"
	case strings.HasPrefix(dest, "quark:"):
		return "quark:"
	}
	return ""
}

func destProviderOfDest(dest string) string {
	switch destScheme(dest) {
	case "pan115:":
		return "pan115"
	case "userdrive:":
		return "drive"
	case "quark:":
		return "quark"
	}
	return ""
}

// ---- 节流 / 豁免 -----------------------------------------------------------

func (s *Server) waiverUseCount(ctx context.Context, userID int64) int64 {
	days := int64(7)
	if v := s.sysConfigInt(ctx, "transfer_rebind_waiver_window_days"); v != nil {
		days = clampI64(*v, 1, 365)
	}
	var n int64
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM emby_transfer_throttle_waivers
		WHERE user_id=$1 AND created_at >= now() - make_interval(days => $2)`, userID, days).Scan(&n)
	if err != nil {
		return 0
	}
	return n
}

func (s *Server) waiverMaxUses(ctx context.Context) int64 {
	if v := s.sysConfigInt(ctx, "transfer_rebind_waiver_max_uses"); v != nil {
		return clampI64(*v, 1, 20)
	}
	return 1
}

// userThrottleState 对齐 _user_throttle_state。
func (s *Server) userThrottleState(ctx context.Context, itemID, userID int64, dest string) (string, string) {
	recent := s.recentUserJobs(ctx, itemID, userID)
	if len(recent) == 0 {
		return "clear", ""
	}
	scheme := destScheme(dest)
	fromSchemes := map[string]bool{}
	for _, j := range recent {
		js := destScheme(j.DestDriveID)
		if scheme == "" || js == "" || js == scheme {
			return "blocked", ""
		}
		fromSchemes[js] = true
	}
	var first string
	for k := range fromSchemes {
		if first == "" || k < first {
			first = k
		}
	}
	if s.waiverUseCount(ctx, userID) >= s.waiverMaxUses(ctx) {
		return "waiver_exhausted", first
	}
	return "waiver", first
}

type transferError struct {
	Kind            string
	Detail          string
	WaiverExhausted bool
}

func (e *transferError) Error() string { return e.Kind + ": " + e.Detail }

// raiseIfUserThrottled 对齐 _raise_if_user_throttled。
func (s *Server) raiseIfUserThrottled(ctx context.Context, itemID, userID int64, dest string) (bool, string, *transferError) {
	state, from := s.userThrottleState(ctx, itemID, userID, dest)
	if state == "blocked" || state == "waiver_exhausted" {
		return false, "", &transferError{Kind: "throttled", Detail: "24h 内该用户已有转存任务", WaiverExhausted: state == "waiver_exhausted"}
	}
	return state == "waiver", from, nil
}

// ---- 建单 ------------------------------------------------------------------

// createUserJob 对齐 create_user_job（同 provider）。
func (s *Server) createUserJob(ctx context.Context, it *s5Item, userID int64, provider, trigger string, force, gateRebuild bool) (int64, *transferError) {
	if provider == "pan115" || provider == "quark" {
		return 0, &transferError{Kind: providerRemovedKind, Detail: providerRemovedDetail}
	}
	if !s.transferMasterEnabled() {
		return 0, &transferError{Kind: "master_off", Detail: "转存变体总闸未开"}
	}
	dest := fmt.Sprintf("userdrive:%d", userID)
	useWaiver, waiverFrom := false, ""
	if !force {
		var terr *transferError
		useWaiver, waiverFrom, terr = s.raiseIfUserThrottled(ctx, it.ID, userID, dest)
		if terr != nil {
			return 0, terr
		}
	}
	origFid := strings.TrimSpace(it.DriveFileID)
	if provider == "pan115" && origFid == "" {
		return 0, &transferError{Kind: "no_source_fid", Detail: "115 条目无源 fid，无法转存"}
	}
	sourceDrive := s.sourceDriveID(ctx, it, provider)
	if provider == "drive" && sourceDrive == "" {
		return 0, &transferError{Kind: "no_drive", Detail: "Drive 条目取不到源盘标识"}
	}
	if s.activeBinding(ctx, userID, provider) == nil {
		return 0, &transferError{Kind: "no_binding",
			Detail: fmt.Sprintf("用户无生效中的%s绑定，不建转存任务（不重试；重绑后可重新触发）", providerLabel(provider))}
	}
	now := time.Now()
	var jobID int64
	err := s.pool.QueryRow(ctx, `INSERT INTO emby_transfer_jobs
		(item_id, trigger, drive_id, provider, owner_scope, owner_ref, dest_drive_id, status, attempts, reschedule_count, gate_rebuild, created_at, updated_at, cooldown_until)
		VALUES ($1,$2,$3,$4,'user',$5,$6,'pending',0,0,$7,$8,$8,$9) RETURNING id`,
		it.ID, trigger, nullableStr(sourceDrive), provider, strconv.FormatInt(userID, 10),
		dest, gateRebuild, now, now.Add(throttleWindowSec*time.Second)).Scan(&jobID)
	if err != nil {
		return 0, &transferError{Kind: "internal", Detail: err.Error()}
	}
	if useWaiver {
		_, _ = s.pool.Exec(ctx, `INSERT INTO emby_transfer_throttle_waivers (user_id, item_id, from_scheme, to_scheme, job_id, created_at)
			VALUES ($1,$2,$3,$4,$5,$6)`, userID, it.ID, waiverFrom, destScheme(dest), jobID, now)
	}
	s.notifyTransferWakeup(ctx, jobID)
	return jobID, nil
}

// createCrossProviderJob 对齐 create_cross_provider_job。
func (s *Server) createCrossProviderJob(ctx context.Context, it *s5Item, userID int64, sourceProvider, trigger string, force bool, destProvider string, gateRebuild bool) (int64, *transferError) {
	if !s.crossProviderEnabled(ctx) {
		return 0, &transferError{Kind: crossProviderDisabledKind, Detail: crossProviderDisabledDetail}
	}
	if !s.transferMasterEnabled() {
		return 0, &transferError{Kind: "master_off", Detail: "转存变体总闸未开"}
	}
	if destProvider == "" {
		if sourceProvider == "drive" {
			destProvider = "pan115"
		} else {
			destProvider = "drive"
		}
	}
	if destProvider == sourceProvider || (destProvider != "drive" && destProvider != "pan115" && destProvider != "quark") {
		return 0, &transferError{Kind: "bad_dest_provider", Detail: "跨 provider 转存落点非法：" + destProvider}
	}
	if destProvider == "pan115" || destProvider == "quark" {
		return 0, &transferError{Kind: providerRemovedKind, Detail: providerRemovedDetail}
	}
	dest := fmt.Sprintf("userdrive:%d", userID)
	useWaiver, waiverFrom := false, ""
	if !force {
		var terr *transferError
		useWaiver, waiverFrom, terr = s.raiseIfUserThrottled(ctx, it.ID, userID, dest)
		if terr != nil {
			return 0, terr
		}
	}
	origFid := strings.TrimSpace(it.DriveFileID)
	if sourceProvider == "pan115" && origFid == "" {
		return 0, &transferError{Kind: "no_source_fid", Detail: "115 条目无源 fid，无法转存"}
	}
	sourceDrive := s.sourceDriveID(ctx, it, sourceProvider)
	if sourceProvider == "drive" && sourceDrive == "" {
		return 0, &transferError{Kind: "no_drive", Detail: "Drive 条目取不到源盘标识"}
	}
	if s.activeBinding(ctx, userID, destProvider) == nil {
		return 0, &transferError{Kind: "no_binding",
			Detail: fmt.Sprintf("用户无生效中的%s绑定，不建跨 provider 转存任务（不重试；重绑后可重新触发）", providerLabel(destProvider))}
	}
	now := time.Now()
	var jobID int64
	err := s.pool.QueryRow(ctx, `INSERT INTO emby_transfer_jobs
		(item_id, trigger, drive_id, provider, owner_scope, owner_ref, dest_drive_id, status, attempts, reschedule_count, gate_rebuild, created_at, updated_at, cooldown_until)
		VALUES ($1,$2,$3,$4,'user',$5,$6,'pending',0,0,$7,$8,$8,$9) RETURNING id`,
		it.ID, trigger, nullableStr(sourceDrive), sourceProvider, strconv.FormatInt(userID, 10),
		dest, gateRebuild, now, now.Add(throttleWindowSec*time.Second)).Scan(&jobID)
	if err != nil {
		return 0, &transferError{Kind: "internal", Detail: err.Error()}
	}
	if useWaiver {
		_, _ = s.pool.Exec(ctx, `INSERT INTO emby_transfer_throttle_waivers (user_id, item_id, from_scheme, to_scheme, job_id, created_at)
			VALUES ($1,$2,$3,$4,$5,$6)`, userID, it.ID, waiverFrom, destScheme(dest), jobID, now)
	}
	s.notifyTransferWakeup(ctx, jobID)
	return jobID, nil
}

func nullableStr(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func transferWakeChannel() string {
	if v := os.Getenv("TRANSFER_WORKER_WAKE_CHANNEL"); v != "" {
		return v
	}
	return "transfer:wake"
}

// notifyTransferWakeup 对齐 notify_transfer_wakeup 的 Redis publish 腿
// （进程内 Event 腿在 Go 侧无同进程工人，工人容器靠 Redis/兜底扫）。
func (s *Server) notifyTransferWakeup(ctx context.Context, jobID int64) {
	if s.s5Redis == nil {
		return
	}
	_, _ = s.s5Redis.Publish(ctx, transferWakeChannel(), strconv.FormatInt(jobID, 10))
}

// ---- 门禁裁决机 --------------------------------------------------------------

type transferVerdict struct {
	Verdict         string
	Reason          string
	Detail          string
	JobID           *int64
	Variant         *readyVariant
	WaiverExhausted bool
}

// crossPreparingDetail 对齐 _cross_preparing_detail（纯文案函数）。
func crossPreparingDetail(sourceProvider, destProvider string) string {
	return "这部片存放在" + providerLabel(sourceProvider) + "，你绑定的是" + providerLabel(destProvider) +
		"：正在转存到你的" + providerLabel(destProvider) + "，转存完成后即可播放"
}

// crossFailedDetail 对齐 _cross_failed_detail（同/跨分支共用）。
func crossFailedDetail(destProvider string, job *transferJob) string {
	if job != nil && strings.TrimSpace(job.ErrorDetail) != "" {
		return "转存到你的" + providerLabel(destProvider) + "失败：" + strings.TrimSpace(job.ErrorDetail)
	}
	return "转存到你的" + providerLabel(destProvider) + "失败，不走共享播放：请稍后重试或联系管理员"
}

// maybePromoteInflightJob 对齐 _maybe_promote_inflight_job。
func (s *Server) maybePromoteInflightJob(ctx context.Context, job *transferJob) {
	if job == nil || job.Status != "pending" {
		return
	}
	if job.Trigger == "prefetch" || job.Trigger == "store_want" {
		_, _ = s.pool.Exec(ctx, `UPDATE emby_transfer_jobs SET trigger='playback' WHERE id=$1`, job.ID)
	}
}

// gateRetriggerBudgetOK 对齐 _gate_retrigger_budget_ok：24h 窗内同桶
// failed 行 + gate_rebuild 行合计 < 2（跨 provider 追加 dest 过滤）。
func (s *Server) gateRetriggerBudgetOK(ctx context.Context, itemID, userID int64, dest string) bool {
	q := `SELECT COUNT(*) FROM emby_transfer_jobs WHERE item_id=$1 AND owner_scope='user' AND owner_ref=$2
		AND (cooldown_until > now() OR (cooldown_until IS NULL AND created_at >= now() - make_interval(secs => $3)))
		AND (status='failed' OR gate_rebuild IS TRUE)`
	args := []any{itemID, strconv.FormatInt(userID, 10), throttleWindowSec}
	if dest != "" {
		q += ` AND dest_drive_id=$4`
		args = append(args, dest)
	}
	var n int64
	if err := s.pool.QueryRow(ctx, q, args...).Scan(&n); err != nil {
		return false
	}
	return n < 2
}

// retriggerFailedJob 对齐 _retrigger_failed_job。
func (s *Server) retriggerFailedJob(ctx context.Context, it *s5Item, userID int64, provider string, job *transferJob, cross bool, dest string) transferVerdict {
	if !s.gateRetriggerBudgetOK(ctx, it.ID, userID, dest) {
		return transferVerdict{Verdict: "failed", Reason: "retriable", JobID: &job.ID}
	}
	var newID int64
	var terr *transferError
	if cross {
		newID, terr = s.createCrossProviderJob(ctx, it, userID, provider, "playback", true, destProviderOfDest(dest), true)
	} else {
		newID, terr = s.createUserJob(ctx, it, userID, provider, "playback", true, true)
	}
	if terr != nil {
		if terr.Kind == "throttled" {
			return transferVerdict{Verdict: "preparing", Reason: "throttled", JobID: &job.ID, WaiverExhausted: terr.WaiverExhausted}
		}
		return transferVerdict{Verdict: "failed", Reason: terr.Kind, JobID: &job.ID}
	}
	return transferVerdict{Verdict: "preparing", Reason: "job_retriggered", JobID: &newID}
}

// rebuildDoneJob 对齐 _rebuild_done_job。
func (s *Server) rebuildDoneJob(ctx context.Context, it *s5Item, userID int64, provider string, job *transferJob, cross bool, dest string) transferVerdict {
	if !s.gateRetriggerBudgetOK(ctx, it.ID, userID, dest) {
		return transferVerdict{Verdict: "preparing", Reason: "throttled", JobID: &job.ID}
	}
	var newID int64
	var terr *transferError
	if cross {
		newID, terr = s.createCrossProviderJob(ctx, it, userID, provider, "playback", true, destProviderOfDest(dest), true)
	} else {
		newID, terr = s.createUserJob(ctx, it, userID, provider, "playback", true, true)
	}
	if terr != nil {
		if terr.Kind == "throttled" {
			return transferVerdict{Verdict: "preparing", Reason: "throttled", JobID: &job.ID, WaiverExhausted: terr.WaiverExhausted}
		}
		return transferVerdict{Verdict: "failed", Reason: terr.Kind, JobID: &job.ID}
	}
	return transferVerdict{Verdict: "preparing", Reason: "job_rebuilt", JobID: &newID}
}

// recentJobExists 对齐 _recent_job_exists（用户桶）。
func (s *Server) recentJobExists(ctx context.Context, itemID, userID int64) bool {
	var exists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM emby_transfer_jobs
		WHERE item_id=$1 AND owner_scope='user' AND owner_ref=$2
		AND (cooldown_until > now() OR (cooldown_until IS NULL AND created_at >= now() - make_interval(secs => $3))))`,
		itemID, strconv.FormatInt(userID, 10), throttleWindowSec).Scan(&exists)
	return err == nil && exists
}

// latestJobForDest 对齐 _latest_job_for_dest。
func (s *Server) latestJobForDest(ctx context.Context, itemID, userID int64, dest string) *transferJob {
	var j transferJob
	// created_at 可空口径：指针中转扫，NULL 按零值时间落值（R7 硬化）。
	var createdAt *time.Time
	err := s.pool.QueryRow(ctx, `SELECT id, status, COALESCE(trigger,''), COALESCE(error_kind,''), COALESCE(error_detail,''),
		COALESCE(dest_drive_id,''), COALESCE(provider,''), COALESCE(gate_rebuild,false), created_at, cooldown_until
		FROM emby_transfer_jobs WHERE item_id=$1 AND owner_scope='user' AND owner_ref=$2 AND dest_drive_id=$3
		ORDER BY id DESC LIMIT 1`, itemID, strconv.FormatInt(userID, 10), dest).
		Scan(&j.ID, &j.Status, &j.Trigger, &j.ErrorKind, &j.ErrorDetail, &j.DestDriveID, &j.Provider, &j.GateRebuild, &createdAt, &j.CooldownTill)
	if createdAt != nil {
		j.CreatedAt = *createdAt
	}
	if err != nil {
		return nil
	}
	return &j
}

// isCrossJob 对齐 _is_cross_job。
func isCrossJob(job *transferJob) bool {
	provider := strings.TrimSpace(job.Provider)
	dest := strings.TrimSpace(job.DestDriveID)
	if strings.HasPrefix(dest, "quark:") {
		return true
	}
	if provider == "drive" && strings.HasPrefix(dest, "pan115:") {
		return true
	}
	if provider == "pan115" && strings.HasPrefix(dest, "userdrive:") {
		return true
	}
	return false
}

// ensureUserCopyGate 对齐 ensure_user_copy_gate（裁决 + 决策留痕）。
func (s *Server) ensureUserCopyGate(ctx context.Context, it *s5Item, userID *int64, playSignConsume bool) transferVerdict {
	result := s.ensureUserCopyGateImpl(ctx, it, userID, playSignConsume)
	// 决策留痕异步：配置载荷组装 + INSERT 与响应无关，同步
	// 执行拖慢 PlaybackInfo；失败静默口径不变。
	safego.Go(s.log, "proto-transfer-gate-decision", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.noteGateDecision(ctx, result, it, userID)
	})
	return result
}

func (s *Server) ensureUserCopyGateImpl(ctx context.Context, it *s5Item, userID *int64, playSignConsume bool) (out transferVerdict) {
	defer func() {
		if r := recover(); r != nil {
			out = transferVerdict{Verdict: "error", Reason: "internal"}
		}
	}()
	if !s.transferMasterEnabled() {
		return transferVerdict{Verdict: "proceed", Reason: "master_off"}
	}
	if userID == nil {
		return transferVerdict{Verdict: "proceed", Reason: "no_user"}
	}
	uid := *userID
	if playSignConsume {
		return transferVerdict{Verdict: "proceed", Reason: "play_sign_consume"}
	}
	if strings.HasPrefix(strings.TrimSpace(it.FilePath), "byos://") {
		return transferVerdict{Verdict: "proceed", Reason: "byos_item"}
	}
	provider := s.itemProvider(ctx, it)
	if provider == "" {
		return transferVerdict{Verdict: "proceed", Reason: "unknown_provider"}
	}
	binding := s.activeBinding(ctx, uid, provider)
	if binding == nil {
		other := "drive"
		if provider == "drive" {
			other = "pan115"
		}
		if s.activeBinding(ctx, uid, other) == nil {
			return transferVerdict{Verdict: "proceed", Reason: "no_matching_binding"}
		}
		return s.crossProviderGate(ctx, it, uid, provider, other)
	}
	// 同 provider 分支。
	origFid := strings.TrimSpace(it.DriveFileID)
	if provider == "pan115" && origFid == "" {
		return transferVerdict{Verdict: "failed", Reason: "no_source_fid"}
	}
	if provider == "drive" && origFid == "" {
		return transferVerdict{Verdict: "failed", Reason: "no_drive_file"}
	}
	if v := s.newestReady(ctx, it.ID, "user", strconv.FormatInt(uid, 10)); v != nil && v.StaleCount < 1 {
		return transferVerdict{Verdict: "proceed", Reason: "has_ready_variant", Variant: v}
	}
	job := s.latestJob(ctx, it.ID, uid, nil)
	if job != nil {
		switch job.Status {
		case "pending", "running":
			s.maybePromoteInflightJob(ctx, job)
			return transferVerdict{Verdict: "preparing", Reason: "job_in_flight", JobID: &job.ID}
		case "failed":
			kind := job.ErrorKind
			switch {
			case kind == crossProviderDisabledKind && isCrossJob(job):
				// 关停期遗留跨单：不挡同 provider 建单，落到下方新建。
			case kind == "retriable":
				return s.retriggerFailedJob(ctx, it, uid, provider, job, false, "")
			case transferTerminalJobKinds[kind]:
				return transferVerdict{Verdict: "failed", Reason: kind, JobID: &job.ID,
					Detail: crossFailedDetail(provider, job)}
			case transferAuthTerminalKinds[kind] || kind == "insufficient_space":
				return transferVerdict{Verdict: "failed", Reason: kind, JobID: &job.ID,
					Detail: crossFailedDetail(provider, job)}
			default:
				return transferVerdict{Verdict: "preparing", Reason: "throttled", JobID: &job.ID}
			}
		case "done":
			if s.recentJobExists(ctx, it.ID, uid) {
				return s.rebuildDoneJob(ctx, it, uid, provider, job, false, "")
			}
			// done 且节流窗已过：落到下方重建。
		}
	}
	newID, terr := s.createUserJob(ctx, it, uid, provider, "playback", false, false)
	if terr != nil {
		if terr.Kind == "throttled" {
			v := transferVerdict{Verdict: "preparing", Reason: "throttled", WaiverExhausted: terr.WaiverExhausted}
			if terr.WaiverExhausted {
				v.Detail = waiverExhaustedDetail
			}
			return v
		}
		return transferVerdict{Verdict: "failed", Reason: terr.Kind}
	}
	return transferVerdict{Verdict: "preparing", Reason: "job_created", JobID: &newID}
}

// crossProviderGate 对齐 _ensure_user_copy_gate_impl 的跨 provider 分支。
func (s *Server) crossProviderGate(ctx context.Context, it *s5Item, uid int64, sourceProvider, destProvider string) transferVerdict {
	origFid := strings.TrimSpace(it.DriveFileID)
	if sourceProvider == "pan115" && origFid == "" {
		return transferVerdict{Verdict: "failed", Reason: "no_source_fid"}
	}
	if sourceProvider == "drive" && origFid == "" {
		return transferVerdict{Verdict: "failed", Reason: "no_drive_file"}
	}
	dest := ""
	scheme := ""
	if destProvider == "pan115" {
		dest = fmt.Sprintf("pan115:user-%d", uid)
		scheme = "pan115:"
	} else {
		dest = fmt.Sprintf("userdrive:%d", uid)
		scheme = "userdrive:"
	}
	preparingDetail := crossPreparingDetail(sourceProvider, destProvider)
	if v := s.newestReadyForScheme(ctx, uid, it.ID, scheme); v != nil && v.StaleCount < 1 {
		return transferVerdict{Verdict: "proceed", Reason: "has_ready_variant", Variant: v}
	}
	job := s.latestJobForDest(ctx, it.ID, uid, dest)
	if job != nil {
		switch job.Status {
		case "pending", "running":
			s.maybePromoteInflightJob(ctx, job)
			return transferVerdict{Verdict: "preparing", Reason: "job_in_flight", JobID: &job.ID, Detail: preparingDetail}
		case "failed":
			kind := job.ErrorKind
			switch {
			case kind == crossProviderDisabledKind:
				if s.crossProviderEnabled(ctx) {
					out := s.retriggerFailedJob(ctx, it, uid, sourceProvider, job, true, dest)
					if out.Verdict == "preparing" && out.Detail == "" {
						out.Detail = preparingDetail
					}
					return out
				}
				return transferVerdict{Verdict: "failed", Reason: kind, JobID: &job.ID, Detail: crossProviderDisabledDetail}
			case kind == "retriable":
				return s.retriggerFailedJob(ctx, it, uid, sourceProvider, job, true, dest)
			case transferTerminalJobKinds[kind]:
				return transferVerdict{Verdict: "failed", Reason: kind, JobID: &job.ID,
					Detail: crossFailedDetail(destProvider, job)}
			case transferAuthTerminalKinds[kind] || kind == "insufficient_space":
				return transferVerdict{Verdict: "failed", Reason: kind, JobID: &job.ID,
					Detail: crossFailedDetail(destProvider, job)}
			default:
				return transferVerdict{Verdict: "preparing", Reason: "throttled", JobID: &job.ID, Detail: preparingDetail}
			}
		case "done":
			if s.recentJobExists(ctx, it.ID, uid) {
				return s.rebuildDoneJob(ctx, it, uid, sourceProvider, job, true, dest)
			}
		}
	}
	newID, terr := s.createCrossProviderJob(ctx, it, uid, sourceProvider, "playback", false, destProvider, false)
	if terr != nil {
		if terr.Kind == "throttled" {
			detail := preparingDetail
			if terr.WaiverExhausted {
				detail = waiverExhaustedDetail
			}
			return transferVerdict{Verdict: "preparing", Reason: "throttled", Detail: detail, WaiverExhausted: terr.WaiverExhausted}
		}
		return transferVerdict{Verdict: "failed", Reason: terr.Kind, Detail: terr.Detail}
	}
	return transferVerdict{Verdict: "preparing", Reason: "job_created", JobID: &newID, Detail: preparingDetail}
}

// ---- 决策留痕 -----------------------------------------------------------------

// transferConfigPayload 对齐 transfer_variant.transfer_config_payload。
func (s *Server) transferConfigPayload(ctx context.Context) map[string]any {
	intOr := func(key string, def, lo, hi int64) int64 {
		if v := s.sysConfigInt(ctx, key); v != nil {
			return clampI64(*v, lo, hi)
		}
		return def
	}
	lane := intOr("transfer_fast_lane_concurrency", 8, 1, 32)
	if v := s.sysConfigInt(ctx, "transfer_fast_lane_concurrency"); v == nil {
		if raw := strings.TrimSpace(os.Getenv("TRANSFER_WORKER_CONCURRENCY")); raw != "" {
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
				lane = clampI64(n, 1, 16)
			}
		}
	}
	perOwner := intOr("transfer_per_owner_inflight", 2, 1, 16)
	pausedJSON, _ := json.Marshal(s.transferPausedCategories(ctx))
	return map[string]any{
		"cross_provider_transfer_enabled":      s.crossProviderEnabled(ctx),
		"transfer_cross_lane_concurrency":      intOr("transfer_cross_lane_concurrency", 2, 1, 8),
		"transfer_series_preheat_enabled":      s.sysConfigBool(ctx, "transfer_series_preheat_enabled", true),
		"transfer_series_preheat_daily_max":    intOr("transfer_series_preheat_daily_max", 2, 1, 16),
		"transfer_series_preheat_next_count":   intOr("transfer_series_preheat_next_count", 3, 1, 10),
		"transfer_cross_aging_sec":             intOr("transfer_cross_aging_sec", 1800, 60, 86400),
		"transfer_fast_lane_concurrency":       lane,
		"transfer_per_owner_inflight":          perOwner,
		"transfer_manifest_accounting_enabled": s.sysConfigBool(ctx, "transfer_manifest_accounting_enabled", true),
		"transfer_manifest_takeover_enabled":   s.sysConfigBool(ctx, "transfer_manifest_takeover_enabled", true),
		"transfer_rebind_waiver_window_days":   intOr("transfer_rebind_waiver_window_days", 7, 1, 365),
		"transfer_rebind_waiver_max_uses":      intOr("transfer_rebind_waiver_max_uses", 1, 1, 20),
		"transfer_paused_categories":           string(pausedJSON),
	}
}

// transferPausedCategories 对齐 coerce_paused_categories(strict=False) 的
// 读口径：坏条目跳过、去重。
func (s *Server) transferPausedCategories(ctx context.Context) []map[string]any {
	raw := s.shared.ExactConfigValue(ctx, "transfer_paused_categories", "")
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []map[string]any{}
	}
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return []map[string]any{}
	}
	list, ok := parsed.([]any)
	if !ok {
		return []map[string]any{}
	}
	out := []map[string]any{}
	seen := map[string]bool{}
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		provider, _ := m["provider"].(string)
		kind, _ := m["error_kind"].(string)
		provider = strings.TrimSpace(provider)
		kind = strings.TrimSpace(kind)
		if provider == "" || kind == "" {
			continue
		}
		key := provider + "|" + kind
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, map[string]any{"provider": provider, "error_kind": kind})
	}
	return out
}

// noteGateDecision 对齐 _note_gate_decision + transfer_decisions.note_decision
// （独立写、失败静默）。
func (s *Server) noteGateDecision(ctx context.Context, result transferVerdict, it *s5Item, userID *int64) {
	defer func() { _ = recover() }()
	policy := map[string]any{"master_enabled": s.transferMasterEnabled()}
	for k, v := range s.transferConfigPayload(ctx) {
		policy[k] = v
	}
	canon := canonicalJSON(policy)
	sum := sha256.Sum256([]byte(canon))
	var jobIDVal any
	var execRef any
	if result.JobID != nil {
		jobIDVal = *result.JobID
		execRef = strconv.FormatInt(*result.JobID, 10)
	}
	var userVal any
	if userID != nil {
		userVal = *userID
	}
	candidates := map[string]any{
		"item_id": it.ID, "user_id": userVal, "verdict": result.Verdict,
		"reason": result.Reason, "job_id": jobIDVal,
	}
	candJSON, _ := json.Marshal(candidates)
	_, _ = s.pool.Exec(ctx, `INSERT INTO transfer_decision_rounds
		(scope, resource_key, policy_hash, candidates_json, decision, reason, execution_ref, created_at)
		VALUES ('transfer_gate', $1, $2, $3, $4, $5, $6, now())`,
		fmt.Sprintf("item:%d", it.ID), hex.EncodeToString(sum[:]), string(candJSON),
		trimTo(result.Verdict, 60), nullableStr(trimTo(result.Reason, 120)), execRef)
}

func trimTo(v string, n int) string {
	r := []rune(v)
	if len(r) > n {
		return string(r[:n])
	}
	return v
}
