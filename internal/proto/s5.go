package proto

// S5 播放面（规格 §6.2/§6.3）：PlaybackInfo 编排 + 两层门禁执法 +
// play_sign 签发/消费。编排逐段对齐 emby_server/api.py 的
// playback_info：可见性 → 付费墙 → 资格门（含被拒留痕）→ 探针入队
// → 剧级落集 → 交付计划/预热 spawn → 基础体缓存 → 签名地址 → 变体
// 清单 → 副本源 → 一等会话 → 转存门禁 → 用户副本直链/额度改道 →
// 描述子 → 流量门 → 回包。门禁判定本体在 s5_gate.go、转存裁决机在
// s5_transfer.go、额度探针在 s5_quota.go、授权闸在 s5_license.go。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/envx"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
)

// ---- 进程级字段 -------------------------------------------------------------

type s5Fields struct {
	gateCache       *gateCache
	redis           *workers.RedisMini
	variantsEnabled bool
	firstClass      bool
	startedAt       time.Time
	trafficMu       sync.Mutex
	trafficCache    map[int64]trafficCacheEntry
	planMu          sync.Mutex
	planInflight    map[string]bool
	warmLast        map[int64]time.Time
	probeMu         sync.Mutex
	probeInflight   map[int64]bool
	mountMu         sync.Mutex
	mountCache      map[int64]mountCacheEntry
	realmMu         sync.Mutex
	realmID         *int64
	realmSet        bool
	realmAt         time.Time
	accessMu        sync.Mutex
	accessLast      map[string]time.Time
	// prewarm 是起播预热状态（去重登记 + 全局并发闸，s5_prewarm.go）。
	prewarm *prewarmState
}

func (s *Server) initS5Fields() {
	f := &s5Fields{
		gateCache:     &gateCache{},
		trafficCache:  map[int64]trafficCacheEntry{},
		planInflight:  map[string]bool{},
		warmLast:      map[int64]time.Time{},
		probeInflight: map[int64]bool{},
		mountCache:    map[int64]mountCacheEntry{},
		accessLast:    map[string]time.Time{},
		prewarm:       newPrewarmState(),
		startedAt:     time.Now(),
	}
	if v := os.Getenv("PLAY_VARIANTS_ENABLED"); v != "" {
		// play_variants.py import 时读一次：不在 ("0","false","False","") 即开。
		f.variantsEnabled = v != "0" && v != "false" && v != "False"
	}
	if v := os.Getenv("PLAY_SESSION_FIRST_CLASS_ENABLED"); v != "" {
		// play_session.py：不在 ("", "0", "false", "no", "off") 即开。
		f.firstClass = v != "0" && v != "false" && v != "no" && v != "off"
	}
	redisMini, err := workers.RedisFromURL(s.cfg.Get("REDIS_URL", ""))
	if err == nil {
		f.redis = redisMini
	}
	s.s5 = f
	// s5_gate.go / s5_transfer.go / s5_quota.go 用的别名字段。
	s.s5GateCache = f.gateCache
	s.s5Redis = f.redis
	s.s5TrafficMu = &f.trafficMu
	s.s5TrafficCache = f.trafficCache
}

func itoa(v int) string { return strconv.Itoa(v) }

func tokenHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func hideMediaPath() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("EMBY_HIDE_MEDIA_PATH")))
	if v == "" {
		v = "1"
	}
	return v != "0" && v != "false" && v != "no" && v != "off"
}

// ---- 按需探测入队（probe_worker.maybe_enqueue） ------------------------------

type probeRow struct {
	Status       string
	Priority     int64
	Attempts     int64
	NextRetryAt  *time.Time
	LastError    string
	VideoCodec   string
	DurationTks  int64
	LastProbedAt *time.Time
	DeletedAt    *time.Time
	MergedIntoID *int64
}

func probeItemTypes() map[string]bool {
	raw := os.Getenv("PROBE_ITEM_TYPES")
	if raw == "" {
		raw = "movie,episode"
	}
	out := map[string]bool{}
	for _, t := range strings.Split(raw, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out[t] = true
		}
	}
	if len(out) == 0 {
		out["movie"] = true
		out["episode"] = true
	}
	return out
}

func probeMaxAttempts() int64 {
	return int64(envx.IntPlain(os.Getenv("PROBE_MAX_ATTEMPTS"), 3))
}

// probeMaybeEnqueue 异步版：入队判定（1 查 + 可能 1 写）与
// PlaybackInfo 响应无关，同步执行纯拖慢起播；同条目在途去重，
// 后台脱钩 ctx 执行原判定。语义差异仅时序（毫秒级延后）。
func (s *Server) probeMaybeEnqueue(ctx context.Context, it *s5Item) {
	if s.s5 == nil {
		s.probeMaybeEnqueueSync(ctx, it)
		return
	}
	f := s.s5
	f.probeMu.Lock()
	if f.probeInflight[it.ID] {
		f.probeMu.Unlock()
		return
	}
	f.probeInflight[it.ID] = true
	f.probeMu.Unlock()
	go func() {
		defer func() {
			f.probeMu.Lock()
			delete(f.probeInflight, it.ID)
			f.probeMu.Unlock()
			_ = recover()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.probeMaybeEnqueueSync(ctx, it)
	}()
}

// probeMaybeEnqueueSync 对齐 probe_worker.maybe_enqueue（吞异常、
// 只写 emby_items 的 probe_* 列）。
func (s *Server) probeMaybeEnqueueSync(ctx context.Context, it *s5Item) {
	defer func() { _ = recover() }()
	if !envx.FlagPresentLookup("PROBE_ONDEMAND_ENABLED", true) {
		return
	}
	var pr probeRow
	var codec, lastErr *string
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(probe_status,''), COALESCE(probe_priority,0),
		COALESCE(probe_attempts,0), probe_next_retry_at, probe_last_error, video_codec,
		COALESCE(duration_ticks,0), last_probed_at, deleted_at, merged_into_id
		FROM emby_items WHERE id=$1`, it.ID).Scan(&pr.Status, &pr.Priority, &pr.Attempts,
		&pr.NextRetryAt, &lastErr, &codec, &pr.DurationTks, &pr.LastProbedAt, &pr.DeletedAt, &pr.MergedIntoID)
	if err != nil {
		return
	}
	if lastErr != nil {
		pr.LastError = *lastErr
	}
	if codec != nil {
		pr.VideoCodec = *codec
	}
	needs := s.probeNeedsItem(it, &pr)
	backfill := false
	if !needs {
		if !s.probeNeedsStreamBackfill(ctx, it, &pr) {
			return
		}
		backfill = true
	}
	if pr.Status == "probing" {
		return
	}
	if pr.Status == "pending" {
		if pr.Priority >= 1000 {
			return
		}
		// 配额退避中不许插队。
		if pr.NextRetryAt != nil && pr.NextRetryAt.After(time.Now()) &&
			strings.HasPrefix(pr.LastError, "[quota]") {
			return
		}
		_, _ = s.pool.Exec(ctx, `UPDATE emby_items SET probe_priority=1000, probe_next_retry_at=NULL WHERE id=$1`, it.ID)
		return
	}
	if pr.Attempts >= probeMaxAttempts() {
		return
	}
	prio := pr.Priority
	if prio < 1000 {
		prio = 1000
	}
	if backfill {
		_, _ = s.pool.Exec(ctx, `UPDATE emby_items SET probe_status='pending', probe_priority=$2,
			probe_next_retry_at=NULL, probe_attempts=0 WHERE id=$1`, it.ID, prio)
		return
	}
	_, _ = s.pool.Exec(ctx, `UPDATE emby_items SET probe_status='pending', probe_priority=$2,
		probe_next_retry_at=NULL WHERE id=$1`, it.ID, prio)
}

func (s *Server) probeNeedsItem(it *s5Item, pr *probeRow) bool {
	if !probeItemTypes()[it.Type] {
		return false
	}
	if strings.TrimSpace(it.FilePath) == "" {
		return false
	}
	// 合并副本（merged_into_id 非空但未软删）也有自己的文件与独立
	// MediaSource，播放它时照常按需入队探测。
	if pr.DeletedAt != nil {
		return false
	}
	if pr.VideoCodec == "" {
		return true
	}
	return !(pr.DurationTks > 0) && pr.LastProbedAt == nil
}

func (s *Server) probeNeedsStreamBackfill(ctx context.Context, it *s5Item, pr *probeRow) bool {
	// 与 ClaimRows 第二分支同口径：done 之外，被 Triage 标 skipped
	// 或已在 pending 但尚未探过的行（含合并副本）播放时也可提权补流。
	if pr.Status != "done" && pr.Status != "skipped" && pr.Status != "pending" {
		return false
	}
	if pr.DeletedAt != nil {
		return false
	}
	if !probeItemTypes()[it.Type] {
		return false
	}
	if strings.TrimSpace(it.FilePath) == "" || pr.VideoCodec == "" {
		return false
	}
	// _STREAMS_PERSISTED_SINCE = Python 进程启动时刻；Go 侧用本进程
	// 启动时刻等价（两侧同为「本次进程起来之前探的才算老」）。
	// 从未探过（last_probed_at 为空）同样算补流候选：与 ClaimRows
	// 第二分支同口径，否则被 Triage 误标 done 的从未探过行播放时
	// 也不排队补流（2026-12-12 step90 续单）。
	if pr.LastProbedAt != nil && !pr.LastProbedAt.Before(s.s5.startedAt) {
		return false
	}
	var has bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM emby_media_streams
		WHERE item_id=$1 AND is_external IS NOT TRUE)`, it.ID).Scan(&has)
	return err == nil && !has
}

// ---- 交付计划（delivery_plan.py） ---------------------------------------------

func (s *Server) deliveryPlanEnabled(ctx context.Context) bool {
	raw := s.shared.ExactConfigValue(ctx, "delivery_plan_enabled", "")
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return true
	}
	return raw != "0" && raw != "false" && raw != "no" && raw != "off"
}

func (s *Server) deliveryPlanTTL(ctx context.Context) int {
	raw := s.shared.ExactConfigValue(ctx, "delivery_plan_ttl_sec", "")
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 600
	}
	if v < 30 {
		return 30
	}
	if v > 3600 {
		return 3600
	}
	return v
}

// spawnEnsurePlan 对齐 delivery_plan.spawn_ensure_plan（后台建计划、
// 同键在途去重、失败静默）。
func (s *Server) spawnEnsurePlan(userID, itemID int64) {
	f := s.s5
	key := strconv.FormatInt(userID, 10) + ":" + strconv.FormatInt(itemID, 10)
	f.planMu.Lock()
	if f.planInflight[key] {
		f.planMu.Unlock()
		return
	}
	f.planInflight[key] = true
	f.planMu.Unlock()
	go func() {
		defer func() {
			f.planMu.Lock()
			delete(f.planInflight, key)
			f.planMu.Unlock()
			_ = recover()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		s.ensurePlan(ctx, userID, itemID)
	}()
}

// spawnWarmupFirstSegment PlaybackInfo 起播预热：后台解析挂载
// 目标并只预热最小一段（relay WarmupBytes 缺省 1MiB）进热缓存，
// 客户端随后取流首段命中、不再自付冷开。省额度口径：只一段、
// 不整文件；同条目 10 分钟冷却去重（PlaybackInfo 会被反复调）；
// 门禁已在调用点通过才 spawn；失败静默、绝不拖 PlaybackInfo。
func (s *Server) spawnWarmupFirstSegment(item *readapi.Item) {
	if s.s7 == nil || s.s7.relayInst == nil || item == nil {
		return
	}
	filePath := derefStr(item.FilePath)
	fid := strings.TrimSpace(derefStr(item.DriveFileID))
	if !isMountPath(filePath) || fid == "" {
		return
	}
	f := s.s5
	if f == nil {
		return
	}
	f.planMu.Lock()
	if last, ok := f.warmLast[item.ID]; ok && time.Since(last) < 10*time.Minute {
		f.planMu.Unlock()
		return
	}
	if f.warmLast == nil {
		f.warmLast = map[int64]time.Time{}
	}
	f.warmLast[item.ID] = time.Now()
	f.planMu.Unlock()
	var sizeHint int64
	if item.Size != nil {
		sizeHint = *item.Size
	}
	go func() {
		defer func() { _ = recover() }()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		anchor := s.itemAnchorOf(ctx, item.ID)
		anchorMount, _ := s.resolveAnchorMount(ctx, item, anchor)
		target, err := s.resolvePlayTarget(ctx, filePath, anchorMount)
		if err != nil || target.Kind != "url" {
			return
		}
		headers := http.Header{}
		for k, v := range target.Headers {
			headers.Set(k, v)
		}
		s.s7.relayInst.ScheduleMountWarmup("mount:"+fid, target.Value, headers, sizeHint)
	}()
}

func (s *Server) ensurePlan(ctx context.Context, userID, itemID int64) {
	if !s.deliveryPlanEnabled(ctx) {
		return
	}
	// 有新鲜计划直接回。
	var expires *time.Time
	err := s.pool.QueryRow(ctx, `SELECT expires_at FROM playback_delivery_plans
		WHERE user_id=$1 AND item_id=$2`, userID, itemID).Scan(&expires)
	if err == nil && expires != nil && expires.After(time.Now()) {
		return
	}
	it, err := s.shared.ItemByID(ctx, itemID)
	if err != nil || it == nil {
		return
	}
	legs := []map[string]any{}
	// user_copy_ready 腿（与 _newest_ready user 分支同口径）。
	readyLeg := false
	if v := s.newestReady(ctx, itemID, "user", strconv.FormatInt(userID, 10)); v != nil {
		legs = append(legs, map[string]any{
			"leg": "user_copy_ready", "state": "ready",
			"variant_id": v.ID, "variant_drive_id": v.VariantDriveID,
		})
		readyLeg = true
	}
	// user_copy_preparing 腿（ready 时互斥跳过）。
	if !readyLeg {
		var jobID int64
		var jobStatus string
		err := s.pool.QueryRow(ctx, `SELECT id, status FROM emby_transfer_jobs
			WHERE item_id=$1 AND owner_scope='user' AND owner_ref=$2 AND status IN ('pending','running')
			ORDER BY id DESC LIMIT 1`, itemID, strconv.FormatInt(userID, 10)).Scan(&jobID, &jobStatus)
		if err == nil {
			leg := map[string]any{
				"leg": "user_copy_preparing", "state": "preparing",
				"job_id": jobID, "job_status": jobStatus,
			}
			var size, committed *int64
			err := s.pool.QueryRow(ctx, `SELECT size, committed_offset FROM transfer_deliveries
				WHERE job_id=$1`, jobID).Scan(&size, &committed)
			if err == nil && size != nil && *size > 0 && committed != nil {
				pct := int(*committed * 100 / *size)
				if pct < 0 {
					pct = 0
				}
				if pct > 100 {
					pct = 100
				}
				leg["progress_pct"] = pct
			}
			legs = append(legs, leg)
		}
	}
	// mount_direct 腿。
	if s.mountDirectAvailable(ctx, it) {
		legs = append(legs, map[string]any{"leg": "mount_direct", "state": "ready"})
	}
	legs = append(legs, map[string]any{"leg": "legacy", "state": "fallback"})
	now := time.Now()
	expiresAt := now.Add(time.Duration(s.deliveryPlanTTL(ctx)) * time.Second)
	plan := map[string]any{
		"user_id": userID, "item_id": itemID, "legs": legs,
		"computed_at": now.Format("2006-01-02T15:04:05"),
		"expires_at":  expiresAt.Format("2006-01-02T15:04:05"),
	}
	payload, _ := json.Marshal(plan)
	// upsert + computed_at 单调守卫（对齐 _persist_plan 主路径）。
	_, _ = s.pool.Exec(ctx, `INSERT INTO playback_delivery_plans (user_id, item_id, plan_json, computed_at, expires_at)
		VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (user_id, item_id) DO UPDATE SET plan_json=EXCLUDED.plan_json,
			computed_at=EXCLUDED.computed_at, expires_at=EXCLUDED.expires_at
		WHERE playback_delivery_plans.computed_at <= EXCLUDED.computed_at`,
		userID, itemID, string(payload), now, expiresAt)
}

// mountDirectAvailable 对齐 mount_serving.resolve_local_file 的
// engages + 文件在位（计划层口径：异常/缺失一律按未命中）。
func (s *Server) mountDirectAvailable(ctx context.Context, it *readapi.Item) bool {
	if it.FilePath == nil {
		return false
	}
	mountID, rel, ok := parseMountPath(*it.FilePath)
	if !ok {
		return false
	}
	// serving 总开关（默认开）+ 白名单 + 本地根。
	raw := s.shared.ExactConfigValue(ctx, "mount_serving_enabled", "")
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw != "" && (raw == "0" || raw == "false" || raw == "no" || raw == "off") {
		return false
	}
	idsRaw := s.shared.ExactConfigValue(ctx, "mount_serving_mount_ids", "")
	whitelisted := false
	for _, part := range strings.Split(idsRaw, ",") {
		if v, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && v == mountID {
			whitelisted = true
		}
	}
	if !whitelisted {
		return false
	}
	rootsRaw := s.shared.ExactConfigValue(ctx, "mount_serving_local_roots", "")
	root := parseLocalRoots(rootsRaw)[mountID]
	if root == "" {
		return false
	}
	m := s.mountByID(ctx, mountID)
	if m == nil || !m.Enabled {
		return false
	}
	local := filepath.Join(root, strings.TrimPrefix(rel, "/"))
	st, err := os.Stat(local)
	return err == nil && !st.IsDir()
}

// parseLocalRoots 对齐 mount_serving.parse_local_roots
// （格式：每行/逗号分隔的 mount_id=路径）。
func parseLocalRoots(raw string) map[int64]string {
	out := map[int64]string{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' }) {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		id, err := strconv.ParseInt(strings.TrimSpace(k), 10, 64)
		if err != nil {
			continue
		}
		out[id] = strings.TrimSpace(v)
	}
	return out
}

// ---- 播放取用事件（play_access_events.py） -------------------------------------

// notePlayAccess 对齐 note_play_access：进程内 10 秒同键节流、写失败
// 静默；binding_id 缺省解析该用户首个 active drive 绑定行。
func (s *Server) notePlayAccess(ctx context.Context, userID, itemID *int64, entry, action, result, reason string) {
	defer func() { _ = recover() }()
	key := ""
	if userID != nil {
		key += strconv.FormatInt(*userID, 10)
	}
	key += "|"
	if itemID != nil {
		key += strconv.FormatInt(*itemID, 10)
	}
	key += "|" + entry + "|" + action + "|" + result + "|" + reason
	f := s.s5
	f.accessMu.Lock()
	if last, ok := f.accessLast[key]; ok && time.Since(last) < 10*time.Second {
		f.accessMu.Unlock()
		return
	}
	f.accessLast[key] = time.Now()
	f.accessMu.Unlock()
	var bindingID *int64
	if userID != nil {
		if b := s.activeBinding(ctx, *userID, "drive"); b != nil {
			bindingID = &b.ID
		}
	}
	_, _ = s.pool.Exec(ctx, `INSERT INTO drive_play_access_events
		(user_id, binding_id, item_id, entry, action, result, reason, detail, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'',now())`,
		userID, bindingID, itemID, trimTo(entry, 20), trimTo(action, 40),
		trimTo(result, 40), trimTo(reason, 200))
}

// ---- 一等会话（play_session.create_session） ------------------------------------

// createPlaySession 对齐 play_session.create_session；失败回 ""。
func (s *Server) createPlaySession(ctx context.Context, user *readapi.User, it *readapi.Item, variant, deviceID string) string {
	serverID := tokenHex(16)
	var dev any
	if d := deviceID; d != "" {
		if len(d) > 100 {
			d = d[:100]
		}
		dev = d
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO emby_playback_sessions
		(session_key, server_session_id, user_id, item_id, variant, device_id,
		 lease_identity, awaiting_first_report, remote_addr, start_time, last_update_at)
		VALUES ($1,$1,$2,$3,$4,$5,$6,true,NULL,now(),now())`,
		serverID, user.ID, it.ID, nullableStr(variant), dev, "ses:"+serverID)
	if err != nil {
		return ""
	}
	return serverID
}

// ---- 源健康（playback_source_health.py） -----------------------------------------

func (s *Server) itemSourceAvailable(ctx context.Context, it *s5Item) bool {
	if !envx.FlagPresentLookup("LIBRARY_SOURCE_HEALTH_ENABLED", false) {
		return true
	}
	// 试点范围（env 清单为空 = 全部在范围内）。
	pilotRaw := os.Getenv("LIBRARY_SOURCE_HEALTH_PILOT_LIBRARY_IDS")
	if strings.TrimSpace(pilotRaw) != "" {
		inScope := false
		for _, part := range strings.Split(pilotRaw, ",") {
			if v, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && it.LibraryID != nil && v == *it.LibraryID {
				inScope = true
			}
		}
		if !inScope {
			return true
		}
	}
	mountID, rel, ok := parseMountPath(it.FilePath)
	if !ok || it.LibraryID == nil {
		return true
	}
	rows, err := s.pool.Query(ctx, `SELECT id, COALESCE(sub_path,'/') FROM library_sources
		WHERE library_id=$1 AND mount_id=$2`, *it.LibraryID, mountID)
	if err != nil {
		return true
	}
	defer rows.Close()
	var bestID *int64
	bestLen := -1
	for rows.Next() {
		var id int64
		var sub string
		if err := rows.Scan(&id, &sub); err != nil {
			return true
		}
		sub = strings.TrimSuffix(sub, "/")
		if sub == "" {
			sub = "/"
		}
		matched, length := false, -1
		if sub == "/" {
			matched, length = true, 0
		} else if rel == sub || strings.HasPrefix(rel, sub+"/") {
			matched, length = true, len(sub)
		}
		if matched && length > bestLen {
			bestLen = length
			bestID = &id
		}
	}
	if bestID == nil {
		return true
	}
	var state *string
	err = s.pool.QueryRow(ctx, `SELECT availability_state FROM library_source_health
		WHERE library_source_id=$1`, *bestID).Scan(&state)
	if err != nil || state == nil {
		return true
	}
	return *state == "Active"
}

// ---- 变体信号 ----------------------------------------------------------------

// driveMountIDForItem 对齐 api._drive_mount_id_for_item：可定位回
// drive_id（config.drive_id 覆盖 > path 的 drive:<id>），否则 ""。
func (s *Server) driveMountIDForItem(ctx context.Context, it *s5Item) string {
	mountID, rel, ok := parseMountPath(it.FilePath)
	if !ok {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(rel), ".strm") {
		return ""
	}
	m := s.mountByID(ctx, mountID)
	if m == nil || !m.Enabled || m.MountType != "drive" {
		return ""
	}
	cfg := mountConfig(m)
	if v, ok := cfg["drive_id"]; ok {
		if str, ok := v.(string); ok && strings.TrimSpace(str) != "" {
			return strings.TrimSpace(str)
		}
	}
	if strings.HasPrefix(m.Path, "drive:") {
		return strings.TrimSpace(strings.TrimPrefix(m.Path, "drive:"))
	}
	return ""
}

// mountCanGeneratePlayTarget 对齐 api._mount_can_generate_play_target：
// 非 mount 路径/挂载不存在回 nil；其余按类型能力表。
func (s *Server) mountCanGeneratePlayTarget(ctx context.Context, it *s5Item) *bool {
	mountID, _, ok := parseMountPath(it.FilePath)
	if !ok {
		return nil
	}
	m := s.mountByID(ctx, mountID)
	if m == nil {
		return nil
	}
	can := false
	switch m.MountType {
	case "local", "115", "drive", "rclone", "yun139":
		can = true
	}
	return &can
}

// user115DirectAvailable 对齐 api._user115_direct_available：
// user_bindings.get_active_binding 对已下线 provider 恒 None → 本信号
// 在现行口径下恒 False（挂载 115 检查保留，逐字对齐判定顺序）。
func (s *Server) user115DirectAvailable(ctx context.Context, it *s5Item, userID int64) bool {
	mountID, _, ok := parseMountPath(it.FilePath)
	if !ok {
		return false
	}
	m := s.mountByID(ctx, mountID)
	if m == nil || m.MountType != "115" {
		return false
	}
	return s.userBindingsActive(ctx, userID, "pan115") != nil
}

// userBindingsActive 对齐 user_bindings.get_active_binding：已下线
// provider（pan115/quark）恒 None；其余取最早 active 行 id。
func (s *Server) userBindingsActive(ctx context.Context, userID int64, provider string) *int64 {
	if provider == "pan115" || provider == "quark" {
		return nil
	}
	var id int64
	err := s.pool.QueryRow(ctx, `SELECT id FROM user_storage_bindings
		WHERE user_id=$1 AND provider=$2 AND status='active' ORDER BY id ASC LIMIT 1`,
		userID, provider).Scan(&id)
	if err != nil {
		return nil
	}
	return &id
}

// userDriveByosAvailable 对齐 api._user_drive_byos_available。
func (s *Server) userDriveByosAvailable(ctx context.Context, it *s5Item, userID int64) bool {
	if !strings.HasPrefix(it.FilePath, "byos://") {
		return false
	}
	if strings.TrimSpace(it.DriveFileID) == "" {
		return false
	}
	if !s.driveRelayEnabled(ctx) {
		return false
	}
	rest := strings.TrimPrefix(it.FilePath, "byos://")
	head, _, _ := strings.Cut(rest, "/")
	bindingID, err := strconv.ParseInt(head, 10, 64)
	if err != nil {
		return false
	}
	var rowUser int64
	var provider, status string
	err = s.pool.QueryRow(ctx, `SELECT user_id, provider, status FROM user_storage_bindings WHERE id=$1`,
		bindingID).Scan(&rowUser, &provider, &status)
	if err != nil {
		return false
	}
	return rowUser == userID && provider == "drive" && status == "active"
}

// userDriveByosQuotaKnown 对齐 api._user_drive_byos_quota_known（只读
// 探针明细缓存）。
func (s *Server) userDriveByosQuotaKnown(ctx context.Context, it *s5Item, userID int64) bool {
	fid := strings.TrimSpace(it.DriveFileID)
	if fid == "" {
		return false
	}
	detail := s.usercopyQuotaProbeDetail(ctx, userID, fid)
	return detail["page"] == "quota"
}

// userCopyRelayAvailable 对齐 api._user_copy_relay_available。
func (s *Server) userCopyRelayAvailable(ctx context.Context, it *s5Item, userID int64) bool {
	if strings.TrimSpace(it.DriveFileID) == "" {
		return false
	}
	if !s.usercopyQuotaRelayFallbackEnabled(ctx) {
		return false
	}
	_, variant := s.resolvePlayFileID(ctx, userID, it)
	return variant != nil && isUserDriveCopyVariant(variant)
}

func isUserDriveCopyVariant(v *readyVariant) bool {
	if v == nil || v.OwnerScope != "user" {
		return false
	}
	return strings.HasPrefix(v.VariantDriveID, "userdrive:")
}

// ---- 策略开关（playback_strategy.py） -------------------------------------------

func (s *Server) driveDirectEnabled(ctx context.Context) bool {
	return s.shared.DriveDirectPlayEnabled(ctx)
}

func (s *Server) driveRelayEnabled(ctx context.Context) bool {
	return s.shared.DirectBoolConfig(ctx, "drive_relay_enabled", false, true)
}

// mountDirectPlayEnabled 是挂载源 mount:// 的 302 直链开关（默认开：
// 挂载条目优先下发直链，不能直连时自动回落挂载中继）。直查库不进
// 60 秒热读缓存，管理员在后台切换后出流节点立即生效。
func (s *Server) mountDirectPlayEnabled(ctx context.Context) bool {
	return s.shared.DirectBoolConfig(ctx, "mount_direct_play_enabled", true, false)
}

// mountDirectCandidate 判断条目的挂载类型是否可能产出可下发直链
// （local 本机目录只能服务端直读，不下发 mount_direct 变体）。
func (s *Server) mountDirectCandidate(ctx context.Context, it *s5Item) bool {
	mountID, _, ok := parseMountPath(it.FilePath)
	if !ok {
		return false
	}
	m := s.mountByID(ctx, mountID)
	if m == nil {
		return false
	}
	switch m.MountType {
	case "rclone", "drive", "115", "yun139":
		return true
	}
	return false
}

func (s *Server) byosDirectGrayEnabled(ctx context.Context) bool {
	return s.shared.StoreBoolConfig(ctx, "byos_direct_gray_enabled", false, true)
}

func (s *Server) usercopyQuotaRelayFallbackEnabled(ctx context.Context) bool {
	return s.shared.StoreBoolConfig(ctx, "usercopy_quota_relay_fallback_enabled", true, false)
}

// ---- 流地址改写（stream_accel.rewrite_playback_urls_unified） -----------------------

// rewritePlaybackURLsUnified 对齐 stream_accel 口径：流节点 > 加速
// 域名 > 原样；异常回落原样。
func (s *Server) rewritePlaybackURLsUnified(ctx context.Context, streamURL, base string) string {
	defer func() { _ = recover() }()
	if out, hit := s.rewriteViaStreamNode(ctx, streamURL, base); hit {
		return out
	}
	domain := s.streamAccelDomain(ctx)
	if domain != "" {
		baseTrim := strings.TrimSuffix(base, "/")
		if baseTrim != "" && strings.HasPrefix(streamURL, baseTrim) {
			rest := streamURL[len(baseTrim):]
			if rest == "" || rest[0] == '/' || rest[0] == '?' || rest[0] == '#' {
				return "https://" + domain + rest
			}
		}
	}
	return streamURL
}

// streamAccelDomain 对齐 stream_accel.get_effective_domain：开关开
// （缺省开）且域名合法才回域名。
func (s *Server) streamAccelDomain(ctx context.Context) string {
	enabledRaw := s.shared.ExactConfigValue(ctx, "stream_accel_enabled", "true")
	enabled := false
	switch strings.ToLower(strings.TrimSpace(enabledRaw)) {
	case "1", "true", "yes", "on":
		enabled = true
	}
	if !enabled {
		return ""
	}
	raw := s.shared.ExactConfigValue(ctx, "stream_accel_domain", "")
	domain := normalizeAccelDomain(raw)
	if domain == "" || !validAccelDomain(domain) {
		return ""
	}
	return domain
}

// normalizeAccelDomain 对齐 stream_accel.normalize_domain。
func normalizeAccelDomain(raw string) string {
	text := strings.ToLower(strings.TrimSpace(raw))
	if strings.Contains(text, "://") {
		text = strings.SplitN(text, "://", 2)[1]
	}
	text = strings.SplitN(text, "/", 2)[0]
	text = strings.SplitN(text, "?", 2)[0]
	if strings.HasPrefix(text, "[") {
		return ""
	}
	if strings.Contains(text, ":") {
		text = strings.SplitN(text, ":", 2)[0]
	}
	return strings.TrimSuffix(text, ".")
}

func validAccelDomain(domain string) bool {
	if domain == "" || len(domain) > 253 || domain == "localhost" {
		return false
	}
	// 纯 IP 拒绝（加速域名必须是域名）。
	parts := strings.Split(domain, ".")
	if len(parts) == 4 {
		allNum := true
		for _, p := range parts {
			if _, err := strconv.Atoi(p); err != nil {
				allNum = false
			}
		}
		if allNum {
			return false
		}
	}
	for _, ch := range domain {
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '.') {
			return false
		}
	}
	return strings.Contains(domain, ".")
}

// healthyStreamNodes 对齐 node_health.pick_node 的候选集：先按
// 健康表过滤（无记录默认健康），全不健康时降级回全部节点。
func healthyStreamNodes(nodes []streamNode, health map[string]bool) []streamNode {
	if len(health) == 0 || len(nodes) == 0 {
		return nodes
	}
	out := make([]streamNode, 0, len(nodes))
	for _, n := range nodes {
		if h, known := health[n.url]; known && !h {
			continue
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nodes
	}
	return out
}

// streamNodeHealth 读 nodehealth 工人发布的探活表（s5Redis）；
// 读不到回 nil（全默认健康）。
func (s *Server) streamNodeHealth(ctx context.Context) map[string]bool {
	if s.s5Redis == nil {
		return nil
	}
	raw, ok, err := s.s5Redis.Get(ctx, workers.StreamNodeHealthKey)
	if err != nil || !ok {
		return nil
	}
	var states map[string]struct {
		Healthy bool `json:"healthy"`
	}
	if err := json.Unmarshal([]byte(raw), &states); err != nil {
		return nil
	}
	out := make(map[string]bool, len(states))
	for url, st := range states {
		out[url] = st.Healthy
	}
	return out
}

// rewriteViaStreamNode 对齐 stream_nodes.rewrite_playback_urls：
// 节点配置（SystemConfig stream_nodes JSON）默认本机单节点，
// pick 后须公网可达才改写；多节点加权随机（两侧同为随机，不可对拍
// 钉死——夹具不配节点时恒未命中）。候选先经探活表过滤（对齐
// pick_node 的 healthy_nodes，全不健康降级回全部）。
func (s *Server) rewriteViaStreamNode(ctx context.Context, streamURL, base string) (string, bool) {
	nodes := healthyStreamNodes(s.streamNodes(ctx), s.streamNodeHealth(ctx))
	if len(nodes) == 0 {
		return streamURL, false
	}
	node := nodes[0]
	if len(nodes) > 1 {
		// 加权随机：与 Python random.uniform 口径同为不可复现选择。
		total := 0.0
		for _, n := range nodes {
			total += n.weight
		}
		r := randFloat() * total
		upto := 0.0
		node = nodes[len(nodes)-1]
		for _, n := range nodes {
			upto += n.weight
			if r <= upto {
				node = n
				break
			}
		}
	}
	nodeBase := strings.TrimSuffix(node.url, "/")
	if nodeBase == "" || !isPublicNodeURL(nodeBase) {
		return streamURL, false
	}
	baseTrim := strings.TrimSuffix(base, "/")
	if baseTrim == "" || sameOrigin(nodeBase, baseTrim) {
		return streamURL, false
	}
	if !strings.HasPrefix(streamURL, baseTrim) {
		return streamURL, false
	}
	rest := streamURL[len(baseTrim):]
	if rest != "" && rest[0] != '/' && rest[0] != '?' && rest[0] != '#' {
		return streamURL, false
	}
	out := nodeBase + rest
	if out == streamURL {
		return streamURL, false
	}
	return out, true
}

type streamNode struct {
	url    string
	weight float64
}

func (s *Server) streamNodes(ctx context.Context) []streamNode {
	raw, _ := s.gateConfigValue(ctx, "stream_nodes")
	if strings.TrimSpace(raw) != "" {
		var list []map[string]any
		if err := json.Unmarshal([]byte(raw), &list); err == nil && len(list) > 0 {
			out := make([]streamNode, 0, len(list))
			for _, e := range list {
				u, _ := e["url"].(string)
				w := 100.0
				if wf, ok := e["weight"].(float64); ok {
					w = wf
				}
				out = append(out, streamNode{url: u, weight: w})
			}
			return out
		}
	}
	return []streamNode{{url: "http://127.0.0.1:8000", weight: 100}}
}

func isPublicNodeURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "localhost" {
		return false
	}
	if ip := parseIPv4(host); ip != nil {
		return !ipLoopback(ip) && !ipPrivate(ip) && !ipReserved(ip)
	}
	return true
}

func sameOrigin(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// ---- 网络助手 ---------------------------------------------------------------

func randFloat() float64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	v := uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24 |
		uint64(b[4])<<32 | uint64(b[5])<<40 | uint64(b[6])<<48 | uint64(b[7])<<56
	return float64(v>>11) / (1 << 53)
}

func parseIPv4(host string) []byte {
	parts := strings.Split(host, ".")
	if len(parts) != 4 {
		return nil
	}
	out := make([]byte, 4)
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || v > 255 {
			return nil
		}
		out[i] = byte(v)
	}
	return out
}

func ipLoopback(ip []byte) bool { return ip[0] == 127 }
func ipPrivate(ip []byte) bool {
	return ip[0] == 10 || (ip[0] == 172 && ip[1] >= 16 && ip[1] <= 31) || (ip[0] == 192 && ip[1] == 168)
}
func ipReserved(ip []byte) bool {
	return ip[0] == 0 || ip[0] >= 240 || (ip[0] == 169 && ip[1] == 254)
}

// ---- 团队池流量助手（traffic_quota.usage_summary 团队分支） -----------------------

type teamTrafficRow struct {
	ID                  int64
	OwnerID             int64
	PlanTrafficBytes    *int64
	PlanPeriodAnchorDay *int64
	PlanStartedAt       *time.Time
}

// eligibleTeamRow 与 eligibleTeam 同归属口径，取完整行（供流量池）。
// 返回 (行, 是否命中, 错误)：DB 读失败必须上抛（调用方 fail-closed），
// 查无团队（ErrNoRows / 未命中）不是错，回 (nil, false, nil)。
// 旧口径把一切错误吞成“无团队”，死库时门禁会滑到个人口径、再因
// 配额读不到判“无限额”放行（批 10 #239 第 8 项）。
func (s *Server) eligibleTeamRow(ctx context.Context, userID int64) (*teamTrafficRow, bool, error) {
	scan := func(q string, args ...any) (*teamTrafficRow, bool, error) {
		var row teamTrafficRow
		var status string
		var expires *time.Time
		err := s.pool.QueryRow(ctx, q, args...).Scan(&row.ID, &row.OwnerID, &status,
			&row.PlanTrafficBytes, &row.PlanPeriodAnchorDay, &row.PlanStartedAt, &expires)
		if err != nil {
			if err == pgx.ErrNoRows {
				return nil, false, nil
			}
			return nil, false, err
		}
		if status != "active" || expires == nil || !expires.After(readapi.NowWall()) {
			return nil, false, nil
		}
		return &row, true, nil
	}
	const cols = `id, owner_id, status, plan_traffic_bytes, plan_period_anchor_day, plan_started_at, plan_expires_at`
	if row, ok, err := scan(`SELECT `+cols+` FROM teams WHERE owner_id = $1 AND status != 'dissolved' ORDER BY id DESC LIMIT 1`, userID); err != nil || ok {
		return row, ok, err
	}
	// 团长占位：团长团队存在（未解散）即占位，不再看成员归属——与
	// eligibleTeam 的两步法等价：先判团长行是否存在。
	var ownerTeamExists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM teams WHERE owner_id=$1 AND status != 'dissolved')`, userID).Scan(&ownerTeamExists)
	if err != nil {
		return nil, false, err
	}
	if ownerTeamExists {
		return nil, false, nil
	}
	// L-062：JOIN 形态下 id 在 teams/team_members 两表都有，裸 id
	// 二义 100% 报错（错误被吞→成员误判无团队）；列一律 t. 限定。
	// 其余列（owner_id/status/plan_*）逐字核对仅 teams 有，不二义，
	// 一并限定防 team_members 后续加列再撞名。
	return scan(`SELECT t.id, t.owner_id, t.status, t.plan_traffic_bytes, t.plan_period_anchor_day, t.plan_started_at, t.plan_expires_at
		FROM teams t JOIN team_members m ON m.team_id = t.id
		WHERE m.user_id = $1 AND t.status != 'dissolved' LIMIT 1`, userID)
}

// teamPeriod 对齐 traffic_quota.team_period：锚点日＝
// plan_period_anchor_day 或 plan_started_at 之日或 1。
func teamPeriod(team *teamTrafficRow, now time.Time) (time.Time, time.Time) {
	anchor := int64(1)
	if team.PlanPeriodAnchorDay != nil {
		anchor = *team.PlanPeriodAnchorDay
	} else if team.PlanStartedAt != nil {
		anchor = int64(team.PlanStartedAt.Day())
	}
	if anchor < 1 {
		anchor = 1
	}
	if anchor > 31 {
		anchor = 31
	}
	return periodBounds(int(anchor), now)
}

func (s *Server) teamPoolUserIDs(ctx context.Context, teamID, ownerID int64) ([]int64, error) {
	pool := []int64{ownerID}
	rows, err := s.pool.Query(ctx, `SELECT user_id FROM team_members WHERE team_id=$1`, teamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[int64]bool{ownerID: true}
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err == nil && !seen[uid] {
			seen[uid] = true
			pool = append(pool, uid)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return pool, nil
}

func (s *Server) userByID(ctx context.Context, userID int64) *readapi.User {
	var u readapi.User
	var parent *int64
	err := s.pool.QueryRow(ctx, `SELECT id, COALESCE(username,''), COALESCE(is_active,true),
		COALESCE(is_staff,false), parent_user_id, COALESCE(admin_role,'')
		FROM web_users WHERE id=$1`, userID).Scan(&u.ID, &u.Username, &u.IsActive, &u.IsStaff, &parent, &u.AdminRole)
	if err != nil {
		return nil
	}
	u.ParentUserID = parent
	return &u
}

// userEntitlement 对齐 subscriptions.get_user_entitlement：有效订阅
// （end_date 倒序第一）的套餐权益 JSON 中取键；只有正整数算数。
// 返回 (值, 是否命中, 错误)：订阅查询失败 / 权益 JSON 损坏都上抛
// （调用方 fail-closed）；查无订阅（ErrNoRows）不是错，回
// (0, false, nil)。旧口径把一切错误吞成“无权益”，死库时配额判
// nil → “无限额”放行（批 10 #239 第 8 项）。
func (s *Server) userEntitlement(ctx context.Context, userID int64, key string) (int64, bool, error) {
	var entRaw *string
	err := s.pool.QueryRow(ctx, `SELECT sp.entitlements FROM user_subscriptions us
		JOIN subscription_plans sp ON sp.id = us.plan_id
		WHERE us.user_id=$1 AND us.status='active' AND us.end_date > now()
		ORDER BY us.end_date DESC LIMIT 1`, userID).Scan(&entRaw)
	if err != nil {
		if err == pgx.ErrNoRows {
			return 0, false, nil
		}
		return 0, false, err
	}
	if entRaw == nil {
		return 0, false, nil
	}
	var ent map[string]any
	if err := json.Unmarshal([]byte(*entRaw), &ent); err != nil {
		return 0, false, err
	}
	v, ok := ent[key]
	if !ok {
		return 0, false, nil
	}
	switch n := v.(type) {
	case float64:
		if n > 0 {
			return int64(n), true, nil
		}
	case json.Number:
		if iv, err := n.Int64(); err == nil && iv > 0 {
			return iv, true, nil
		}
	}
	return 0, false, nil
}

// ---- 剧级落集（api._resolve_series_playback_episode） -----------------------------

func (s *Server) resolveSeriesPlaybackEpisode(ctx context.Context, user *readapi.User, series *readapi.Item) *readapi.Item {
	rows, err := s.pool.Query(ctx, `SELECT id FROM emby_items
		WHERE series_id=$1 AND item_type='episode' AND COALESCE(is_hidden,false)=false
		  AND merged_into_id IS NULL AND file_path IS NOT NULL AND file_path != ''
		ORDER BY season_number ASC NULLS LAST, episode_number ASC NULLS LAST, id ASC`, series.ID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	scope := s.shared.ScopeIDs(ctx, user)
	var first *readapi.Item
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil
		}
		ep, err := s.shared.ItemByID(ctx, id)
		if err != nil || ep == nil {
			continue
		}
		if scope != nil && (ep.LibraryID == nil || !scope[*ep.LibraryID]) {
			continue
		}
		if first == nil {
			first = ep
		}
		played := false
		var p *bool
		err = s.pool.QueryRow(ctx, `SELECT played FROM emby_user_media_data WHERE user_id=$1 AND item_id=$2`,
			user.ID, id).Scan(&p)
		if err == nil && p != nil {
			played = *p
		}
		if !played {
			return ep
		}
	}
	return first
}

// ---- 副本源（api._copy_version_sources） -------------------------------------------

func (s *Server) copyVersionSources(ctx context.Context, r *http.Request, user *readapi.User,
	item *readapi.Item, baseURL, apiKey string, maxBitrate int64) []map[string]any {
	group := s.shared.VersionGroupItemsOf(ctx, item)
	if len(group) <= 1 {
		return nil
	}
	scope := s.shared.ScopeIDs(ctx, user)
	out := []map[string]any{}
	for _, ver := range group {
		if ver.ID == item.ID {
			continue
		}
		if scope != nil && (ver.LibraryID == nil || !scope[*ver.LibraryID]) {
			continue
		}
		if ver.FilePath == nil || strings.TrimSpace(*ver.FilePath) == "" {
			continue
		}
		src := s.shared.MediaSourceBase(ctx, user, ver, baseURL)
		if src == nil {
			continue
		}
		streamURL, cExp, cSign := s.shared.SignedStreamURL(ctx, user, ver, baseURL, apiKey, true)
		if !(s.driveDirectEnabled(ctx) && ver.DriveFileID != nil && strings.TrimSpace(*ver.DriveFileID) != "") {
			streamURL = s.rewritePlaybackURLsUnified(ctx, streamURL, baseURL)
		}
		src["DirectStreamUrl"] = streamURL
		// 字幕补尾用副本自己的签名（与主源同处理）。
		fixSubtitleAuthFull(src, apiKey, user.ID, cExp, cSign)
		if hideMediaPath() {
			delete(src, "Path")
		}
		eff := s.shared.EffectiveBitrateOf(ver)
		src["SupportsDirectPlay"] = true
		src["SupportsDirectStream"] = eff != nil && *eff > 0 && *eff <= maxBitrate
		src["SupportsTranscoding"] = false
		src["DirectPlayUrl"] = streamURL
		src["DirectStreamUrl"] = streamURL
		delete(src, "TranscodingUrl")
		label := s.shared.VersionLabel(ver)
		baseName, _ := src["Name"].(string)
		if baseName == "" && ver.Name != nil {
			baseName = *ver.Name
		}
		if baseName != "" {
			src["Name"] = baseName + " · " + label
		} else {
			src["Name"] = label
		}
		out = append(out, src)
	}
	return out
}

// ---- 用户副本直链（api._apply_usercopy_direct 一段） -------------------------------

// retainLocalStreamURL 对齐 playback_helpers._retain_local_stream_url：
// 两 URL 都指向本站流地址且相同才清空 RequiredHttpHeaders。
func retainLocalStreamURL(source map[string]any) bool {
	du, _ := source["DirectStreamUrl"].(string)
	pu, _ := source["DirectPlayUrl"].(string)
	if du == "" || pu == "" || du != pu {
		return false
	}
	if !isLocalStreamURL(du) {
		return false
	}
	source["RequiredHttpHeaders"] = map[string]any{}
	return true
}

func isLocalStreamURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	p := u.Path
	return strings.Contains(p, "/emby/videos/") && strings.Contains(p, "/stream")
}

// applyUsercopyDirect 对齐 api._apply_usercopy_direct(db, user,
// source, fid)：ensure_user_copy_public 依赖密封凭据解封 + Drive
// API 授权，Go 侧未移植凭据解封（登记 DV），在凭据不可用时
// Python 同样回 False——此处恒回 False、不改源。
func (s *Server) applyUsercopyDirect(ctx context.Context, user *readapi.User, source map[string]any, fid string) bool {
	return false
}

// noteUsercopyIssued 对齐 transfer_variant.note_usercopy_issued
// （独立短会话、永不抛；via 由调用方给）。applyUsercopyDirect 恒
// False 时不会被调用；保留实现供 S7 收口时接线。
// created_at 显式写 now()（MB-17）：该列是 Python ORM 侧默认
// （default=datetime.now、写路径更显式传 now），无 DB 默认，
// 漏写落库即 NULL；守卫见 mb17_test.go。
func (s *Server) noteUsercopyIssued(ctx context.Context, userID, itemID int64, variantID *int64, fid, via string) {
	defer func() { _ = recover() }()
	_, _ = s.pool.Exec(ctx, `INSERT INTO emby_direct_issue_logs
		(user_id, item_id, variant_id, variant_file_id, via, created_at) VALUES ($1,$2,$3,$4,$5,now())`,
		userID, itemID, variantID, fid, via)
	if variantID != nil {
		_, _ = s.pool.Exec(ctx, `UPDATE emby_transfer_variants SET last_played_at=now() WHERE id=$1`, *variantID)
	}
}

// ---- 流量门应用（api._apply_traffic_gate_to_sources） -------------------------------

// applyTrafficGateToSources 对齐 api._apply_traffic_gate_to_sources：
// 用尽时摘 metered 源（全摘光 → 403 详情）；描述子按 kind 独立过滤
// （源未变也过滤）。
func (s *Server) applyTrafficGateToSources(ctx context.Context, userID int64,
	sources []map[string]any, descriptors []map[string]any) ([]map[string]any, []map[string]any, map[string]any) {
	if len(sources) == 0 {
		return sources, descriptors, nil
	}
	if !s.userTrafficExhausted(ctx, userID) {
		return sources, descriptors, nil
	}
	kept := dropMeteredSources(sources)
	if len(kept) == 0 {
		return kept, descriptors, map[string]any{
			"error_code": "TRAFFIC_EXHAUSTED",
			"message":    trafficExhaustedMessage,
		}
	}
	keptDesc := descriptors
	if descriptors != nil {
		keptDesc = make([]map[string]any, 0, len(descriptors))
		for _, d := range descriptors {
			kind, _ := d["kind"].(string)
			if !variantIsMetered(kind) {
				keptDesc = append(keptDesc, d)
			}
		}
	}
	return kept, keptDesc, nil
}

// ---- PlaybackInfo 编排 --------------------------------------------------------

func s5ItemOf(it *readapi.Item) *s5Item {
	out := &s5Item{ID: it.ID, GUID: it.GUID, Type: it.ItemType, LibraryID: it.LibraryID}
	if it.FilePath != nil {
		out.FilePath = *it.FilePath
	}
	if it.DriveFileID != nil {
		out.DriveFileID = *it.DriveFileID
	}
	out.SeriesID = it.SeriesID
	out.ParentID = it.ParentID
	return out
}

// requestMaxBitrate 对齐 playback_info 的 max_bitrate 计算：
// body.MaxStreamingBitrate → body.DeviceProfile.MaxStreamingBitrate
// → 120_000_000。
func requestMaxBitrate(payload map[string]any) int64 {
	toInt := func(v any) int64 {
		switch n := v.(type) {
		case float64:
			return int64(n)
		case string:
			if iv, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
				return iv
			}
		}
		return 0
	}
	if v := toInt(payload["MaxStreamingBitrate"]); v != 0 {
		return v
	}
	if dp, ok := payload["DeviceProfile"].(map[string]any); ok {
		if v := toInt(dp["MaxStreamingBitrate"]); v != 0 {
			return v
		}
	}
	return 120_000_000
}

// playbackInfoBaseCacheKey 是 PlaybackInfo 基础体缓存键的唯一
// 构造点（起播预热预填与 PlaybackInfo 读取共用，防两处拼键
// 漂移导致预热填了个寂寞）。
func playbackInfoBaseCacheKey(guid, baseURL string) string {
	baseSum := sha256.Sum256([]byte(baseURL))
	return "pi2:" + guid + ":" + hex.EncodeToString(baseSum[:6])
}

func (s *Server) handlePlaybackInfo(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user := authUser(r)
	guid := r.PathValue("item_id")
	item, status, detail := s.shared.RequireVisibleItem(ctx, user, guid)
	if status != 0 {
		writeDetail(w, status, detail)
		return
	}
	// 第一层付费墙。
	if ge := s.ensurePlaybackAllowedReq(ctx, r, user); ge != nil {
		writeDetail(w, ge.Status, ge.Detail)
		return
	}
	s5it := s5ItemOf(item)
	// 第二层资格门（binding_required_for_item 恒 True）。
	// 注意：Python playback_info 调 ensure_binding_playback_allowed_
	// for_item 时不传 request——已下发签名豁免在 PlaybackInfo 不生效
	// （豁免只在传 request 的取流端点，S7 面），这里传 nil 对齐。
	if ge := s.ensureBindingPlaybackAllowedForItem(ctx, user, nil, item.GUID); ge != nil {
		var uidPtr, itemPtr *int64
		uid := user.ID
		uidPtr = &uid
		itemPtr = &item.ID
		s.notePlayAccess(ctx, uidPtr, itemPtr, "playback_info", "gate_reject", "denied", ge.Detail)
		writeDetail(w, ge.Status, ge.Detail)
		return
	}
	s.probeMaybeEnqueue(ctx, s5it)
	isPlayback := strings.ToLower(r.URL.Query().Get("IsPlayback")) == "true"
	if item.FilePath == nil || strings.TrimSpace(*item.FilePath) == "" {
		resolved := false
		if item.ItemType == "series" && isPlayback {
			if ep := s.resolveSeriesPlaybackEpisode(ctx, user, item); ep != nil {
				item = ep
				s5it = s5ItemOf(item)
				resolved = true
			}
		}
		if !resolved {
			writeJSON(w, http.StatusOK, map[string]any{
				"MediaSources":  []any{},
				"PlaySessionId": tokenHex(8),
			})
			return
		}
	}
	// 交付计划 + 起播预热（后台 spawn 点；预热本体属 S7 流面）。
	s.spawnEnsurePlan(user.ID, item.ID)
	s.spawnWarmupFirstSegment(item)
	// body 宽容解析（坏 JSON 按 {}）。
	payload := map[string]any{}
	if r.Body != nil {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if len(raw) > 0 {
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err == nil && body != nil {
				payload = body
			}
		}
	}
	maxBitrate := requestMaxBitrate(payload)
	baseURL := s.shared.ClientBaseURL(r)
	// 基础体缓存（只存 _media_source 基础体，字幕尾 ?api_key=）。
	// 基础体无用户字段（流/章节/容器），键按 guid+base 跨用户
	// 共享——旧键含 user 使每人首播必 miss，且不含 base 会把
	// 首个 host 的字幕地址喂给其它 host，一并修。
	cacheKey := playbackInfoBaseCacheKey(item.GUID, baseURL)
	var source map[string]any
	if raw, ok := s.cacheGet(ctx, cacheKey, ""); ok {
		var cached map[string]any
		if err := json.Unmarshal([]byte(raw), &cached); err == nil && cached != nil {
			source = cached
		}
	}
	if source == nil {
		built := s.shared.MediaSourceBase(ctx, user, item, baseURL)
		if built == nil {
			built = map[string]any{}
		}
		raw, _ := json.Marshal(built)
		s.cacheSet(ctx, cacheKey, string(raw), envx.IntPlain(os.Getenv("PLAYBACKINFO_CACHE_TTL"), 600), "")
		var detached map[string]any
		_ = json.Unmarshal(raw, &detached)
		source = detached
	}
	if hideMediaPath() {
		delete(source, "Path")
	}
	// 签名流地址（唯一构造点）：有 Emby 令牌回显时带 api_key，
	// 否则签发 uid/exp/sign 三件套。
	apiKey := s.shared.APIKeyFor(r)
	streamURL, signExp, signVal := s.shared.SignedStreamURL(ctx, user, item, baseURL, apiKey, true)
	source["DirectStreamUrl"] = streamURL
	// 字幕凭据补尾。
	fixSubtitleAuthFull(source, apiKey, user.ID, signExp, signVal)
	// 改写（drive_direct 开且有 fid 跳过）。
	if !(s.driveDirectEnabled(ctx) && s5it.DriveFileID != "") {
		source["DirectStreamUrl"] = s.rewritePlaybackURLsUnified(ctx, streamURL, baseURL)
	}
	effMain := s.shared.EffectiveBitrateOf(item)
	directMain := effMain != nil && *effMain > 0 && *effMain <= maxBitrate
	source["SupportsDirectPlay"] = true
	source["SupportsDirectStream"] = directMain
	source["SupportsTranscoding"] = false
	source["DirectPlayUrl"] = source["DirectStreamUrl"]
	delete(source, "TranscodingUrl")
	sources := []map[string]any{source}
	// 变体清单。
	var variants []variantDef
	if s.s5.variantsEnabled {
		signals := variantSignals{
			DriveMountLocatable:        s.driveMountIDForItem(ctx, s5it) != "",
			MountCanGeneratePlayTarget: s.mountCanGeneratePlayTarget(ctx, s5it),
			MountDirectCandidate:       s.mountDirectCandidate(ctx, s5it),
			User115DirectAvailable:     s.user115DirectAvailable(ctx, s5it, user.ID),
			UserDriveByosAvailable:     s.userDriveByosAvailable(ctx, s5it, user.ID),
			ByosQuotaKnown:             s.userDriveByosQuotaKnown(ctx, s5it, user.ID),
			UserCopyAvailable:          s.userCopyRelayAvailable(ctx, s5it, user.ID),
		}
		variants = s.listVariants(ctx, s5it, signals)
		if len(variants) > 0 && !s.itemSourceAvailable(ctx, s5it) {
			variants = nil
		}
		if len(variants) > 1 {
			surl, _ := source["DirectStreamUrl"].(string)
			dsOK, _ := source["SupportsDirectStream"].(bool)
			sources = buildMediaSources(source, variants, item.GUID, surl, dsOK, "")
		}
	}
	// 副本源追加。
	if copies := s.copyVersionSources(ctx, r, user, item, baseURL, apiKey, maxBitrate); len(copies) > 0 {
		sources = append(sources, copies...)
	}
	// 网页播放器音频转码兜底（2026-12-08）：只转音频、画面原码。
	// 追加在副本源之后、转存门禁之前——preparing/failed 与额度改道
	// 对全部源一视同仁，转码源不特殊。条件不满足时返回 nil，原样跳过。
	if ts := s.audioTranscodeSource(ctx, r, item, sources); ts != nil {
		sources = append(sources, ts)
	}
	// PlaySessionId。
	playSessionID := tokenHex(8)
	if s.s5.firstClass {
		variantName := ""
		if len(variants) > 0 {
			variantName = variants[0].Name
		}
		fields := parseSessionAuthHeader(r.Header.Get("X-Emby-Authorization"))
		if sid := s.createPlaySession(ctx, user, item, variantName, fields["DeviceId"]); sid != "" {
			playSessionID = sid
		}
	}
	// 转存门禁 + alt 段 + 描述子 + 流量门。
	var gateV transferVerdict
	verdict := ""
	quotaError := ""
	if len(sources) > 0 {
		gateV = s.ensureUserCopyGate(ctx, s5it, &user.ID, false)
		verdict = gateV.Verdict
		if verdict == "preparing" {
			// maybe_run_play_inline 的当场执行核心（claim_and_execute
			// _inline）属工人执行面，Go 侧未移植（登记 DV）：preparing
			// 保持，由工人队列兜底，与 Python 在开关关/不合格时的
			// 终态一致。
		}
		if verdict == "preparing" || verdict == "failed" {
			applyTransferStatus(sources, verdict)
		}
		for _, src := range sources {
			if _, ok := src["Readiness"]; !ok {
				if u, _ := src["DirectPlayUrl"].(string); u != "" {
					src["Readiness"] = "ready"
				} else {
					src["Readiness"] = "unavailable"
				}
			}
		}
		// alt 段：proceed 且直链开时，用户副本走额度探针裁决。
		if verdict == "proceed" {
			quotaError = s.playbackInfoAlt(ctx, user, s5it, gateV, sources)
		}
	}
	var descriptors []map[string]any
	if len(variants) > 0 {
		requiresTransfer := verdict == "preparing" || verdict == "failed" || gateV.Variant != nil
		descriptors = buildVariantDescriptors(variants, verdict, requiresTransfer)
	}
	// 首次播放预热 spawn 点（本体属 S7）。
	_ = isPlayback
	// 流量门（quotaError 在场时跳过）。
	if len(sources) > 0 && quotaError == "" {
		var terr map[string]any
		sources, descriptors, terr = s.applyTrafficGateToSources(ctx, user.ID, sources, descriptors)
		if terr != nil {
			writeJSON(w, http.StatusForbidden, map[string]any{"detail": terr})
			return
		}
	}
	payloadOut := map[string]any{
		"MediaSources":  sources,
		"PlaySessionId": playSessionID,
	}
	if descriptors != nil {
		payloadOut["PlaybackVariants"] = descriptors
	}
	if quotaError != "" {
		payloadOut["ErrorCode"] = "NoCompatibleStream"
		payloadOut["ErrorMessage"] = quotaError
	}
	writeJSON(w, http.StatusOK, httpx.StripNulls(payloadOut))
}

// playbackInfoAlt 对齐 playback_info 的 alt 段（仅用户 Drive 副本的
// 额度改道在本响应有可观察效果；直链制备注入口保留本站 /stream，
// _apply_usercopy_direct 恒 False 时无改动）。返回 quotaError 文案
// （"" = 无）。
func (s *Server) playbackInfoAlt(ctx context.Context, user *readapi.User, it *s5Item,
	gate transferVerdict, sources []map[string]any) string {
	defer func() { _ = recover() }()
	altFid, altVariant := preferUserVariant(gate, "", nil)
	if altFid == "" {
		altFid, altVariant = s.resolvePlayFileID(ctx, user.ID, it)
	}
	if altFid == "" || !s.driveDirectEnabled(ctx) {
		return ""
	}
	if !isUserDriveCopyVariant(altVariant) {
		return ""
	}
	verdict := s.probeUserCopyQuotaDecision(ctx, user.ID, altFid)
	detail := s.usercopyQuotaProbeDetail(ctx, user.ID, altFid)
	pageQuota := detail["page"] == "quota"
	if verdict != "quota" && verdict != "interstitial" && !pageQuota {
		// 未改道：用户副本播出准备（恒 False → 保留 /stream）。
		s.applyUsercopyDirect(ctx, user, sources[0], altFid)
		return ""
	}
	divert := verdict == "quota" || usercopyQuotaDivert(detail)
	if !divert {
		s.applyUsercopyDirect(ctx, user, sources[0], altFid)
		return ""
	}
	signalQuota := verdict == "quota" || pageQuota
	// 额度后路：后路开且有 active Drive 绑定 → 保留 /stream 入口。
	if s.usercopyQuotaRelayFallbackEnabled(ctx) && s.userBindingsActive(ctx, user.ID, "drive") != nil {
		return ""
	}
	for _, src := range sources {
		delete(src, "DirectPlayUrl")
		delete(src, "DirectStreamUrl")
		delete(src, "TranscodingUrl")
		delete(src, "Path")
		src["SupportsDirectPlay"] = false
		src["SupportsDirectStream"] = false
		src["RequiredHttpHeaders"] = map[string]any{}
	}
	if signalQuota {
		return usercopyQuotaDetail
	}
	return usercopyInterstitialDetail
}

// fixSubtitleAuthFull 对齐 playback_info 的字幕凭据补尾全口径：
// api_key 优先，否则用本次签发的 uid/exp/sign 三件套。
func fixSubtitleAuthFull(src map[string]any, apiKey string, userID, signExp int64, signVal string) {
	streams, ok := src["MediaStreams"].([]any)
	if !ok {
		return
	}
	var subAuth string
	if apiKey != "" {
		subAuth = "api_key=" + apiKey
	} else if signVal != "" {
		subAuth = "uid=" + strconv.FormatInt(userID, 10) + "&exp=" +
			strconv.FormatInt(signExp, 10) + "&sign=" + signVal
	}
	if subAuth == "" {
		return
	}
	for _, raw := range streams {
		st, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := st["Type"].(string); t != "Subtitle" {
			continue
		}
		du, _ := st["DeliveryUrl"].(string)
		if strings.HasSuffix(du, "?api_key=") {
			st["DeliveryUrl"] = du[:len(du)-len("api_key=")] + subAuth
		}
	}
}

// getPlayUser 对齐 auth.get_play_user（B4 决策级对拍与 S7 流面共用）：
// 签名三件套齐 + path item_id 在场时走签名消费腿，否则回落令牌鉴权。
func (s *Server) getPlayUser(ctx context.Context, r *http.Request, itemGUID string) (*readapi.User, int, string) {
	q := r.URL.Query()
	sign, exp, uid := q.Get("sign"), q.Get("exp"), q.Get("uid")
	if sign != "" && exp != "" && uid != "" && itemGUID != "" {
		if s.shared.HotlinkEnabledExact(ctx) {
			uidInt, err1 := strconv.ParseInt(uid, 10, 64)
			_, err2 := strconv.ParseInt(exp, 10, 64)
			if err1 != nil || err2 != nil {
				return nil, http.StatusForbidden, "播放签名无效"
			}
			if !s.shared.VerifyPlaySign(uid, itemGUID, exp, sign) {
				return nil, http.StatusForbidden, "播放签名无效或已过期"
			}
			u := s.userByID(ctx, uidInt)
			if u == nil || !u.IsActive {
				return nil, http.StatusUnauthorized, "用户不存在或已禁用"
			}
			return u, 0, ""
		}
	}
	return s.shared.Authenticate(ctx, r)
}

// parsePyJSONMap 解析 JSON 对象文本（坏 JSON 回空 map）。
func parsePyJSONMap(raw string) map[string]any {
	out := map[string]any{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err == nil && m != nil {
		return m
	}
	return out
}

// pyIntValue 对齐 Python int(v) 的宽容口径（权益数值字段）。
func pyIntValue(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case json.Number:
		iv, _ := n.Int64()
		return iv
	case string:
		iv, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
		if err == nil {
			return iv
		}
		if fv, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
			return int64(fv)
		}
	}
	return 0
}
