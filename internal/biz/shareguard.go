package biz

import (
	"context"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件移植 share_guard.py 的跨城市轨迹一半（note_activity）：
// 登录路径在 record_event 之后调用。同播检测（note_session）
// 属播放面、第 5 步已消费，本片不重搬（见规格 §14）。
// 配置读走 integrations.store 热读（bizcfg），默认值只在此处
// 定义一份，与 Python DEFAULTS 对齐。

var shareGuardDefaults = map[string]string{
	"share_travel_action":         "off",
	"share_travel_window_minutes": "30",
	"share_concurrent_action":     "off",
	"share_concurrent_limit":      "2",
	"share_guard_retention_days":  "90",
}

var shareGuardActionLabels = map[string]string{
	"off":     "关闭",
	"record":  "只记录",
	"alert":   "记录并告警",
	"enforce": "记录、告警并处置",
}

var shareGuardUnknownRegions = map[string]bool{
	"": true, "未知": true, "unknown": true, "unassigned": true, "n/a": true, "-": true,
}

func (s *Server) shareGuardRaw(ctx context.Context, key string) string {
	return strings.TrimSpace(s.cfg.GetString(ctx, key, shareGuardDefaults[key]))
}

func (s *Server) shareGuardAction(ctx context.Context, key string) string {
	v := strings.ToLower(s.shareGuardRaw(ctx, key))
	switch v {
	case "off", "record", "alert", "enforce":
		return v
	}
	return "off"
}

// shareGuardInt 对齐 share_guard._int：int(float(raw or 默认))
// 解析失败回默认，钳 [low, high]。
func (s *Server) shareGuardInt(ctx context.Context, key string, low, high int64) int64 {
	raw := s.shareGuardRaw(ctx, key)
	if raw == "" {
		raw = shareGuardDefaults[key]
	}
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		def, _ := strconv.ParseFloat(shareGuardDefaults[key], 64)
		n = def
	}
	v := int64(math.Trunc(n))
	if v < low {
		v = low
	}
	if v > high {
		v = high
	}
	return v
}

func (s *Server) travelAction(ctx context.Context) string {
	return s.shareGuardAction(ctx, "share_travel_action")
}

func (s *Server) travelWindowMinutes(ctx context.Context) int64 {
	return s.shareGuardInt(ctx, "share_travel_window_minutes", 1, 1440)
}

// cityOf 对齐 share_guard.city_of：查不到/占位地区 → ""。
func (s *Server) cityOf(ctx context.Context, ip string) string {
	v := strings.TrimSpace(ip)
	if v == "" {
		return ""
	}
	region := strings.TrimSpace(s.geoipRegionOf(ctx, v))
	if shareGuardUnknownRegions[strings.ToLower(region)] {
		return ""
	}
	return region
}

// ---- 告警节流（进程内，(user_id, kind) 10 分钟） ----

var (
	notifyThrottleMu sync.Mutex
	notifyThrottleAt = map[[2]any]time.Time{}
)

func shouldNotify(userID int64, kind string, now time.Time) bool {
	key := [2]any{userID, kind}
	notifyThrottleMu.Lock()
	defer notifyThrottleMu.Unlock()
	if last, ok := notifyThrottleAt[key]; ok && now.Sub(last) < 10*time.Minute {
		return false
	}
	if len(notifyThrottleAt) > 1024 {
		cutoff := now.Add(-10 * time.Minute)
		for k, stamp := range notifyThrottleAt {
			if stamp.Before(cutoff) {
				delete(notifyThrottleAt, k)
			}
		}
	}
	notifyThrottleAt[key] = now
	return true
}

// addShareGuardEvent 对齐 share_guard._add_event（一行独立落库）。
func (s *Server) addShareGuardEvent(ctx context.Context, q webauth.Querier, user *fullUser, kind, action, ip, region string, prevRegion *string, sessions int64, detail string, isBaseline bool) {
	if q == nil {
		q = s.pool
	}
	_, err := q.Exec(ctx,
		`INSERT INTO share_guard_events
			(user_id, username, kind, action, is_baseline, ip, region, prev_region, sessions, detail, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		user.ID,
		emptyToNil(truncRunes(user.Username, 64)),
		kind, action, isBaseline,
		emptyToNil(truncRunes(ip, 64)),
		emptyToNil(truncRunes(region, 100)),
		emptyToNil(truncRunes(strOrEmpty(prevRegion), 100)),
		sessions,
		emptyToNil(truncRunes(detail, 255)),
		webauth.NowWall(),
	)
	if err != nil {
		s.log.Warn("share guard event insert failed", "user", user.ID, "error", err)
	}
}

func strOrEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// notifyStaff 对齐 share_guard._notify_staff：给每位启用中的
// 管理员写一条站内信（同步落库），返回条数。
func (s *Server) notifyStaff(ctx context.Context, title, content string) int {
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM web_users WHERE is_staff IS TRUE AND is_active IS TRUE`)
	if err != nil {
		s.log.Warn("share guard staff query failed", "error", err)
		return 0
	}
	defer rows.Close()
	var staffIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			staffIDs = append(staffIDs, id)
		}
	}
	rows.Close()
	title = truncRunes(title, 200)
	for _, id := range staffIDs {
		if _, err := s.pool.Exec(ctx,
			`INSERT INTO station_messages
				(from_user_id, to_user_id, title, content, message_type, related_id, is_read, created_at)
			 VALUES (NULL, $1, $2, $3, 'share_guard', NULL, false, $4)`,
			id, title, content, webauth.NowWall()); err != nil {
			s.log.Warn("share guard notify insert failed", "staff", id, "error", err)
		}
	}
	return len(staffIDs)
}

// disableUserForShareGuard 对齐 share_guard._disable_user：
// 停用 + 吊销全部 emby 令牌 + 写 share_guard 安全日志，同事务。
// 吊销失败不拖垮停用（Python 吞异常）——Go 侧先独立执行吊销
// （失败仅记日志），再在事务内落停用与日志。
func (s *Server) disableUserForShareGuard(ctx context.Context, user *fullUser, detail string) {
	if _, err := s.pool.Exec(ctx,
		`UPDATE emby_api_tokens SET is_revoked = true WHERE user_id = $1`, user.ID); err != nil {
		s.log.Warn("share guard revoke emby tokens failed", "user", user.ID, "error", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.log.Warn("share guard disable begin failed", "user", user.ID, "error", err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`UPDATE web_users SET is_active = false, updated_at = $2 WHERE id = $1`,
		user.ID, webauth.NowWall()); err != nil {
		s.log.Warn("share guard disable update failed", "user", user.ID, "error", err)
		return
	}
	ev := loginEvent{
		UserID: &user.ID, Username: user.Username, Success: false,
		Reason: "share_guard", Detail: truncRunes(detail, 255),
	}
	if err := s.recordEventTx(ctx, tx, ev); err != nil {
		s.log.Warn("share guard disable log failed", "user", user.ID, "error", err)
	}
	if err := tx.Commit(ctx); err != nil {
		s.log.Warn("share guard disable commit failed", "user", user.ID, "error", err)
	}
}

type travelVerdict struct {
	Kind       string
	Action     string
	Region     string
	PrevRegion string
	Detail     string
	Blocked    bool
}

// noteActivity 对齐 share_guard.note_activity（commit=True
// 形态）：返回 nil = 无异常；Blocked=true 时调用方拒绝本次
// 登录（403）。
func (s *Server) noteActivity(ctx context.Context, user *fullUser, ip string) *travelVerdict {
	action := s.travelAction(ctx)
	if action == "off" || user.IsStaff {
		return nil
	}
	region := s.cityOf(ctx, ip)
	if region == "" {
		return nil
	}
	window := s.travelWindowMinutes(ctx)
	now := webauth.NowWall()

	// _latest_travel：该用户 kind=travel 最新一行。
	var prevRegion string
	var lastSeen *time.Time
	row := s.pool.QueryRow(ctx,
		`SELECT region, created_at FROM share_guard_events
		 WHERE user_id = $1 AND kind = 'travel'
		 ORDER BY created_at DESC LIMIT 1`, user.ID)
	var prevRegionPtr *string
	scanErr := row.Scan(&prevRegionPtr, &lastSeen)
	hasPrevious := scanErr == nil
	if prevRegionPtr != nil {
		prevRegion = *prevRegionPtr
	}
	inWindow := lastSeen != nil && !lastSeen.Before(now.Add(-time.Duration(window)*time.Minute))

	if !inWindow || prevRegion == region {
		if hasPrevious && prevRegion == region && inWindow {
			return nil // 同城窗口内节流
		}
		s.addShareGuardEvent(ctx, nil, user, "travel", action, ip, region, nil, 0,
			"当前所在："+region, true)
		return nil
	}

	gap := int64(now.Sub(*lastSeen).Seconds() / 60)
	ipShown := ip
	if ipShown == "" {
		ipShown = "—"
	}
	detail := strconv.FormatInt(window, 10) + " 分钟内出现在两个城市：" +
		prevRegion + " → " + region + "（间隔 " + strconv.FormatInt(gap, 10) +
		" 分钟，IP " + ipShown + "）"
	prevCopy := prevRegion
	s.addShareGuardEvent(ctx, nil, user, "travel", action, ip, region, &prevCopy, 0, detail, false)
	if (action == "alert" || action == "enforce") && shouldNotify(user.ID, "travel", now) {
		s.notifyStaff(ctx,
			"防共享：账号「"+user.Username+"」疑似跨城市使用",
			detail+"。处置档位："+shareGuardActionLabels[action]+"。可在后台「用户与账号 → 防共享」调整。")
	}
	if action == "enforce" {
		s.disableUserForShareGuard(ctx, user, detail)
	}
	return &travelVerdict{
		Kind: "travel", Action: action, Region: region,
		PrevRegion: prevRegion, Detail: detail, Blocked: action == "enforce",
	}
}
