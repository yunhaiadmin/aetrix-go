// reply.go 是 handler 返回值的 Go 形态：Python handler 回 str
// （纯文本）或 (text, reply_markup) 元组，或 router 识别的
// "__ephemeral__" / "__silent__" 标记元组。
package tgbot

// Reply 是 handler 的统一返回。
type Reply struct {
	Text   string
	Markup map[string]any // nil = 不带按钮（str 形态与 (text, None) 同效）

	// Ephemeral 非空时为临时消息标记（router 走 _send_ephemeral_reply）。
	Ephemeral *EphemeralReply
	// Silent 为 true 时 router 直接返回不再发送（"__silent__"）。
	Silent bool
}

// EphemeralReply 是 "__ephemeral__" 标记的载荷。
type EphemeralReply struct {
	Text       string
	Markup     map[string]any
	ReceiverID int64
}

func textReply(s string) Reply { return Reply{Text: s} }

func pairReply(text string, markup map[string]any) Reply {
	return Reply{Text: text, Markup: markup}
}

func ephemeralReply(text string, markup map[string]any, receiverID int64) Reply {
	return Reply{Ephemeral: &EphemeralReply{
		Text: text, Markup: markup, ReceiverID: receiverID,
	}}
}

// tgIDOf 取 tg_user 的 id（Python int(tg_user.get("id") or 0) 的
// 前半：缺失回 (0, false)）。
func tgIDOf(tgUser map[string]any) (int64, bool) {
	if tgUser == nil {
		return 0, false
	}
	id, ok := jInt(tgUser, "id")
	if !ok || id == 0 {
		return 0, false
	}
	return id, true
}
