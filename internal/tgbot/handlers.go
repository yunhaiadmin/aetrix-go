// handlers.go 对齐 tg_bot/handlers.py：绑定码校验（含猜错计数
// 两路口径）、主界面卡与按钮群、各命令 handler 与 P1 包装层。
package tgbot

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// CmdChip 对齐 handlers._cmd。
func CmdChip(code string) string { return "<code>" + code + "</code>" }

// BindGuideText 对齐 handlers._bind_guide_text。
func BindGuideText() string {
	return Card(Title("如何绑定账号", nil), []string{
		Row("1️⃣", "第一步", "登录网站 Dashboard"),
		Row("2️⃣", "第二步", "点击「<b>绑定 Telegram</b>」按钮"),
		Row("3️⃣", "第三步", "复制弹窗中显示的 <b>6 位绑定码</b>"),
		Row("4️⃣", "第四步", "回到这里发送：/bind 绑定码"),
		Row("🔔", "绑定后可收到", "求片进度通知"),
		Row("⏰", "绑定后可收到", "订阅到期提醒"),
		Row("📣", "绑定后可收到", "系统公告推送"),
	})
}

// bindSuccessText 对齐 handlers._bind_success_text。
func (b *Bot) bindSuccessText(ctx context.Context, user *BotUser) string {
	username := escHTML(user.Username)
	now := wallNow()
	var planID *int64
	err := b.Pool.QueryRow(ctx,
		`SELECT plan_id FROM user_subscriptions
		  WHERE user_id = $1 AND status = 'active' AND end_date > $2
		  ORDER BY end_date DESC LIMIT 1`, user.ID, now).Scan(&planID)
	hasSub := err == nil
	planName := "无"
	if hasSub && planID != nil {
		var name *string
		if err := b.Pool.QueryRow(ctx,
			`SELECT name FROM subscription_plans WHERE id = $1`,
			*planID).Scan(&name); err == nil && name != nil {
			planName = escHTML(*name)
		}
	}
	subStatus := "无有效订阅"
	if hasSub {
		subStatus = "有有效订阅"
	}
	return Card(Title("绑定成功！", nil), []string{
		Row("👤", "账号名称", username),
		Row("📦", "订阅服务", planName),
		Row("📊", "订阅状态", subStatus),
		Row("🔔", "您将收到", "求片进度通知、订阅到期提醒、系统公告推送"),
	})
}

// 绑定码猜错计数（handlers 模块级状态）。
const (
	BindAttemptsMax    = 5
	BindAttemptsWindow = 600
	BindGlobalFailMax  = 20
)

var bindFailState = struct {
	sync.Mutex
	events  []float64
	lockout map[int64]float64
}{lockout: map[int64]float64{}}

// ResetBindFailureState 对齐 handlers._reset_bind_failure_state（测试隔离）。
func ResetBindFailureState() {
	bindFailState.Lock()
	defer bindFailState.Unlock()
	bindFailState.events = nil
	bindFailState.lockout = map[int64]float64{}
}

func bindLockoutActive(tgUserID int64) bool {
	now := monoNow()
	bindFailState.Lock()
	defer bindFailState.Unlock()
	until, ok := bindFailState.lockout[tgUserID]
	if !ok {
		return false
	}
	if until <= now {
		delete(bindFailState.lockout, tgUserID)
		return false
	}
	return true
}

// recordBindFailure 对齐 handlers._record_bind_failure。
func (b *Bot) recordBindFailure(ctx context.Context, now time.Time, tgUserID int64, code string) {
	// 1）归属计数：只动命中的码行。
	func() {
		var id int64
		var failCount *int
		var usedAt, expiresAt *time.Time
		err := b.Pool.QueryRow(ctx,
			`SELECT id, fail_count, used_at, expires_at FROM tg_bind_codes
			  WHERE code = $1 ORDER BY id DESC LIMIT 1`,
			strings.TrimSpace(code)).Scan(&id, &failCount, &usedAt, &expiresAt)
		if err != nil {
			return
		}
		fc := 0
		if failCount != nil {
			fc = *failCount
		}
		fc++
		if fc >= BindGlobalFailMax && usedAt == nil &&
			expiresAt != nil && expiresAt.After(now) {
			if _, err := b.Pool.Exec(ctx,
				`UPDATE tg_bind_codes SET fail_count = $1, expires_at = $2 WHERE id = $3`,
				fc, now, id); err != nil {
				b.log().Error("记录绑定码猜错次数失败", "error", err)
				return
			}
			b.log().Warn("tg 绑定码自身猜错次数超限，已作废该码", "id", id)
			return
		}
		if _, err := b.Pool.Exec(ctx,
			`UPDATE tg_bind_codes SET fail_count = $1 WHERE id = $2`,
			fc, id); err != nil {
			b.log().Error("记录绑定码猜错次数失败", "error", err)
		}
	}()
	// 2）全站信号：窗内猜错达阈值只锁定触发账号。
	ts := monoNow()
	tripped := false
	bindFailState.Lock()
	bindFailState.events = append(bindFailState.events, ts)
	cutoff := ts - BindAttemptsWindow
	kept := bindFailState.events[:0]
	for _, e := range bindFailState.events {
		if e >= cutoff {
			kept = append(kept, e)
		}
	}
	bindFailState.events = kept
	if len(bindFailState.events) >= BindGlobalFailMax {
		tripped = true
		bindFailState.lockout[tgUserID] = ts + BindAttemptsWindow
	}
	bindFailState.Unlock()
	if tripped {
		b.log().Warn("tg 绑定码全站猜错信号越线，已临时锁定猜错账号", "tg_user_id", tgUserID)
	}
}

// VerifyBindCode 对齐 handlers.verify_bind_code：成功回成功卡、
// 拒绝回文案、无码/无用户回空串（调用方回落「无效或已过期」）。
func (b *Bot) VerifyBindCode(ctx context.Context, tgUserID int64, chatID int64, code string) string {
	if bindLockoutActive(tgUserID) {
		b.log().Warn("tg 绑定码猜错信号锁定中，已拒绝", "tg_user_id", tgUserID)
		return "绑定码尝试过于频繁，请 10 分钟后再试"
	}
	key := fmt.Sprintf("tg_bind_attempt:%d", tgUserID)
	if allowed, _ := defaultLimiter.Check(key, BindAttemptsMax, BindAttemptsWindow); !allowed {
		b.log().Warn("tg 绑定码尝试过于频繁，已拒绝", "tg_user_id", tgUserID)
		return "绑定码尝试过于频繁，请 10 分钟后再试"
	}
	now := wallNow()
	var recordID int64
	var recordUserID *int64
	err := b.Pool.QueryRow(ctx,
		`SELECT id, user_id FROM tg_bind_codes
		  WHERE code = $1 AND user_id IS NOT NULL AND telegram_id IS NULL
		    AND used_at IS NULL AND expires_at > $2
		  ORDER BY id DESC LIMIT 1`,
		strings.TrimSpace(code), now).Scan(&recordID, &recordUserID)
	if err != nil {
		b.recordBindFailure(ctx, now, tgUserID, code)
		return ""
	}
	user := b.UserByID(ctx, *recordUserID)
	if user == nil {
		return ""
	}
	var otherExists bool
	err = b.Pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM web_users
		  WHERE telegram_id = $1 AND id != $2)`,
		tgUserID, user.ID).Scan(&otherExists)
	if err == nil && otherExists {
		return "该 Telegram 账号已被其他用户绑定"
	}
	if _, err := b.Pool.Exec(ctx,
		`UPDATE web_users SET telegram_id = $1 WHERE id = $2`,
		tgUserID, user.ID); err != nil {
		b.log().Error("TG 绑定写入失败", "error", err)
		return ""
	}
	if _, err := b.Pool.Exec(ctx,
		`UPDATE tg_bind_codes SET telegram_id = $1, used_at = $2 WHERE id = $3`,
		tgUserID, now, recordID); err != nil {
		b.log().Error("TG 绑定码核销写入失败", "error", err)
		return ""
	}
	user.TelegramID = &tgUserID
	if user.IsStaff && user.IsActive {
		func() {
			defer func() { _ = recover() }()
			if err := b.DeliverStaffScope(ctx, tgUserID, user); err != nil {
				b.log().Warn("tg 绑定后补发管理员菜单失败", "tg_user_id", tgUserID, "error", err)
			}
		}()
	}
	return b.bindSuccessText(ctx, user)
}

// linkedName 对齐 handlers._linked_name。
func linkedName(tgUser map[string]any, fallback string) string {
	name := fallback
	if fn, ok := tgUser["first_name"].(string); ok && fn != "" {
		name = fn
	}
	if name == "" {
		name = "朋友"
	}
	name = escHTML(name)
	if id, ok := tgIDOf(tgUser); ok {
		return fmt.Sprintf(`<a href="tg://user?id=%d">%s</a>`, id, name)
	}
	return name
}

// MainCardText 对齐 handlers.main_card_text。
func MainCardText(tgUser map[string]any, webUser *BotUser) string {
	fallback := ""
	if webUser != nil {
		fallback = webUser.Username
	}
	return "✨ 想看的片，喊一声就来\n" +
		fmt.Sprintf("🍉 你好呀，%s 请选择功能 👇", linkedName(tgUser, fallback))
}

// UnboundCardText 对齐 handlers.unbound_card_text。
func UnboundCardText(tgUser map[string]any, siteName string) string {
	return Card("✨ 想看的片，喊一声就来", []string{
		Row("🍉", "你好呀", fmt.Sprintf("%s 请选择功能 👇", linkedName(tgUser, "朋友"))),
		Row("🏠", "站点名称", siteName),
		Row("🔗", "账号绑定", "未绑定"),
		Row("1️⃣", "第一步", "在网页端登录 → <b>个人中心</b> → <b>绑定 Telegram</b> 获取 6 位绑定码"),
		Row("2️⃣", "第二步", "把绑定码发给我即可完成绑定"),
		Row("📋", "全部命令", "点左下角的 / 菜单查看"),
	})
}

// MainMarkup 对齐 handlers.main_markup。
func (b *Bot) MainMarkup(ctx context.Context, webUser *BotUser, isPrivate bool) map[string]any {
	if webUser == nil {
		return markup(
			[]map[string]any{cbBtn("🔗 绑定账号", "menu:bind")},
			[]map[string]any{cbBtn("❓ 帮助", "menu:help")},
		)
	}
	if !isPrivate {
		return groupMenuMarkup()
	}
	var rows [][]map[string]any
	if url := b.BuildLoginURL(ctx, webUser); url != "" {
		rows = append(rows, []map[string]any{urlBtn("🚀 一键免密进入控制面板", url)})
	}
	rows = append(rows, []map[string]any{
		cbBtn("👥 用户功能", "menu:user"),
		cbBtn("🌐 服务器", "menu:server"),
	})
	if webUser.IsStaff {
		rows = append(rows, []map[string]any{cbBtn("👮 管理", "menu:admin")})
	}
	return map[string]any{"inline_keyboard": rows}
}

func groupMenuMarkup() map[string]any {
	return markup(
		[]map[string]any{
			cbBtn("🔥 求片榜", "menu:requestboard"),
			cbBtn("📜 群规", "menu:rules"),
		},
		[]map[string]any{
			cbBtn("👤 账号中心", "menu:account"),
			cbBtn("❓ 帮助", "menu:help"),
		},
	)
}

// PrivateOnlyCard 对齐 handlers.private_only_card。
func PrivateOnlyCard() string {
	return Card(Title("私聊使用", nil),
		[]string{Row("🔒", "使用方式", "这是一条私聊命令，请私聊机器人使用")})
}

// PrivateOnlyMarkup 对齐 handlers.private_only_markup。
func (b *Bot) PrivateOnlyMarkup(ctx context.Context) map[string]any {
	var rows [][]map[string]any
	username := strings.TrimLeft(b.GetBotUsername(ctx), "@")
	if username != "" {
		rows = append(rows, []map[string]any{
			urlBtn("💬 点我去私聊", "https://t.me/"+username),
		})
	}
	rows = append(rows, HomeRow())
	return map[string]any{"inline_keyboard": rows}
}

// UserPanelGroups 对齐 handlers.USER_PANEL_GROUPS（保序）。
var UserPanelGroups = []struct {
	Key     string
	Label   string
	Buttons []map[string]any
}{
	{"media", "🎬 求片", []map[string]any{
		cbBtn("🎬 求片", "menu:request"),
		cbBtn("📋 我的求片", "menu:myrequests"),
		cbBtn("⭐ 我的想看", "menu:wants"),
		cbBtn("🔥 求片榜", "menu:requestboard"),
	}},
	{"drive", "📦 网盘转存", []map[string]any{
		cbBtn("🔗 绑定网盘", "menu:bindings"),
		cbBtn("📦 我的转存", "menu:transfers"),
	}},
	{"account", "🎟️ 账号权益", []map[string]any{
		cbBtn("🎟️ 续期", "menu:login"),
		cbBtn("🔗 绑定账号", "menu:bind"),
	}},
	{"help", "❓ 帮助中心", []map[string]any{
		cbBtn("❓ 为什么播不了", "menu:whyplay"),
		cbBtn("❓ 帮助", "menu:help"),
	}},
}

func userPanelGroup(key string) (label string, buttons []map[string]any, ok bool) {
	for _, g := range UserPanelGroups {
		if g.Key == key {
			return g.Label, g.Buttons, true
		}
	}
	return "", nil, false
}

func twoCol(buttons []map[string]any) [][]map[string]any {
	var rows [][]map[string]any
	for i := 0; i < len(buttons); i += 2 {
		end := i + 2
		if end > len(buttons) {
			end = len(buttons)
		}
		rows = append(rows, buttons[i:end])
	}
	return rows
}

// UserPanelMarkup 对齐 handlers.user_panel_markup。
func UserPanelMarkup() map[string]any {
	var groupBtns []map[string]any
	for _, g := range UserPanelGroups {
		groupBtns = append(groupBtns,
			cbBtn(g.Label, "menu:group_"+g.Key))
	}
	rows := twoCol(groupBtns)
	rows = append(rows, HomeRow())
	return map[string]any{"inline_keyboard": rows}
}

// UserPanelGroupText 对齐 handlers.user_panel_group_text。
func UserPanelGroupText(groupKey string) string {
	label, _, _ := userPanelGroup(groupKey)
	return Card(Title(label, nil), nil)
}

// UserPanelGroupMarkup 对齐 handlers.user_panel_group_markup。
func UserPanelGroupMarkup(groupKey string) map[string]any {
	_, buttons, _ := userPanelGroup(groupKey)
	rows := twoCol(buttons)
	rows = append(rows, []map[string]any{cbBtn("↩ 返回用户面板", "menu:user")})
	return map[string]any{"inline_keyboard": rows}
}

// GroupBackMarkup 对齐 handlers.group_back_markup。
func GroupBackMarkup(groupKey, label string) map[string]any {
	return markup([]map[string]any{
		cbBtn(fmt.Sprintf("↩ 返回%s", label), "menu:group_"+groupKey),
	})
}

// MenuMain 对齐 handlers.menu_main。
func (b *Bot) MenuMain(ctx context.Context, tgUser map[string]any, isPrivate bool) (string, map[string]any) {
	tgID, _ := tgIDOf(tgUser)
	var webUser *BotUser
	if tgID != 0 {
		webUser = b.Resolve(ctx, tgID)
	}
	if webUser == nil {
		siteName := escHTML(b.GetCfg(ctx, "site_name", "Aetrix"))
		return UnboundCardText(tgUser, siteName), b.MainMarkup(ctx, nil, isPrivate)
	}
	return MainCardText(tgUser, webUser), b.MainMarkup(ctx, webUser, isPrivate)
}

// HandleServer 对齐 handlers.handle_server。
func (b *Bot) HandleServer(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	siteName := escHTML(b.GetCfg(ctx, "site_name", "Aetrix"))
	rows := []string{Row("🏠", "站点名称", siteName)}
	status := b.BotStatus(ctx)
	if status != nil {
		active := "未运行"
		if status["poller_active"] == true {
			active = "运行中"
		}
		bound := status["bound_users"]
		heartbeat := "暂无"
		if hb, ok := status["last_heartbeat"].(string); ok && hb != "" {
			heartbeat = hb
		}
		rows = append(rows,
			Row("🤖", "机器人", active),
			Row("👥", "已绑定用户", bound),
			Row("💓", "最近心跳", heartbeat),
		)
		if le, ok := status["last_error"].(string); ok && le != "" {
			rows = append(rows, Row("⚠️", "最近错误", truncRunes(escHTML(le), 300)))
		}
	} else {
		rows = append(rows, Row("🤖", "机器人", "状态暂不可用"))
	}
	return textReply(Card(Title("服务器", nil), rows))
}

// HandleAdmin 对齐 handlers.handle_admin。
func (b *Bot) HandleAdmin(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	tgID, _ := tgIDOf(tgUser)
	var user *BotUser
	if tgID != 0 {
		user = b.Resolve(ctx, tgID)
	}
	if user == nil {
		return textReply(BindGuideText())
	}
	if !user.IsStaff {
		return textReply(Card(Title("管理面板", nil),
			[]string{Row("🔒", "访问状态", "仅管理员可用")}))
	}
	return textReply(Card(Title("管理面板！", &user.Username), []string{
		Row("👤", "管理员账号", escHTML(user.Username)),
		Row("🛡️", "权限", RoleLabel(RoleOf(user))),
		Row("🌐", "服务器", "可从下方按钮查看机器人状态"),
		Row("📋", "治理审计", "私聊发送 /govlog（仅 Lv.6）"),
	}))
}

// HandleRankpush 对齐 handlers.handle_rankpush。
func (b *Bot) HandleRankpush(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	tgID, _ := tgIDOf(tgUser)
	var user *BotUser
	if tgID != 0 {
		user = b.Resolve(ctx, tgID)
	}
	if user == nil || !user.IsStaff {
		return textReply(Card(Title("观影榜推送", nil),
			[]string{Row("🔒", "访问状态", "仅管理员可用")}))
	}
	if refusal := ReadonlyRefusal(user); refusal != "" {
		return textReply(Card(Title("观影榜推送", &user.Username),
			[]string{Row("🔒", "访问状态", refusal)}))
	}
	period := "day"
	if strings.ToLower(strings.TrimSpace(args)) == "week" {
		period = "week"
	}
	label := "今日观影榜"
	if period == "week" {
		label = "本周观影榜"
	}
	res := b.PushRankBoard(ctx, period, time.Now())
	if res.Pushed {
		return textReply(Card(Title("观影榜推送", &user.Username), []string{
			Row("✅", "推送", fmt.Sprintf("%s已推送到交流群", label)),
			Row("👥", "上榜", fmt.Sprintf("%d 人", len(res.Rows))),
		}))
	}
	hint, ok := map[string]string{
		"disabled": "海报推送已关闭（bot_rankpush_enabled），先在管理后台打开",
		"empty":    fmt.Sprintf("%s暂时没人观影，榜是空的，没有推送", label),
		"no_group": "还没配置交流群（bot_group_ids），无法推送",
	}[res.Reason]
	if !ok {
		hint = "推送失败，请看服务日志"
	}
	return textReply(Card(Title("观影榜推送", &user.Username),
		[]string{Row("⚠️", "未推送", hint)}))
}

// HandlePlayrank 对齐 handlers.handle_playrank。
func (b *Bot) HandlePlayrank(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	tgID, _ := tgIDOf(tgUser)
	var user *BotUser
	if tgID != 0 {
		user = b.Resolve(ctx, tgID)
	}
	if user == nil || !user.IsStaff {
		return textReply(Card(Title("每日播放排行榜推送", nil),
			[]string{Row("🔒", "访问状态", "仅管理员可用")}))
	}
	if refusal := ReadonlyRefusal(user); refusal != "" {
		return textReply(Card(Title("每日播放排行榜推送", &user.Username),
			[]string{Row("🔒", "访问状态", refusal)}))
	}
	res := b.PushDailyRank(ctx, time.Now())
	if res.Pushed {
		return textReply(Card(Title("每日播放排行榜推送", &user.Username), []string{
			Row("✅", "推送", "今日播放排行榜已推送到交流群"),
			Row("👥", "观看时长榜", fmt.Sprintf("%d 人", len(res.Users))),
			Row("📺", "剧集榜", fmt.Sprintf("%d 部", len(res.Series))),
			Row("🎬", "电影榜", fmt.Sprintf("%d 部", len(res.Movies))),
		}))
	}
	hint, ok := map[string]string{
		"disabled": "每日播放排行榜已关闭（bot_playrank_enabled），先在管理后台打开",
		"empty":    "今天暂时没人播放，榜是空的，没有推送",
		"no_group": "还没配置交流群（bot_group_ids），无法推送",
	}[res.Reason]
	if !ok {
		hint = "推送失败，请看服务日志"
	}
	return textReply(Card(Title("每日播放排行榜推送", &user.Username),
		[]string{Row("⚠️", "未推送", hint)}))
}

// AdminMarkup 对齐 handlers.admin_markup（user=nil 按不可写）。
func AdminMarkup(user *BotUser) map[string]any {
	buttons := []map[string]any{
		cbBtn("🌐 服务器", "menu:server"),
		cbBtn("📋 治理审计", "menu:govlog"),
		cbBtn("👤 查人", "menu:admin_whois"),
		cbBtn("🔁 群号对账", "menu:admin_reconcile"),
	}
	if RoleCanWrite(user) {
		buttons = append(buttons,
			cbBtn("📅 推今日榜", "menu:admin_rankpush_day"),
			cbBtn("🗓️ 推本周榜", "menu:admin_rankpush_week"),
		)
	}
	buttons = append(buttons, cbBtn("🛡️ 群权限自检", "menu:admin_botperms"))
	rows := twoCol(buttons)
	rows = append(rows, HomeRow())
	return map[string]any{"inline_keyboard": rows}
}

// AdminBackMarkup 对齐 handlers.admin_back_markup。
func AdminBackMarkup() map[string]any {
	return map[string]any{"inline_keyboard": [][]map[string]any{
		{cbBtn("⬅️ 返回管理面板", "menu:admin")},
		HomeRow(),
	}}
}

// GroupStartText 对齐 handlers.group_start_text。
func GroupStartText() string {
	return Card(Title("私密操作入口", nil), []string{
		Row("🔒", "操作入口", "这里是私密操作入口，个人功能请点下方按钮直达，或私聊我使用"),
		Row("📣", "群内通知", "群里只保留入库喜报等通知"),
	})
}

// HandleStart 对齐 handlers.handle_start（回 (text, markup)）。
func (b *Bot) HandleStart(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	siteName := escHTML(b.GetCfg(ctx, "site_name", "Aetrix"))
	tgID, hasID := tgIDOf(tgUser)
	var webUser *BotUser
	if hasID {
		webUser = b.Resolve(ctx, tgID)
	}
	isPrivate := hasID && chatID == tgID
	if !isPrivate {
		return pairReply(GroupStartText(), b.MainMarkup(ctx, webUser, false))
	}
	if webUser != nil {
		return pairReply(MainCardText(tgUser, webUser), b.MainMarkup(ctx, webUser, true))
	}
	return pairReply(UnboundCardText(tgUser, siteName), b.MainMarkup(ctx, nil, isPrivate))
}

// HandleHelp 对齐 handlers.handle_help（notes＝绑定指引卡逐行）。
func (b *Bot) HandleHelp(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	notes := strings.Split(BindGuideText(), "\n")
	return textReply(Card(Title("使用帮助", nil), []string{
		Row("🤖", "主要用途", "站内快捷操作：接收求片进度、订阅到期等通知"),
		Row("📋", "全部命令", "点左下角的 / 菜单查看"),
		Row("💬", "遇到问题", "请在网页端联系客服"),
	}, notes...))
}

// HandleBind 对齐 handlers.handle_bind。
func (b *Bot) HandleBind(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	tgID, hasID := tgIDOf(tgUser)
	if !hasID {
		return textReply("暂时无法获取你的 Telegram ID，请稍后再试")
	}
	if b.Resolve(ctx, tgID) != nil {
		return textReply("✅ 你的账号已绑定，无需重复绑定；如需更换绑定请联系客服解绑。")
	}
	if strings.TrimSpace(args) == "" {
		return textReply(BindGuideText())
	}
	msg := b.VerifyBindCode(ctx, tgID, chatID, strings.TrimSpace(args))
	if msg != "" {
		return textReply(msg)
	}
	return textReply("绑定码无效或已过期，请在网页端重新获取绑定码")
}

// p1User 对齐 handlers._p1_user：err 非空时直接回复它。
func (b *Bot) p1User(ctx context.Context, tgUser map[string]any, chatID int64) (*BotUser, string) {
	tgID, hasID := tgIDOf(tgUser)
	if !hasID || chatID != tgID {
		return nil, PrivateOnlyText
	}
	user := b.Resolve(ctx, tgID)
	if user == nil {
		return nil, BindGuideText()
	}
	return user, ""
}

// HandleBindings 对齐 handlers.handle_bindings。
func (b *Bot) HandleBindings(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	user, errText := b.p1User(ctx, tgUser, chatID)
	if errText != "" {
		return textReply(errText)
	}
	return textReply(b.RenderBindings(ctx, user))
}

// HandleTransfers 对齐 handlers.handle_transfers。
func (b *Bot) HandleTransfers(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	user, errText := b.p1User(ctx, tgUser, chatID)
	if errText != "" {
		return textReply(errText)
	}
	return textReply(b.RenderTransfers(ctx, user))
}

// HandleWants 对齐 handlers.handle_wants。
func (b *Bot) HandleWants(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	user, errText := b.p1User(ctx, tgUser, chatID)
	if errText != "" {
		return textReply(errText)
	}
	return textReply(b.RenderWants(ctx, user))
}

// HandleWhyplay 对齐 handlers.handle_whyplay。
func (b *Bot) HandleWhyplay(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	user, errText := b.p1User(ctx, tgUser, chatID)
	if errText != "" {
		return textReply(errText)
	}
	return textReply(b.DiagnoseWhyplay(ctx, user, args))
}

// HandleReconcile 对齐 handlers.handle_reconcile（回 (text, markup)）。
func (b *Bot) HandleReconcile(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	tgID, hasID := tgIDOf(tgUser)
	if !hasID || chatID != tgID {
		return textReply(PrivateOnlyText)
	}
	user := b.Resolve(ctx, tgID)
	if user == nil {
		return textReply(BindGuideText())
	}
	if !user.IsStaff {
		return textReply(Card(Title("群号一致性对账", nil),
			[]string{Row("🔒", "访问状态", "仅管理员可用")}))
	}
	result := b.RunReconcile(ctx)
	CacheReconcileResult(tgID, result)
	text, mk := b.RenderReconcileReport(ctx, result)
	return pairReply(text, mk)
}

// HandleWhois 对齐 handlers.handle_whois。
func (b *Bot) HandleWhois(ctx context.Context, tgUser map[string]any, chatID int64, args string, inGroup bool, replyFrom map[string]any) Reply {
	tgID, _ := tgIDOf(tgUser)
	if inGroup {
		return b.whoisGroup(ctx, tgID, args, replyFrom)
	}
	if tgID == 0 || chatID != tgID {
		return textReply(PrivateOnlyText)
	}
	user := b.Resolve(ctx, tgID)
	if user == nil {
		return textReply(BindGuideText())
	}
	if !user.IsStaff {
		return textReply(Card(Title("账号反查", nil),
			[]string{Row("🔒", "访问状态", "仅管理员可用")}))
	}
	if id, ok := tgIDOf(replyFrom); ok {
		if target := b.Resolve(ctx, id); target != nil {
			name := strings.TrimSpace(jStr(replyFrom, "first_name") + " " + jStr(replyFrom, "last_name"))
			if name == "" {
				name = jStr(replyFrom, "username")
			}
			var namePtr *string
			if name != "" {
				namePtr = &name
			}
			text, mk := b.WhoisMainPage(ctx, target, namePtr, "")
			return pairReply(text, mk)
		}
	}
	keyword := strings.TrimSpace(args)
	if keyword == "" {
		return textReply(Card(Title("账号反查", nil), []string{
			Row("🔍", "用法", "私聊发送 /kk 关键词"),
			Row("🧭", "可查", "IP 地址、TG 号、站内用户名 / Emby 名、设备或客户端名"),
		}))
	}
	if target := b.FindLiteUser(ctx, keyword); target != nil {
		text, mk := b.WhoisMainPage(ctx, target, nil, "")
		return pairReply(text, mk)
	}
	return textReply(b.RenderWhois(ctx, keyword))
}

// whoisGroup 对齐 handlers._whois_group。
func (b *Bot) whoisGroup(ctx context.Context, tgID int64, args string, replyFrom map[string]any) Reply {
	if tgID == 0 {
		return textReply(BindGuideText())
	}
	caller := b.Resolve(ctx, tgID)
	if caller == nil {
		return textReply(BindGuideText())
	}
	if !caller.IsStaff {
		return textReply(Card(Title("账号反查", nil),
			[]string{Row("🔒", "访问状态", "仅管理员可用")}))
	}
	if id, ok := tgIDOf(replyFrom); ok {
		target := b.Resolve(ctx, id)
		if target == nil {
			return textReply(Card(Title("账号速览", nil),
				[]string{Row("📭", "结果", "对方还没有绑定站内账号")}))
		}
		name := strings.TrimSpace(jStr(replyFrom, "first_name") + " " + jStr(replyFrom, "last_name"))
		if name == "" {
			name = jStr(replyFrom, "username")
		}
		var namePtr *string
		if name != "" {
			namePtr = &name
		}
		text, mk := b.WhoisMainPage(ctx, target, namePtr, "")
		return ephemeralReply(text, mk, tgID)
	}
	keyword := strings.TrimSpace(args)
	if keyword == "" {
		return textReply(Card(Title("账号速览", nil), []string{
			Row("🔍", "用法", "回复某人的消息发送 /kk"),
			Row("🧭", "也可", "/kk 站内用户名 或 /kk TG 号"),
		}))
	}
	target := b.FindLiteUser(ctx, keyword)
	if target == nil {
		return textReply(Card(Title("账号速览", nil),
			[]string{Row("📭", "结果", "没查到这个账号")}))
	}
	text, mk := b.WhoisMainPage(ctx, target, nil, "")
	return ephemeralReply(text, mk, tgID)
}
