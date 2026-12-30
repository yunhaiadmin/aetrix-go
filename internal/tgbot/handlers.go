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
	// P1 §4.1 第 4 步：绑定成功当场发一张状态卡（文字版；
	// Slice B 在 sendVipCard 内接渲染器）。
	func() {
		defer func() { _ = recover() }()
		_ = b.sendVipCard(ctx, tgUserID, chatID)
	}()
	return b.bindSuccessText(ctx, user)
}

// MainCardText 是新 /start 的主卡文案（Aetrix · 影事；
// 欢迎图 caption 与文字回落共用同一份）。
// 旧版「✨ 付费服务台／🍉 你好呀，春暖花开（中奖幸运版）…」已退：
// 「春暖花开（中奖幸运版）」不是轮换问候语，是用户本人的 TG
// 展示名经 linkedName 原样拼进旧文案——全仓无该字面量、
// 无问候轮换表；新文案只拼展示名（paidWelcomeGreetingHTML）。
func MainCardText(tgUser map[string]any, webUser *BotUser) string {
	fallback := ""
	if webUser != nil {
		fallback = webUser.Username
	}
	return "✨ Aetrix · 影事\n" +
		"光影之事，皆可托付。\n\n" +
		paidWelcomeGreetingHTML(tgUser, fallback) + "\n" +
		"会员、流量、求片与工单，都在这儿。\n" +
		"点下面的按钮就好，我在。"
}

// UnboundCardText 是未绑定主卡（绑定入口：/bind＋绑定码）。
func UnboundCardText(tgUser map[string]any, siteName string) string {
	return Card("✨ Aetrix · 影事", []string{
		Row("👋", paidWelcomeGreetingHTML(tgUser, ""), "绑定账号后，会员、流量、求片与工单都在这儿"),
		Row("🏠", "站点名称", siteName),
		Row("🔗", "账号绑定", "未绑定"),
		Row("1️⃣", "第一步", "在网页端登录 → <b>个人中心</b> → <b>绑定 Telegram</b> 获取 6 位绑定码"),
		Row("2️⃣", "第二步", "私聊发送 /bind 绑定码 即可完成绑定"),
		Row("📋", "全部命令", "点左下角的 / 菜单查看"),
	})
}

// MainMarkup 是新主界面按钮（服务台主干；旧用户/服务器/管理面板已删）。
func (b *Bot) MainMarkup(ctx context.Context, webUser *BotUser, isPrivate bool) map[string]any {
	if webUser == nil {
		return markup(
			[]map[string]any{cbBtn("🔗 绑定账号", "menu:bind")},
			[]map[string]any{cbBtn("❓ 帮助", "menu:help")},
		)
	}
	if !isPrivate {
		return markup(
			[]map[string]any{cbBtn("❓ 帮助", "menu:help")},
		)
	}
	var rows [][]map[string]any
	rows = append(rows, []map[string]any{
		cbBtn("💳 我的会员", "menu:vip"),
		cbBtn("📊 流量查询", "menu:traffic"),
	})
	rows = append(rows, []map[string]any{
		cbBtn("🎫 我的工单", "menu:ticket"),
		cbBtn("⚙️ 设置", "menu:settings"),
	})
	if url := b.BuildLoginURL(ctx, webUser); url != "" {
		rows = append(rows, []map[string]any{urlBtn("🚀 一键免密进入控制面板", url)})
	}
	rows = append(rows, []map[string]any{cbBtn("❓ 帮助", "menu:help")})
	return map[string]any{"inline_keyboard": rows}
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

// GroupStartText 对齐 handlers.group_start_text。
func GroupStartText() string {
	return Card(Title("私密操作入口", nil), []string{
		Row("🔒", "操作入口", "这里是私密操作入口，个人功能请点下方按钮直达，或私聊我使用"),
		Row("📣", "群内通知", "群里只保留入库喜报等通知"),
	})
}

// HandleStart 对齐 handlers.handle_start（回 (text, markup)）。
// 私聊先发欢迎图（2026-12-10 用户亲令）：发图成功回 Silent
// （router 不再补发文字）；卡开关关闭／渲染或发图失败回落
// 文字版（caption 与文字版同一份）。群里仍只回私密入口、不发图。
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
	if isSupportStartArg(args) {
		return b.startSupportFlow(ctx, tgID, chatID)
	}
	var text string
	if webUser != nil {
		text = MainCardText(tgUser, webUser)
	} else {
		text = UnboundCardText(tgUser, siteName)
	}
	mk := b.MainMarkup(ctx, webUser, true)
	if b.sendWelcomeCard(ctx, tgID, chatID, tgUser, webUser, text, mk) {
		return Reply{Silent: true}
	}
	return pairReply(text, mk)
}

// HandleHelp 是新 /help（按「影事」口吻重调；只改措辞，
// 命令清单与行为不变。「/ticket 工单查询与追问（即将上线）」
// 已过期——/ticket 真实现随第二批状态图上线，文案同步去掉）。
func (b *Bot) HandleHelp(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	return textReply(Card(Title("Aetrix · 影事", nil), []string{
		Row("💳", "我的会员", "/vip：订阅、流量、余额都在这儿"),
		Row("📊", "流量查询", "/traffic：本月用了多少、哪天重置"),
		Row("🎫", "我的工单", "/ticket：查工单、接着追问"),
		Row("⚙️", "设置", "/settings：解绑 Telegram"),
		Row("🔗", "绑定账号", "/bind 绑定码：网页端取 6 位码，发给我就好"),
		Row("💬", "还有问题", "在网页端找客服就好"),
	}, "光影之事，皆可托付。"))
}

// HandleBind 是新 /bind（按新结构重写的实现：仅核码＋指引；
// 旧 handler 已删。绑定码在群里出现仍走路由器的群码作废分支）。
func (b *Bot) HandleBind(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	tgID, hasID := tgIDOf(tgUser)
	if !hasID {
		return textReply("暂时无法获取你的 Telegram ID，请稍后再试")
	}
	if chatID != tgID {
		return textReply(paidBotPrivateOnlyText())
	}
	if b.Resolve(ctx, tgID) != nil {
		return textReply("✅ 你的账号已绑定，无需重复绑定；如需更换绑定，在 /settings 里解绑后重新绑定。")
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
