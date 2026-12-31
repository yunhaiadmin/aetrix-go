package tgbot

// adminreply.go 是管理员在 Bot 内直接回复工单/客服消息：
// 管理员私聊收到工单通知（带「回复」按钮）后，点按钮进入回复态，
// 或直接引用回复那条通知消息，下一条文本即作为客服回复：
// 落 ticket_messages（is_admin=true）、工单状态回 open、
// 给用户发工单状态卡 + 回复全文。未绑定账号的客服转接同理
// 直达其 Telegram 私聊（无工单可落）。
// 权限只认 is_staff 且 active 的绑定账号，每次消费现查。

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type adminReplyState struct {
	ticketID int64 // >0 工单回复
	targetTG int64 // >0 未绑定直达
	expires  time.Time
}

var adminReplyStates sync.Map // 管理员 tgID -> adminReplyState

func adminReplySet(tgID int64, st adminReplyState) {
	st.expires = time.Now().Add(10 * time.Minute)
	adminReplyStates.Store(tgID, st)
}

func adminReplyTake(tgID int64) (adminReplyState, bool) {
	v, ok := adminReplyStates.Load(tgID)
	if !ok {
		return adminReplyState{}, false
	}
	st := v.(adminReplyState)
	if time.Now().After(st.expires) {
		adminReplyStates.Delete(tgID)
		return adminReplyState{}, false
	}
	return st, true
}

// staffUserID 现查管理员身份：is_staff 且 active 才认。
func (b *Bot) staffUserID(ctx context.Context, tgID int64) (int64, bool) {
	if b.Pool == nil {
		return 0, false
	}
	var id int64
	err := b.Pool.QueryRow(ctx,
		`SELECT id FROM web_users
		  WHERE telegram_id = $1 AND is_staff = true AND is_active = true`, tgID).Scan(&id)
	return id, err == nil
}

func adminReplyMarkup(ticketID, targetTG int64) map[string]any {
	if ticketID > 0 {
		return markup([]map[string]any{
			cbBtn(fmt.Sprintf("✍️ 回复工单 #%d", ticketID), fmt.Sprintf("adminreply:ticket:%d", ticketID)),
		})
	}
	return markup([]map[string]any{
		cbBtn("✍️ 回复这位用户", fmt.Sprintf("adminreply:tg:%d", targetTG)),
	})
}

func (b *Bot) handleAdminReplyCallback(ctx context.Context, cq map[string]any) {
	data := jStr(cq, "data")
	cqID := jStr(cq, "id")
	tgID, hasTG := tgIDOf(jMap(cq, "from"))
	chatID, _ := jInt(jMap(jMap(cq, "message"), "chat"), "id")
	if !hasTG || chatID != tgID {
		b.Sender.AnswerCallbackQuery(ctx, cqID, nil, false)
		return
	}
	if data == "adminreply:cancel" {
		adminReplyStates.Delete(tgID)
		b.Sender.AnswerCallbackQuery(ctx, cqID, nil, false)
		b.Sender.SendMessage(ctx, tgID, "已取消回复。", nil, nil)
		return
	}
	if _, ok := b.staffUserID(ctx, tgID); !ok {
		ans := "只有管理员能回复工单"
		b.Sender.AnswerCallbackQuery(ctx, cqID, &ans, true)
		return
	}
	b.Sender.AnswerCallbackQuery(ctx, cqID, nil, false)
	parts := strings.Split(data, ":")
	if len(parts) != 3 {
		return
	}
	id, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || id <= 0 {
		return
	}
	var prompt string
	switch parts[1] {
	case "ticket":
		adminReplySet(tgID, adminReplyState{ticketID: id})
		prompt = fmt.Sprintf("✍️ 正在回复工单 #%d\n直接发消息即可，回复会落工单并通知用户（10 分钟内有效）。", id)
	case "tg":
		adminReplySet(tgID, adminReplyState{targetTG: id})
		prompt = "✍️ 正在回复这位未绑定用户\n直接发消息即可，回复会发到他的 Telegram（10 分钟内有效）。"
	default:
		return
	}
	b.Sender.SendMessageFull(ctx, tgID, prompt,
		markup([]map[string]any{cbBtn("取消回复", "adminreply:cancel")}), nil, nil)
}

// 引用回复只认通知首行的已知表头（整行锚定）：通知正文里的
// 用户名/昵称/问题描述全是用户可控文本，旧口径全文正则搜
// 「工单 #(\d+)」会被昵称或描述里的伪造工单号劫持，管理员
// 引用回复误投他人工单（2026-12-31 客服自检 P2）。表头由
// 服务端拼、目标 ID 一律在首行：新工单（support.go /
// tickets.go）、Bot 追问（paidbot2.go）、网页追问
// （tickets.go hUserReply）、未绑定转接（support.go）。
// 旧通知（ID 只在正文）引用回复不再解析，改用通知上的
// 「回复」按钮（callback 带目标 ID，不受影响）。
var (
	adminReplyTicketHeaderRes = []*regexp.Regexp{
		regexp.MustCompile(`^🎫 新工单待处理 · 工单 #(\d+)$`),
		regexp.MustCompile(`^🎫 工单有新追问 · 工单 #(\d+)$`),
		regexp.MustCompile(`^💬 工单有新回复 · 工单 #(\d+)$`),
	}
	adminReplyTGHeaderRe = regexp.MustCompile(`^🎫 人工客服转接（未绑定账号） · Telegram ID (\d+)$`)
)

// quoteReplyTarget 从引用回复的通知首行表头解析目标。
func quoteReplyTarget(msg map[string]any) (adminReplyState, bool) {
	replyTo := jMap(msg, "reply_to_message")
	if replyTo == nil {
		return adminReplyState{}, false
	}
	// 只认引用 Bot 自己发的通知。
	if isBot, _ := jMap(replyTo, "from")["is_bot"].(bool); !isBot {
		return adminReplyState{}, false
	}
	text := jStr(replyTo, "text")
	if text == "" {
		text = jStr(replyTo, "caption")
	}
	first, _, _ := strings.Cut(text, "\n")
	first = strings.TrimSpace(first)
	for _, re := range adminReplyTicketHeaderRes {
		if m := re.FindStringSubmatch(first); m != nil {
			if id, err := strconv.ParseInt(m[1], 10, 64); err == nil && id > 0 {
				return adminReplyState{ticketID: id}, true
			}
			return adminReplyState{}, false
		}
	}
	if m := adminReplyTGHeaderRe.FindStringSubmatch(first); m != nil {
		if id, err := strconv.ParseInt(m[1], 10, 64); err == nil && id > 0 {
			return adminReplyState{targetTG: id}, true
		}
	}
	return adminReplyState{}, false
}

// consumeAdminReply 消费管理员私聊一条非命令文本为客服回复。
// 无回复态且非引用通知、或非管理员时返回 false（不消费）。
func (b *Bot) consumeAdminReply(ctx context.Context, tgID int64, msg map[string]any) bool {
	text := strings.TrimSpace(jStr(msg, "text"))
	if text == "" || strings.HasPrefix(text, "/") {
		return false
	}
	st, ok := adminReplyTake(tgID)
	if !ok {
		st, ok = quoteReplyTarget(msg)
		if !ok {
			return false
		}
	}
	adminID, isStaff := b.staffUserID(ctx, tgID)
	if !isStaff {
		adminReplyStates.Delete(tgID)
		return false
	}
	adminReplyStates.Delete(tgID)

	if st.targetTG > 0 {
		b.Sender.SendMessage(ctx, st.targetTG,
			"💬 <b>人工客服回复</b>\n\n"+escHTML(text), nil, nil)
		b.Sender.SendMessage(ctx, tgID, "✅ 已回复这位用户。", nil, nil)
		return true
	}

	now := time.Now()
	var ownerID int64
	var ownerTG *int64
	err := func() error {
		tx, err := b.Pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if err := tx.QueryRow(ctx,
			`SELECT t.user_id, u.telegram_id FROM tickets t
			   JOIN web_users u ON u.id = t.user_id WHERE t.id = $1`,
			st.ticketID).Scan(&ownerID, &ownerTG); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO ticket_messages (ticket_id, user_id, message, is_admin, created_at)
			 VALUES ($1,$2,$3,true,$4)`, st.ticketID, adminID, text, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE tickets SET status='open', updated_at=$2 WHERE id=$1`,
			st.ticketID, now); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}()
	if err != nil {
		b.log().Warn("管理员 Bot 回复落库失败", "ticket", st.ticketID, "error", err)
		b.Sender.SendMessage(ctx, tgID, "回复失败：工单不存在或落库出错，请稍后再试。", nil, nil)
		return true
	}
	// 通知用户：工单状态卡（与管理端回复同链）+ 回复全文（卡只截断 120 字）。
	b.SendTicketStatusCard(ctx, ownerID, st.ticketID)
	if ownerTG != nil && *ownerTG > 0 {
		b.Sender.SendMessageFull(ctx, *ownerTG,
			fmt.Sprintf("💬 <b>客服回复了你的工单 #%d</b>\n\n%s", st.ticketID, escHTML(text)),
			markup([]map[string]any{cbBtn("🎫 我的工单", "menu:ticket")}), nil, nil)
		// 用户下一条私聊即追问，免去先点查看。
		paidTicketFollowupSet(*ownerTG, ownerID, st.ticketID)
	}
	b.Sender.SendMessage(ctx, tgID,
		fmt.Sprintf("✅ 已回复工单 #%d，用户已收到通知。", st.ticketID), nil, nil)
	return true
}
