// router.go 对齐 tg_bot/router.py：update 分发全序（总开关 →
// chat_member → callback → inline → widget → 频道马甲 → 群白
// 名单 → 6 位码分流 → 命令解析 → 匿名拦截 → 私聊限定 → 群限流
// → 命令自毁 → 命令开关 → 用户限流 → handler → 回复形态分发）。
package tgbot

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
)

// GroupAnonymousBotID 对齐 router.GROUP_ANONYMOUS_BOT_ID。
const GroupAnonymousBotID = 1087968824

// AnonAdminText 对齐 router.ANON_ADMIN_TEXT。
const AnonAdminText = "🎭 你现在是匿名管理员身份，我认不出是哪位管理员，这个操作办不了。\n请关掉匿名、用你本人身份再发一次就行；你的账号绑定是好的，不用重新绑定。"

// GroupBindCodeText 对齐 router.GROUP_BIND_CODE_TEXT。
const GroupBindCodeText = "⚠️ 绑定码不要发在群里：刚才这枚码群里所有人都能看到，已经作废。\n请在网页重新生成绑定码，然后【私聊】机器人发送，不要发到任何群里。"

// ChannelMaskText 对齐 router.CHANNEL_MASK_TEXT。
const ChannelMaskText = "🎭 本群不允许以频道身份发言，这条消息已删除。\n请用你本人账号发言；频道确需在本群发言，请联系管理员加白名单。"

var privateOnlyCommands = map[string]bool{
	"/vip": true, "/traffic": true, "/ticket": true, "/settings": true,
	"/bind": true,
}

var identityCommands = map[string]bool{
	"/start": true, "/bind": true,
	"/vip": true, "/traffic": true, "/ticket": true, "/settings": true,
}

var groupChatTypes = map[string]bool{"group": true, "supergroup": true}

func isGroupChat(chat map[string]any) bool {
	if chat == nil {
		return false
	}
	t, _ := chat["type"].(string)
	return groupChatTypes[t]
}

// routerState 是 router 的进程内限流状态。
type routerState struct {
	mu            sync.Mutex
	userCmdLimits map[userCmdKey]float64
	groupWindows  map[int64][]float64
}

type userCmdKey struct {
	uid int64
	cmd string
}

const (
	routerMaxTrackedKeys = 10000
	routerRetentionSecs  = 3600.0
	routerGroupWindowSec = 60.0
)

func (b *Bot) routerState() *routerState {
	b.routerOnce.Do(func() {
		b.routerInst = &routerState{
			userCmdLimits: map[userCmdKey]float64{},
			groupWindows:  map[int64][]float64{},
		}
	})
	return b.routerInst
}

// userCmdAllow 对齐 router._user_cmd_allow。
func (st *routerState) userCmdAllow(tgUserID int64, cmd string, seconds float64) bool {
	now := monoNow()
	st.mu.Lock()
	defer st.mu.Unlock()
	key := userCmdKey{uid: tgUserID, cmd: cmd}
	if last, ok := st.userCmdLimits[key]; ok && now-last < seconds {
		return false
	}
	st.userCmdLimits[key] = now
	if len(st.userCmdLimits) > routerMaxTrackedKeys {
		retention := seconds
		if retention < routerRetentionSecs {
			retention = routerRetentionSecs
		}
		cutoff := now - retention
		for k, v := range st.userCmdLimits {
			if v < cutoff {
				delete(st.userCmdLimits, k)
			}
		}
	}
	return true
}

// groupAllow 对齐 router._group_allow。
func (st *routerState) groupAllow(chatID int64, perMinute int) bool {
	now := monoNow()
	windowStart := now - routerGroupWindowSec
	st.mu.Lock()
	defer st.mu.Unlock()
	dq := st.groupWindows[chatID]
	kept := dq[:0]
	for _, ts := range dq {
		if ts >= windowStart {
			kept = append(kept, ts)
		}
	}
	dq = kept
	if len(dq) >= perMinute {
		st.groupWindows[chatID] = dq
		return false
	}
	dq = append(dq, now)
	st.groupWindows[chatID] = dq
	if len(st.groupWindows) > routerMaxTrackedKeys {
		for cid, old := range st.groupWindows {
			k := old[:0]
			for _, ts := range old {
				if ts >= windowStart {
					k = append(k, ts)
				}
			}
			if len(k) == 0 {
				delete(st.groupWindows, cid)
			} else {
				st.groupWindows[cid] = k
			}
		}
	}
	return true
}

// sendReply 对齐 router._send_reply。
func (b *Bot) sendReply(ctx context.Context, chatID int64, text string, markup map[string]any, autodelete bool) {
	if !autodelete {
		b.Sender.SendMessageFull(ctx, chatID, text, markup, nil, nil)
		return
	}
	delay := b.BotMsgDelaySeconds(ctx)
	if delay <= 0 {
		b.Sender.SendMessageFull(ctx, chatID, text, markup, nil, nil)
		return
	}
	ok, _, messageID := b.Sender.SendMessageEx(ctx, chatID, text, markup, nil, nil)
	if ok && messageID != nil && *messageID != 0 {
		b.ScheduleDelete(chatID, *messageID, delay)
	}
}

// sendEphemeralReply 对齐 router._send_ephemeral_reply。
func (b *Bot) sendEphemeralReply(ctx context.Context, chatID int64, text string, markup map[string]any, receiverTGID int64, inGroup bool) {
	receiver := receiverTGID
	ok, errStr, ephID := b.Sender.SendEphemeralMessage(ctx, chatID, text, &receiver, nil, false, markup, nil)
	if !ok {
		b.log().Warn("tg ephemeral send failed, fallback to public reply",
			"chat", chatID, "receiver", receiverTGID, "error", errStr)
		b.sendReply(ctx, chatID, text, markup, inGroup)
		return
	}
	if ephID != nil && *ephID != 0 {
		b.NoteEphemeralMessage(chatID, receiverTGID, *ephID)
		b.ScheduleEphemeralDelete(chatID, receiverTGID, *ephID,
			b.BotMsgDelaySeconds(ctx))
	}
}

// scheduleCmdAutodelete 对齐 router._schedule_cmd_autodelete。
func (b *Bot) scheduleCmdAutodelete(ctx context.Context, chatID, messageID int64) {
	if chatID == 0 || messageID == 0 {
		return
	}
	delay := b.BotCmdDelaySeconds(ctx)
	if delay <= 0 {
		return
	}
	b.ScheduleDelete(chatID, messageID, delay)
}

// replyPaidBotPrivateOnly 对齐 router._reply_private_only（新集口径）：
// 群里发个人命令一律回「请私聊我使用」＋私聊按钮，不回任何数据。
func (b *Bot) replyPaidBotPrivateOnly(ctx context.Context, chatID int64, msg map[string]any) {
	b.sendReply(ctx, chatID, paidBotPrivateOnlyText(), b.PrivateOnlyMarkup(ctx), true)
	messageID, _ := jInt(msg, "message_id")
	b.scheduleCmdAutodelete(ctx, chatID, messageID)
}

// verifyBindCodeUpdate 对齐 router._verify_bind_code。
func (b *Bot) verifyBindCodeUpdate(ctx context.Context, update map[string]any) {
	msg := jMap(update, "message")
	text := strings.TrimSpace(jStr(msg, "text"))
	tgUser := jMap(msg, "from")
	tgUserID, hasTG := tgIDOf(tgUser)
	chat := jMap(msg, "chat")
	chatID, hasChat := jInt(chat, "id")
	if !hasTG || !hasChat {
		return
	}
	reply := b.VerifyBindCode(ctx, tgUserID, chatID, text)
	if reply != "" {
		b.sendReply(ctx, chatID, reply, nil, isGroupChat(chat))
	}
}

// handleGroupBindCode 对齐 router._handle_group_bind_code。
func (b *Bot) handleGroupBindCode(ctx context.Context, update map[string]any, silent bool) {
	msg := jMap(update, "message")
	text := strings.TrimSpace(jStr(msg, "text"))
	chat := jMap(msg, "chat")
	chatID, hasChat := jInt(chat, "id")
	if !hasChat {
		return
	}
	now := wallNow()
	var recID int64
	err := b.Pool.QueryRow(ctx,
		`SELECT id FROM tg_bind_codes
WHERE code = $1 AND user_id IS NOT NULL AND telegram_id IS NULL
AND used_at IS NULL AND expires_at > $2
ORDER BY id DESC LIMIT 1`, text, now).Scan(&recID)
	if err != nil {
		return
	}
	if _, err := b.Pool.Exec(ctx,
		`UPDATE tg_bind_codes SET used_at = $1 WHERE id = $2`, now, recID); err != nil {
		b.log().Error("群内绑定码作废失败", "id", recID, "error", err)
		return
	}
	b.log().Warn("tg 绑定码出现在群聊，已作废", "code_id", recID, "chat", chatID)
	if messageID, ok := jInt(msg, "message_id"); ok && messageID != 0 {
		if okDel, _ := b.Sender.DeleteMessage(ctx, chatID, messageID); !okDel {
			b.log().Warn("tg 删除群内绑定码消息失败", "chat", chatID)
		}
	}
	if !silent {
		b.sendReply(ctx, chatID, GroupBindCodeText, nil, true)
	}
}

// isAnonymousAdmin 对齐 router._is_anonymous_admin。
func isAnonymousAdmin(msg map[string]any) bool {
	if _, ok := msg["sender_chat"]; ok && msg["sender_chat"] != nil {
		return true
	}
	from := jMap(msg, "from")
	id, _ := tgIDOf(from)
	return id == GroupAnonymousBotID
}

// interceptChannelMask 对齐 router._intercept_channel_mask。
func (b *Bot) interceptChannelMask(ctx context.Context, cfg map[string]string, msg map[string]any) bool {
	chat := jMap(msg, "chat")
	if !isGroupChat(chat) {
		return false
	}
	chatID, hasChat := jInt(chat, "id")
	if !hasChat || chatID == 0 || !IsGroupAllowed(cfg, &chatID) {
		return false
	}
	senderChat := MaskSenderChat(msg, &chatID)
	if senderChat == nil {
		return false
	}
	if !IsChannelGuardEnabled(cfg) {
		return false
	}
	scID, _ := jInt(senderChat, "id")
	if IsChannelWhitelisted(cfg, scID) {
		return false
	}
	messageID, _ := jInt(msg, "message_id")
	if okDel, errStr := b.Sender.DeleteMessage(ctx, chatID, messageID); !okDel {
		b.log().Warn("删除频道马甲消息失败", "chat_id", chatID, "error", errStr)
	}
	b.log().Info("channel mask message intercepted", "chat", chatID, "sender_chat", scID)
	if b.routerState().groupAllow(chatID, int(GroupRateLimit(cfg))) {
		b.sendReply(ctx, chatID, ChannelMaskText, nil, true)
	}
	return true
}

// handleChatMember 对齐 router._handle_chat_member（只校验记录、无处置）。
func (b *Bot) handleChatMember(ctx context.Context, cfg map[string]string, cm map[string]any) {
	defer func() {
		if r := recover(); r != nil {
			b.log().Error("chat_member handling failed", "panic", r)
		}
	}()
	chat := jMap(cm, "chat")
	if !isGroupChat(chat) {
		return
	}
	chatID, hasChat := jInt(chat, "id")
	if !hasChat || chatID == 0 || !IsGroupAllowed(cfg, &chatID) {
		return
	}
	newCM := jMap(cm, "new_chat_member")
	status := jStr(newCM, "status")
	if status != "left" && status != "kicked" {
		return
	}
	oldStatus := jStr(jMap(cm, "old_chat_member"), "status")
	if oldStatus == "left" || oldStatus == "kicked" {
		return
	}
	tgUser := jMap(newCM, "user")
	tgID, hasTG := tgIDOf(tgUser)
	if !hasTG {
		return
	}
	if isBot, _ := tgUser["is_bot"].(bool); isBot {
		return
	}
	b.log().Debug("group leave observed (no action)", "chat", chatID, "tg", tgID)
}

// widgetQueryAction 对齐 router._widget_query_action。
func widgetQueryAction(wq map[string]any) string {
	raw := jStr(wq, "data")
	if raw == "" {
		return ""
	}
	var req map[string]any
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		return ""
	}
	action, _ := req["a"].(string)
	return action
}

// dispatchWidgetQuery 对齐 router._dispatch_widget_query（路由表为空集）。
func (b *Bot) dispatchWidgetQuery(ctx context.Context, wq map[string]any) {
	action := widgetQueryAction(wq)
	// _widget_query_routes() 现为空：无已登记动作，全部走未知应答。
	qid := jStr(wq, "id")
	if qid == "" {
		b.log().Warn("widget_query 动作未知且缺 id，无法应答")
		return
	}
	data, _ := json.Marshal(map[string]any{
		"error": "unknown_action", "msg": "未知请求",
	})
	// Python 用 json.dumps(ensure_ascii=False)：中文不转义。Go 的
	// json.Marshal 对 <、>、& 会转义——此 payload 无此三字符，
	// 「未知请求」为中文原文，两侧字节一致。
	dataStr := string(data)
	if ok, errStr := b.Sender.AnswerWidgetQuery(ctx, qid, &dataStr); !ok {
		b.log().Warn("widget_query 未知动作应答失败", "qid", qid, "action", action, "error", errStr)
	}
}

type cmdHandler func(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply

func (b *Bot) commandTable() map[string]cmdHandler {
	// 新命令集（7 条；旧 19 条＋/account、/level、/renew 别名已删）。
	return map[string]cmdHandler{
		"/start": b.HandleStart, "/help": b.HandleHelp, "/bind": b.HandleBind,
		"/vip": b.HandleVip, "/traffic": b.HandleTraffic,
		"/ticket": b.HandleTicket, "/settings": b.HandleSettings,
	}
}

// Dispatch 对齐 router.dispatch。
func (b *Bot) Dispatch(ctx context.Context, update map[string]any) {
	var chatID int64
	var hasChatID bool
	if cqRaw, ok := update["callback_query"]; ok && cqRaw != nil {
		cq := jMap(update, "callback_query")
		chatID, hasChatID = jInt(jMap(jMap(cq, "message"), "chat"), "id")
	} else {
		chatID, hasChatID = jInt(jMap(jMap(update, "message"), "chat"), "id")
	}
	inGroup := false
	defer func() {
		if r := recover(); r != nil {
			b.log().Error("tg dispatch failed", "panic", r)
			if hasChatID && chatID != 0 {
				func() {
					defer func() { _ = recover() }()
					b.sendReply(ctx, chatID, "系统繁忙，请稍后再试", nil, inGroup)
				}()
			}
		}
	}()

	cfg := b.ReadBotConfig(ctx)
	if !PolicyIsEnabled(cfg) {
		return
	}
	if cm, ok := update["chat_member"]; ok && cm != nil {
		b.handleChatMember(ctx, cfg, jMap(update, "chat_member"))
		return
	}
	if _, ok := update["my_chat_member"]; ok {
		return
	}
	if cqRaw, ok := update["callback_query"]; ok && cqRaw != nil {
		cq := jMap(update, "callback_query")
		chat := jMap(jMap(cq, "message"), "chat")
		if isGroupChat(chat) {
			cid, _ := jInt(chat, "id")
			if !IsGroupAllowed(cfg, &cid) {
				return
			}
		}
		b.HandleCallback(ctx, cq)
		return
	}
	if iqRaw, ok := update["inline_query"]; ok && iqRaw != nil {
		b.HandleInlineQuery(ctx, jMap(update, "inline_query"), cfg)
		return
	}
	if wqRaw, ok := update["widget_query"]; ok && wqRaw != nil {
		b.dispatchWidgetQuery(ctx, jMap(update, "widget_query"))
		return
	}
	if _, ok := update["shared_widget_query"]; ok {
		return
	}

	msg := jMap(update, "message")
	if b.interceptChannelMask(ctx, cfg, msg) {
		return
	}
	text := strings.TrimSpace(jStr(msg, "text"))
	chat := jMap(msg, "chat")
	if text == "" {
		// 媒体消息（截图/视频/文件）：仅人工客服描述态消费，其余照旧忽略。
		if !isGroupChat(chat) {
			if tgID, ok := tgIDOf(jMap(msg, "from")); ok {
				b.consumeSupportDescribe(ctx, tgID, msg)
			}
		}
		return
	}
	cid, hasChat := jInt(chat, "id")
	if !hasChat || cid == 0 {
		return
	}
	chatID, hasChatID = cid, true
	tgUser := jMap(msg, "from")
	inGroup = isGroupChat(chat)
	if inGroup && !IsGroupAllowed(cfg, &cid) {
		return
	}
	groupLimit := GroupRateLimit(cfg)

	// 6 位纯数字 → 绑定码分流。
	if pyIsDigit(text) && len([]rune(text)) == 6 {
		if inGroup {
			if isAnonymousAdmin(msg) {
				b.handleGroupBindCode(ctx, update, true)
				b.sendReply(ctx, cid, AnonAdminText, nil, true)
				return
			}
			b.handleGroupBindCode(ctx, update, false)
			return
		}
		if isAnonymousAdmin(msg) {
			b.sendReply(ctx, cid, AnonAdminText, nil, inGroup)
			return
		}
		b.verifyBindCodeUpdate(ctx, update)
		return
	}
	// 第二批：工单追问——详情卡挂起的 pending 态消费下一条私聊非命令文本
	// （6 位绑定码优先、命令优先；只对私聊生效；无 pending 态时不消费）。
	if !inGroup {
		if tgID, ok := tgIDOf(tgUser); ok && b.consumeAdminReply(ctx, tgID, msg) {
			return
		}
		if tgID, ok := tgIDOf(tgUser); ok && b.consumeAdminReply(ctx, tgID, msg) {
			return
		}
		if tgID, ok := tgIDOf(tgUser); ok && b.consumeSupportDescribe(ctx, tgID, msg) {
			return
		}
		if tgID, ok := tgIDOf(tgUser); ok && b.consumeTicketFollowup(ctx, tgID, text) {
			return
		}
	}
	if inGroup && !strings.HasPrefix(text, "/") {
		return
	}
	if !strings.HasPrefix(text, "/") {
		return
	}
	fields := strings.Fields(text)
	firstToken := fields[0]
	cmd := strings.ToLower(strings.SplitN(firstToken, "@", 2)[0])
	args := strings.TrimSpace(string([]rune(text)[len([]rune(firstToken)):]))

	fn := b.commandTable()[cmd]
	if fn == nil {
		b.sendReply(ctx, cid, "未知命令，发送 /help 查看可用命令", nil, inGroup)
		return
	}
	if isAnonymousAdmin(msg) && identityCommands[cmd] {
		b.sendReply(ctx, cid, AnonAdminText, nil, true)
		return
	}
	if privateOnlyCommands[cmd] && inGroup {
		b.replyPaidBotPrivateOnly(ctx, cid, msg)
		return
	}
	if inGroup && !b.routerState().groupAllow(cid, int(groupLimit)) {
		return
	}
	if inGroup {
		messageID, _ := jInt(msg, "message_id")
		b.scheduleCmdAutodelete(ctx, cid, messageID)
	}
	if !IsCommandEnabled(cfg, cmd) {
		b.sendReply(ctx, cid, "该功能已关闭", nil, inGroup)
		return
	}
	tgUID, _ := tgIDOf(tgUser)
	if !b.routerState().userCmdAllow(tgUID, cmd, RateLimitSeconds(cfg)) {
		b.sendReply(ctx, cid, "操作太快了，稍后再试", nil, inGroup)
		return
	}
	var reply Reply
	reply = fn(ctx, tgUser, cid, args)
	if reply.Silent {
		return
	}
	if reply.Ephemeral != nil {
		b.sendEphemeralReply(ctx, cid, reply.Ephemeral.Text,
			reply.Ephemeral.Markup, reply.Ephemeral.ReceiverID, inGroup)
		return
	}
	if cmd == "/start" && !inGroup {
		b.Sender.SendPanel(ctx, cid, reply.Text, reply.Markup, true, nil, nil)
	} else {
		b.sendReply(ctx, cid, reply.Text, reply.Markup, inGroup)
	}

}
