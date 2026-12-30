package tgbot

import "testing"

func TestQuoteReplyTarget(t *testing.T) {
	msg := map[string]any{"reply_to_message": map[string]any{
		"from": map[string]any{"is_bot": true},
		"text": "🎫 新工单待处理 · 工单 #42\n用户提交了工单",
	}}
	st, ok := quoteReplyTarget(msg)
	if !ok || st.ticketID != 42 {
		t.Fatalf("ticket quote: %+v %v", st, ok)
	}
	msg2 := map[string]any{"reply_to_message": map[string]any{
		"from": map[string]any{"is_bot": true},
		"text": "🎫 人工客服转接（未绑定账号）\n@x（Telegram ID 777）咨询",
	}}
	st, ok = quoteReplyTarget(msg2)
	if !ok || st.targetTG != 777 {
		t.Fatalf("tg quote: %+v %v", st, ok)
	}
	// 引用非 Bot 消息不认，防伪造通知文本冒充。
	msg3 := map[string]any{"reply_to_message": map[string]any{
		"from": map[string]any{"is_bot": false},
		"text": "工单 #42",
	}}
	if _, ok := quoteReplyTarget(msg3); ok {
		t.Fatal("non-bot quote must not match")
	}
	if _, ok := quoteReplyTarget(map[string]any{}); ok {
		t.Fatal("no quote must not match")
	}
}

func TestAdminReplyMarkup(t *testing.T) {
	mk := adminReplyMarkup(7, 0)
	if mk == nil {
		t.Fatal("markup nil")
	}
}
