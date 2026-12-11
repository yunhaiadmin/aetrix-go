package biz

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
)

// 本文件是 user_grants.py + GET /api/admin/user-grants/{user_id}
// （A9：只读授权卡片端点与服务层；发放/撤销的写路径不在本片，
// 归 S5b/S7——见规格 §14 的边界记录）。

// driveDirectPlayEnabled 对齐 playback_strategy 的开关口径
// （store.get_value 热读，读失败 fail-safe 为 True 由 GetString
// 的默认值承担）。
func (s *Server) driveDirectPlayEnabled(ctx context.Context) bool {
	raw := s.cfg.GetString(ctx, "drive_direct_play_enabled", "true")
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

func daysLeftCeil(end *time.Time, now time.Time) int64 {
	if end == nil {
		return 0
	}
	seconds := end.Sub(now).Seconds()
	if seconds <= 0 {
		return 0
	}
	return int64(math.Ceil(seconds / 86400))
}

// grantResources 对齐 user_grants._resources：只投影 6 键，
// 统计异常回全 None。
func (s *Server) grantResources(ctx context.Context, realmID int64) *PyObj {
	keys := []string{"libraries", "enabled_libraries", "items", "mounts", "nodes", "nodes_online"}
	out := newPyObj()
	stats, err := s.realmStats(ctx, s.pool, realmID)
	if err != nil {
		for _, k := range keys {
			out.Set(k, nil)
		}
		return out
	}
	for _, k := range keys {
		var n int64
		if v, ok := stats.Vals[k]; ok {
			if num, ok := v.(PyNum); ok {
				if parsed, ok2 := num.Int64(); ok2 {
					n = parsed
				}
			}
		}
		out.Set(k, PyNum{Raw: itoa64(n)})
	}
	return out
}

func (s *Server) grantCard(ctx context.Context, user *fullUser, realm *realmRow, legacyID int64, now time.Time) *PyObj {
	sub, _ := s.latestSubscription(ctx, s.pool, user.ID, realm.ID)
	grant := "none"
	if sub != nil {
		if sub.Status == "active" && sub.EndDate != nil && sub.EndDate.After(now) {
			grant = "subscription"
		} else {
			grant = "expired"
		}
	}
	subObj := newPyObj()
	if sub == nil {
		subObj.Set("subscription_id", nil)
		subObj.Set("plan_name", "")
		subObj.Set("start_date", nil)
		subObj.Set("end_date", nil)
		subObj.Set("days_left", PyNum{Raw: "0"})
		subObj.Set("auto_renew", false)
		subObj.Set("cancelled", false)
	} else {
		subObj.Set("subscription_id", PyNum{Raw: itoa64(sub.ID)})
		planName := "套餐 #" + itoa64(sub.PlanID)
		var name *string
		if err := s.pool.QueryRow(ctx,
			`SELECT name FROM subscription_plans WHERE id = $1`, sub.PlanID).Scan(&name); err == nil && name != nil {
			planName = *name
		}
		subObj.Set("plan_name", planName)
		subObj.Set("start_date", isoOrNil(sub.StartDate))
		subObj.Set("end_date", isoOrNil(sub.EndDate))
		subObj.Set("days_left", PyNum{Raw: itoa64(daysLeftCeil(sub.EndDate, now))})
		subObj.Set("auto_renew", sub.AutoRenew)
		subObj.Set("cancelled", sub.Status == "cancelled")
	}
	daysLeft := int64(0)
	if n, ok := subObj.Vals["days_left"].(PyNum); ok {
		daysLeft, _ = n.Int64()
	}
	expiring := grant == "subscription" && daysLeft > 0 && daysLeft <= 7
	state := "off"
	if expiring {
		state = "warn"
	} else if grant == "subscription" {
		state = "ok"
	}
	grantLabel := map[string]string{
		"subscription": "订阅生效中",
		"expired":      "订阅已到期",
		"none":         "未授权",
	}[grant]
	if grant == "expired" && sub != nil && sub.Status == "cancelled" {
		grantLabel = "订阅已取消"
	}
	canPlay, _ := s.canPlay(ctx, s.pool, user, realm.ID)
	viewGranted, _ := s.viewGrant(ctx, s.pool, user.ID, realm.ID)
	download, _ := s.downloadAllowed(ctx, s.pool, realm.ID)
	out := newPyObj()
	out.Set("realm_id", PyNum{Raw: itoa64(realm.ID)})
	out.Set("realm_name", realm.Name)
	out.Set("slug", realm.Slug)
	out.Set("is_default", realm.ID == legacyID)
	out.Set("is_active", realm.IsActive)
	out.Set("grant", grant)
	out.Set("grant_label", grantLabel)
	out.Set("state", state)
	out.Set("expiring_soon", expiring)
	out.Set("can_play", canPlay)
	out.Set("view_granted", viewGranted)
	out.Set("download_allowed", download)
	out.Set("resources", s.grantResources(ctx, realm.ID))
	out.Set("subscription", subObj)
	return out
}

// userGrantsCards 对齐 user_grants.cards + summary。
func (s *Server) userGrantsCards(ctx context.Context, user *fullUser) *PyObj {
	now := nowNaive()
	realms, _ := s.listRealms(ctx, s.pool, true)
	legacyID, _ := s.legacyRealmID(ctx, s.pool)
	type cardEntry struct {
		obj      *PyObj
		canPlay  bool
		isActive bool
		realmID  int64
		grant    string
		expiring bool
	}
	var entries []*cardEntry
	for _, realm := range realms {
		card := s.grantCard(ctx, user, realm, legacyID, now)
		e := &cardEntry{obj: card, realmID: realm.ID, isActive: realm.IsActive}
		e.canPlay, _ = card.Vals["can_play"].(bool)
		e.grant, _ = card.Vals["grant"].(string)
		e.expiring, _ = card.Vals["expiring_soon"].(bool)
		entries = append(entries, e)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].canPlay != entries[j].canPlay {
			return entries[i].canPlay
		}
		if entries[i].isActive != entries[j].isActive {
			return entries[i].isActive
		}
		return entries[i].realmID < entries[j].realmID
	})
	cards := []any{}
	playable, expiringCount, expiredCount := 0, 0, 0
	for _, e := range entries {
		cards = append(cards, e.obj)
		if e.canPlay {
			playable++
		}
		if e.expiring {
			expiringCount++
		}
		if e.grant == "expired" {
			expiredCount++
		}
	}
	// summary 的设备数：读失败双 None（deviceLimit 本身不报错，
	// activeDevices 出错才走 None 分支）。
	var devicesUsed, deviceLimitVal any
	limit := s.deviceLimit(ctx, s.pool)
	if active, err := s.activeDevices(ctx, s.pool, user.ID); err == nil {
		devicesUsed = PyNum{Raw: itoa64(int64(len(active)))}
		deviceLimitVal = PyNum{Raw: itoa64(limit)}
	}
	direct := s.driveDirectPlayEnabled(ctx)
	playLine, playLineLabel := "relay", "服务器中继"
	if direct {
		playLine, playLineLabel = "direct", "302 直链"
	}
	summary := newPyObj()
	summary.Set("realms_total", PyNum{Raw: itoa64(int64(len(entries)))})
	summary.Set("realms_playable", PyNum{Raw: itoa64(int64(playable))})
	summary.Set("realms_expiring", PyNum{Raw: itoa64(int64(expiringCount))})
	summary.Set("realms_expired", PyNum{Raw: itoa64(int64(expiredCount))})
	summary.Set("devices_used", devicesUsed)
	summary.Set("device_limit", deviceLimitVal)
	summary.Set("play_line", playLine)
	summary.Set("play_line_label", playLineLabel)
	summary.Set("scope_note", "授权与到期按当下现算（订阅行的 status 字段不会随时间自动过期）；停用的服同样列出来并标注，它不改变播放判定，只是提醒管理员该清理了。")
	userObj := newPyObj()
	userObj.Set("id", PyNum{Raw: itoa64(user.ID)})
	userObj.Set("username", user.Username)
	userObj.Set("is_staff", user.IsStaff)
	userObj.Set("is_active", user.IsActive)
	out := newPyObj()
	out.Set("user", userObj)
	out.Set("summary", summary)
	out.Set("cards", cards)
	return out
}

func (s *Server) hUserGrants(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	if _, herr := s.currentAdmin(ctx, r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, ok := parseIntParam(w, params["user_id"], []any{"path", "user_id"})
	if !ok {
		return
	}
	user := s.fullUserByIDOpt(ctx, userID)
	if user == nil {
		writeDetail(w, 404, "用户不存在")
		return
	}
	writeJSON(w, 200, s.userGrantsCards(ctx, user))
}
