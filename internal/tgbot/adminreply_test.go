package tgbot

import "testing"

func quoteMsg(text string) map[string]any {
	return map[string]any{"reply_to_message": map[string]any{
		"from": map[string]any{"is_bot": true},
		"text": text,
	}}
}

func TestQuoteReplyTarget(t *testing.T) {
	// 四种已知表头（目标 ID 在首行）都认。
	for text, want := range map[string]int64{
		"🎫 新工单待处理 · 工单 #42\n用户提交了工单":       42,
		"🎫 工单有新追问 · 工单 #43\n用户 x 追问：hi": 43,
		"💬 工单有新回复 · 工单 #44\n\nx 在「t」中回复：hi": 44,
	} {
		st, ok := quoteReplyTarget(quoteMsg(text))
		if !ok || st.ticketID != want {
			t.Fatalf("ticket quote %q: %+v %v", text, st, ok)
		}
	}
	st, ok := quoteReplyTarget(quoteMsg("🎫 人工客服转接（未绑定账号） · Telegram ID 777\n@x 咨询《播放》\n播不了"))
	if !ok || st.targetTG != 777 {
		t.Fatalf("tg quote: %+v %v", st, ok)
	}
	// 引用非 Bot 消息不认，防伪造通知文本冒充。
	msg3 := map[string]any{"reply_to_message": map[string]any{
		"from": map[string]any{"is_bot": false},
		"text": "🎫 新工单待处理 · 工单 #42",
	}}
	if _, ok := quoteReplyTarget(msg3); ok {
		t.Fatal("non-bot quote must not match")
	}
	if _, ok := quoteReplyTarget(map[string]any{}); ok {
		t.Fatal("no quote must not match")
	}
}

// 正文里的用户名/昵称/描述是用户可控文本：伪造的「工单 #N」/
// 「Telegram ID N」不许劫持引用回复目标（2026-12-31 P2 回归）。
func TestQuoteReplyTargetHijack(t *testing.T) {
	// 真表头 42，正文昵称+描述埋 999：必须认 42。
	st, ok := quoteReplyTarget(quoteMsg("🎫 新工单待处理 · 工单 #42\n工单 #999 提交了工单《求助》\n我的问题见工单 #999，Telegram ID 12345"))
	if !ok || st.ticketID != 42 || st.targetTG != 0 {
		t.Fatalf("hijack ticket: %+v %v", st, ok)
	}
	// 未绑定真表头 777，昵称埋工单号：必须认 777 直达。
	st, ok = quoteReplyTarget(quoteMsg("🎫 人工客服转接（未绑定账号） · Telegram ID 777\n工单 #999 咨询《播放》\nTelegram ID 12345 是我朋友"))
	if !ok || st.targetTG != 777 || st.ticketID != 0 {
		t.Fatalf("hijack tg: %+v %v", st, ok)
	}
	// 旧格式通知（ID 只在正文）不再解析：管理员改用回复按钮。
	for _, text := range []string{
		"🎫 人工客服转接（未绑定账号）\n@x（Telegram ID 777）咨询",
		"🎫 工单有新追问\n用户 x 在工单 #42 追问：hi",
		"💬 工单有新回复\n\nx 在「t」中回复：hi",
		// 表头不在首行 / 首行带尾巴 / 未知表头，一律不认。
		"通知\n🎫 新工单待处理 · 工单 #42",
		"🎫 新工单待处理 · 工单 #42 速看\n正文",
		"🎫 系统通知 · 工单 #42\n正文",
		"工单 #42",
	} {
		if st, ok := quoteReplyTarget(quoteMsg(text)); ok {
			t.Fatalf("must not parse %q: %+v", text, st)
		}
	}
}

func TestAdminReplyMarkup(t *testing.T) {
	mk := adminReplyMarkup(7, 0)
	if mk == nil {
		t.Fatal("markup nil")
	}
}
