// callbacks.go 对齐 tg_bot/callbacks.py：主菜单按钮（menu:*）
// 与查人面板（whois:*）回调处理。
package tgbot

import (
	"context"
	"strconv"
	"strings"
)

// HandleCallback 对齐 callbacks.handle_callback。
func (b *Bot) HandleCallback(ctx context.Context, callbackQuery map[string]any) {
	data := jStr(callbackQuery, "data")
	switch {
	case strings.HasPrefix(data, "menu:"):
		b.handleMenuCallback(ctx, callbackQuery)
	case strings.HasPrefix(data, "whois:"):
		b.handleWhoisCallback(ctx, callbackQuery)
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

func (b *Bot) rearmEphemeralPanelAutodelete(ctx context.Context, chatID, receiverID, ephID int64) {
	defer func() { _ = recover() }()
	b.RearmEphemeralDelete(ctx, chatID, receiverID, ephID)
}

// renderMenu 对齐 callbacks._render_menu；未知 action 回 unknown=true。
func (b *Bot) renderMenu(ctx context.Context, tgUser map[string]any, tgID, chatID int64, isPrivate bool, action string) (string, map[string]any, bool) {
	switch {
	case action == "main" || action == "home" || action == "panel":
		text, mk := b.MenuMain(ctx, tgUser, isPrivate)
		return text, mk, false
	case action == "user":
		user := b.Resolve(ctx, tgID)
		if user == nil {
			return BindGuideText(), BackMarkup(), false
		}
		if !isPrivate {
			text := Card(Title("用户面板", nil),
				[]string{Row("🔒", "使用方式", "这个功能请私聊机器人使用")})
			return text, BackMarkup(), false
		}
		display := ""
		if fn, ok := tgUser["first_name"].(string); ok {
			display = fn
		}
		return b.AccountCard(ctx, user, display), UserPanelMarkup(), false
	case strings.HasPrefix(action, "group_"):
		groupKey := action[len("group_"):]
		if _, _, ok := userPanelGroup(groupKey); !ok {
			return "", nil, true
		}
		return UserPanelGroupText(groupKey), UserPanelGroupMarkup(groupKey), false
	case action == "server":
		r := b.HandleServer(ctx, tgUser, chatID, "")
		return r.Text, BackMarkup(), false
	case action == "admin" || action == "admin_rankpush":
		r := b.HandleAdmin(ctx, tgUser, chatID, "")
		adminUser := b.Resolve(ctx, tgID)
		if adminUser != nil && adminUser.IsStaff {
			return r.Text, AdminMarkup(adminUser), false
		}
		return r.Text, BackMarkup(), false
	case action == "admin_whois" || action == "admin_reconcile" ||
		action == "admin_rankpush_day" || action == "admin_rankpush_week" ||
		action == "admin_botperms":
		adminUser := b.Resolve(ctx, tgID)
		if adminUser == nil {
			return BindGuideText(), BackMarkup(), false
		}
		if !adminUser.IsStaff {
			text := Card(Title("管理面板", nil),
				[]string{Row("🔒", "访问状态", "仅管理员可用")})
			return text, BackMarkup(), false
		}
		switch action {
		case "admin_whois":
			text := Card(Title("查人", nil), []string{
				Row("🔍", "私聊用法", "/kk 站内名 / TG 号 / IP / 设备，定位到人出管理面板"),
				Row("👥", "群里用法", "回复某人的消息发送 /kk，出精简卡（自动删除）"),
				Row("🎛️", "面板动作", "查到人后可封禁/解封；只读审计角色仅查看"),
			})
			return text, AdminBackMarkup(), false
		case "admin_reconcile":
			r := b.HandleReconcile(ctx, tgUser, chatID, "")
			if r.Markup != nil {
				return r.Text, r.Markup, false
			}
			return r.Text, AdminBackMarkup(), false
		case "admin_rankpush_day", "admin_rankpush_week":
			args := ""
			if action == "admin_rankpush_week" {
				args = "week"
			}
			r := b.HandleRankpush(ctx, tgUser, chatID, args)
			return r.Text, AdminBackMarkup(), false
		default: // admin_botperms
			return b.RenderBotPermsCard(ctx), AdminBackMarkup(), false
		}
	case action == "account" || action == "request" || action == "myrequests" ||
		action == "requestboard" || action == "rules" || action == "login" ||
		action == "govlog" || action == "level" || action == "report":
		if !isPrivate && (action == "request" || action == "myrequests" ||
			action == "login" || action == "govlog" || action == "report") {
			text := Card(Title("私聊使用", nil),
				[]string{Row("🔒", "使用方式", "这个功能请私聊机器人使用")})
			return text, BackMarkup(), false
		}
		var r Reply
		switch action {
		case "account", "level":
			r = b.HandleAccount(ctx, tgUser, chatID, "")
		case "request":
			r = b.HandleRequest(ctx, tgUser, chatID, "")
		case "myrequests":
			r = b.HandleMyRequests(ctx, tgUser, chatID, "")
		case "requestboard":
			r = b.HandleRequestBoard(ctx, tgUser, chatID, "")
		case "rules":
			r = b.HandleRules(ctx, tgUser, chatID, "")
		case "login":
			r = b.HandleLogin(ctx, tgUser, chatID, "")
		case "govlog":
			r = b.HandleGovlog(ctx, tgUser, chatID, "")
		case "report":
			r = b.HandleReport(ctx, tgUser, chatID, "")
		}
		if r.Markup != nil {
			return r.Text, r.Markup, false
		}
		return r.Text, BackMarkup(), false
	case action == "bindings" || action == "transfers" ||
		action == "whyplay" || action == "wants":
		if !isPrivate {
			return PrivateOnlyCard(), b.PrivateOnlyMarkup(ctx), false
		}
		var r Reply
		switch action {
		case "bindings":
			r = b.HandleBindings(ctx, tgUser, chatID, "")
		case "transfers":
			r = b.HandleTransfers(ctx, tgUser, chatID, "")
		case "whyplay":
			r = b.HandleWhyplay(ctx, tgUser, chatID, "")
		case "wants":
			r = b.HandleWants(ctx, tgUser, chatID, "")
		}
		return r.Text, BackMarkup(), false
	case action == "bind":
		user := b.Resolve(ctx, tgID)
		var text string
		if user != nil {
			text = Card(Title("账号绑定", nil), []string{
				Row("✅", "绑定状态", "你的账号已绑定，无需重复绑定；如需更换绑定请联系客服解绑"),
			})
		} else {
			text = BindGuideText()
		}
		return text, BackMarkup(), false
	case action == "help":
		r := b.HandleHelp(ctx, tgUser, chatID, "")
		return r.Text, BackMarkup(), false
	}
	return "", nil, true
}

func (b *Bot) handleWhoisCallback(ctx context.Context, cq map[string]any) {
	data := jStr(cq, "data")
	parts := strings.Split(data, ":")
	cqID := jStr(cq, "id")
	fromUser := jMap(cq, "from")
	tgID, hasTG := tgIDOf(fromUser)
	msg := jMap(cq, "message")
	chat := jMap(msg, "chat")
	chatID, hasChat := jInt(chat, "id")
	messageID, hasMsg := jInt(msg, "message_id")
	var ephID *int64
	if v, ok := jInt(msg, "ephemeral_message_id"); ok {
		ephID = &v
	}
	if ephID == nil && !hasMsg && hasChat && hasTG {
		if v, ok := b.EphemeralMessageFor(chatID, tgID); ok {
			ephID = &v
		}
	}
	if !hasChat || !hasTG || len(parts) < 3 || (!hasMsg && ephID == nil) {
		return
	}
	b.Sender.AnswerCallbackQuery(ctx, cqID, nil, false)
	page := parts[1]
	targetID, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return
	}
	op := ""
	if len(parts) > 3 {
		op = parts[3]
	}
	caller := b.Resolve(ctx, tgID)
	if caller == nil || !caller.IsStaff {
		toast := "仅管理员可用"
		b.Sender.AnswerCallbackQuery(ctx, cqID, &toast, false)
		return
	}
	target := b.UserByID(ctx, targetID)
	if target == nil {
		toast := "目标账号不存在"
		b.Sender.AnswerCallbackQuery(ctx, cqID, &toast, false)
		return
	}
	text, mk := func() (t string, m map[string]any) {
		defer func() {
			if r := recover(); r != nil {
				b.log().Warn("tg whois panel render failed", "data", data, "panic", r)
				t, m = "", nil
			}
		}()
		return b.WhoisRender(ctx, caller, target, page, op)
	}()
	if text == "" && mk == nil {
		return
	}
	if ephID != nil {
		ok, _ := b.Sender.EditEphemeralMessageText(ctx, chatID, tgID, *ephID, text, mk, nil)
		if ok {
			b.rearmEphemeralPanelAutodelete(ctx, chatID, tgID, *ephID)
		}
		return
	}
	ok, _ := b.Sender.EditMessageText(ctx, chatID, messageID, text, mk, nil)
	if ok && chatID != tgID {
		b.rearmGroupPanelAutodelete(ctx, chatID, messageID)
	}
}
