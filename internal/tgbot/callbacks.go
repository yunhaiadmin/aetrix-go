// callbacks.go 是新命令集的回调处理：主菜单按钮（menu:*）与
// 服务台回调（vip:* / settings:*）。旧查人面板（whois:*）
// 与旧菜单动作已随旧命令集删除。
package tgbot

import (
	"context"
	"strings"
)

// HandleCallback 对齐 callbacks.handle_callback。
func (b *Bot) HandleCallback(ctx context.Context, callbackQuery map[string]any) {
	data := jStr(callbackQuery, "data")
	switch {
	case strings.HasPrefix(data, "vip:"):
		b.handleVipCallback(ctx, callbackQuery)
	case strings.HasPrefix(data, "settings:"):
		b.handleSettingsCallback(ctx, callbackQuery)
	case strings.HasPrefix(data, "family:"):
		b.handleFamilyCallback(ctx, callbackQuery)
	case strings.HasPrefix(data, "support:"):
		b.handleSupportCallback(ctx, callbackQuery)
	case strings.HasPrefix(data, "adminreply:"):
		b.handleAdminReplyCallback(ctx, callbackQuery)
	case strings.HasPrefix(data, "ticket:"):
		b.handleTicketCallback(ctx, callbackQuery)
	case strings.HasPrefix(data, "menu:"):
		b.handleMenuCallback(ctx, callbackQuery)
	}
}

func (b *Bot) handleMenuCallback(ctx context.Context, cq map[string]any) {
	data := jStr(cq, "data")
	action := ""
	if i := strings.Index(data, ":"); i >= 0 {
		action = data[i+1:]
	}
	cqID := jStr(cq, "id")
	fromUser := jMap(cq, "from")
	tgID, hasTG := tgIDOf(fromUser)
	msg := jMap(cq, "message")
	chat := jMap(msg, "chat")
	chatID, hasChat := jInt(chat, "id")
	messageID, hasMsg := jInt(msg, "message_id")
	if !hasChat || !hasMsg || !hasTG {
		return
	}
	isPrivate := chatID == tgID
	tgUser := map[string]any{"id": tgID}
	if fn, ok := fromUser["first_name"]; ok {
		tgUser["first_name"] = fn
	}
	b.Sender.AnswerCallbackQuery(ctx, cqID, nil, false)

	text, markup, unknown := b.renderMenuGuarded(ctx, tgUser, tgID, chatID, isPrivate, action)
	if unknown {
		return
	}
	// _EPHEMERAL_RESULT_ACTIONS 为空集：无动作走临时回复分支。
	_, hasPhoto := msg["photo"]
	ok, _ := b.Sender.EditPanel(ctx, chatID, messageID, text, markup, hasPhoto, nil)
	if !ok {
		b.Sender.DeleteMessage(ctx, chatID, messageID)
		b.Sender.SendPanel(ctx, chatID, text, markup, hasPhoto, nil, nil)
	} else if !isPrivate {
		b.rearmGroupPanelAutodelete(ctx, chatID, messageID)
	}
}

// renderMenuGuarded 对齐 _handle_menu 的异常兜底：未知 action
// 静默（unknown=true），其余异常回「系统繁忙」卡。
func (b *Bot) renderMenuGuarded(ctx context.Context, tgUser map[string]any, tgID, chatID int64, isPrivate bool, action string) (text string, markup map[string]any, unknown bool) {
	defer func() {
		if r := recover(); r != nil {
			b.log().Error("tg menu render failed", "action", action, "panic", r)
			text, markup, unknown = "系统繁忙，请稍后再试", BackMarkup(), false
		}
	}()
	return b.renderMenu(ctx, tgUser, tgID, chatID, isPrivate, action)
}

func (b *Bot) rearmGroupPanelAutodelete(ctx context.Context, chatID, messageID int64) {
	defer func() { _ = recover() }()
	b.RearmDelete(ctx, chatID, messageID)
}

// renderMenu 是新主菜单渲染；未知 action 回 unknown=true。
func (b *Bot) renderMenu(ctx context.Context, tgUser map[string]any, tgID, chatID int64, isPrivate bool, action string) (string, map[string]any, bool) {
	switch {
	case action == "main" || action == "home" || action == "panel":
		text, mk := b.MenuMain(ctx, tgUser, isPrivate)
		return text, mk, false
	case action == "vip" || action == "traffic" || action == "ticket" || action == "settings":
		if !isPrivate {
			return paidBotPrivateOnlyText(), b.PrivateOnlyMarkup(ctx), false
		}
		var r Reply
		switch action {
		case "vip":
			r = b.HandleVip(ctx, tgUser, chatID, "")
		case "traffic":
			r = b.HandleTraffic(ctx, tgUser, chatID, "")
		case "ticket":
			r = b.HandleTicket(ctx, tgUser, chatID, "")
		case "settings":
			r = b.HandleSettings(ctx, tgUser, chatID, "")
		}
		if r.Markup != nil {
			return r.Text, r.Markup, false
		}
		return r.Text, BackMarkup(), false
	case action == "bind":
		user := b.Resolve(ctx, tgID)
		if user != nil {
			text := Card(Title("账号绑定", nil), []string{
				Row("✅", "绑定状态", "你的账号已绑定，无需重复绑定；如需更换绑定，在 /settings 里解绑后重新绑定"),
			})
			return text, BackMarkup(), false
		}
		if !isPrivate {
			return paidBotPrivateOnlyText(), b.PrivateOnlyMarkup(ctx), false
		}
		return BindGuideText(), BackMarkup(), false
	case action == "help":
		r := b.HandleHelp(ctx, tgUser, chatID, "")
		return r.Text, BackMarkup(), false
	}
	return "", nil, true
}
