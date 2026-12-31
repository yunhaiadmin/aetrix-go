package tgbot

// support.go 是人工客服流程（照参考形态逐格实现，站名 Aetrix）：
// /start support|src_support → 安全验证四选一 → 选咨询类型 →
// 直接描述问题（文字/截图/视频/文件）→ 落站内工单并通知管理员。
// 未绑定账号无站内 user_id，不落工单，改直达管理员私聊转接。

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

type supportState struct {
	stage    string // verified | describe
	category string // 工单 category
	label    string // 咨询类型展示名
	expires  time.Time
}

var supportStates sync.Map // tgID -> supportState

func supportSet(tgID int64, st supportState) {
	st.expires = time.Now().Add(10 * time.Minute)
	supportStates.Store(tgID, st)
}

func supportTake(tgID int64) (supportState, bool) {
	v, ok := supportStates.Load(tgID)
	if !ok {
		return supportState{}, false
	}
	st := v.(supportState)
	if time.Now().After(st.expires) {
		supportStates.Delete(tgID)
		return supportState{}, false
	}
	return st, true
}

func isSupportStartArg(args string) bool {
	a := strings.TrimSpace(args)
	return a == "support" || a == "src_support"
}

// supportVerifyCard 安全验证：单列四行。
func supportVerifyCard(siteName string) (string, map[string]any) {
	text := "<b>人工客服 · 安全验证</b>\n\n" +
		"请先回答问题：如果需要人工协助排查 " + siteName + " 的使用问题，应该选择哪个入口？"
	mk := markup(
		[]map[string]any{cbBtn("人工工单", "support:verify:ok")},
		[]map[string]any{cbBtn("清除浏览记录", "support:verify:bad")},
		[]map[string]any{cbBtn("调整音量", "support:verify:bad")},
		[]map[string]any{cbBtn("跳过片头", "support:verify:bad")},
	)
	return text, mk
}

// supportTypeCard 选咨询类型：双列三行。
func (b *Bot) supportTypeCard(ctx context.Context) (string, map[string]any) {
	text := "✅ <b>验证通过</b>\n\n<b>人工客服</b>\n来源 · 主 Bot · 客服排障页\n\n请选择咨询类型："
	base := strings.TrimRight(strings.TrimSpace(b.paidReadCfg(ctx, "site_url", "")), "/")
	faq := base + "/game/requests"
	register := base + "/"
	if base == "" {
		faq, register = "https://www.aetrix.love/game/requests", "https://www.aetrix.love/"
	}
	mk := markup(
		[]map[string]any{cbBtn("🛒 售前咨询", "support:type:presale"), cbBtn("🔗 注册与绑定", "support:type:bind")},
		[]map[string]any{cbBtn("💬 其他帮助", "support:type:other"), urlBtn("常见问题 ↗", faq)},
		[]map[string]any{urlBtn("官网注册 / 绑定 ↗", register), cbBtn("取消", "support:cancel")},
	)
	return text, mk
}

var supportTypes = map[string]struct{ label, category string }{
	"presale": {"售前咨询", "subscription"},
	"bind":    {"注册与绑定", "account"},
	"other":   {"其他帮助", "other"},
}

func supportDescribeCard(label string) (string, map[string]any) {
	text := "<b>已选择 " + label + "</b>\n\n" +
		"请直接回复描述您的问题或需要咨询的事情（支持文字、截图、视频或文件），发送后立即为您转接人工客服。"
	return text, markup([]map[string]any{cbBtn("取消", "support:cancel")})
}

// startSupportFlow /start support 入口（私聊）。
func (b *Bot) startSupportFlow(ctx context.Context, tgID, chatID int64) Reply {
	siteName := escHTML(b.GetCfg(ctx, "site_name", "Aetrix"))
	text, mk := supportVerifyCard(siteName)
	if b.Sender != nil {
		b.Sender.SendMessageFull(ctx, chatID, text, mk, nil, nil)
		return Reply{Silent: true}
	}
	return pairReply(text, mk)
}

func (b *Bot) handleSupportCallback(ctx context.Context, cq map[string]any) {
	data := jStr(cq, "data")
	cqID := jStr(cq, "id")
	fromUser := jMap(cq, "from")
	tgID, hasTG := tgIDOf(fromUser)
	msg := jMap(cq, "message")
	chat := jMap(msg, "chat")
	chatID, hasChat := jInt(chat, "id")
	messageID, hasMsg := jInt(msg, "message_id")
	if !hasTG || !hasChat || chatID != tgID {
		return
	}
	edit := func(text string, mk map[string]any) {
		if hasMsg {
			_, hasPhoto := msg["photo"]
			if ok, _ := b.Sender.EditPanel(ctx, chatID, messageID, text, mk, hasPhoto, nil); ok {
				return
			}
		}
		b.Sender.SendMessageFull(ctx, chatID, text, mk, nil, nil)
	}
	switch {
	case data == "support:verify:ok":
		b.Sender.AnswerCallbackQuery(ctx, cqID, nil, false)
		supportSet(tgID, supportState{stage: "verified"})
		text, mk := b.supportTypeCard(ctx)
		edit(text, mk)
	case data == "support:verify:bad":
		ans := "回答不正确，请再想想"
		b.Sender.AnswerCallbackQuery(ctx, cqID, &ans, true)
	case strings.HasPrefix(data, "support:type:"):
		b.Sender.AnswerCallbackQuery(ctx, cqID, nil, false)
		st, ok := supportTake(tgID)
		if !ok || st.stage != "verified" {
			siteName := escHTML(b.GetCfg(ctx, "site_name", "Aetrix"))
			text, mk := supportVerifyCard(siteName)
			edit(text, mk)
			return
		}
		t, known := supportTypes[strings.TrimPrefix(data, "support:type:")]
		if !known {
			return
		}
		supportSet(tgID, supportState{stage: "describe", category: t.category, label: t.label})
		text, mk := supportDescribeCard(t.label)
		edit(text, mk)
	case data == "support:cancel":
		b.Sender.AnswerCallbackQuery(ctx, cqID, nil, false)
		supportStates.Delete(tgID)
		edit("已取消人工客服。需要时点官网「联系客服」或发 /start 找我。", BackMarkup())
	}
}

// consumeSupportDescribe 消费描述问题的一条私聊消息（文字或媒体）。
// msg 为原始 message map；返回 true 表示已消费。
func (b *Bot) consumeSupportDescribe(ctx context.Context, tgID int64, msg map[string]any) bool {
	st, ok := supportTake(tgID)
	if !ok || st.stage != "describe" {
		return false
	}
	text := strings.TrimSpace(jStr(msg, "text"))
	caption := strings.TrimSpace(jStr(msg, "caption"))
	mediaKind := ""
	for _, k := range []string{"photo", "video", "document", "voice", "audio", "animation"} {
		if _, has := msg[k]; has {
			mediaKind = k
			break
		}
	}
	if text == "" && caption == "" && mediaKind == "" {
		return false
	}
	if strings.HasPrefix(text, "/") {
		return false
	}
	supportStates.Delete(tgID)
	body := text
	if body == "" {
		body = caption
	}
	if mediaKind != "" {
		note := map[string]string{
			"photo": "[截图]", "video": "[视频]", "document": "[文件]",
			"voice": "[语音]", "audio": "[音频]", "animation": "[动图]",
		}[mediaKind]
		if body == "" {
			body = note + "（见 Telegram 原消息）"
		} else {
			body = note + " " + body
		}
	}
	title := "人工客服 · " + st.label
	detail := body
	if r := []rune(detail); len(r) > 200 {
		detail = string(r[:200]) + "…"
	}

	user := b.Resolve(ctx, tgID)
	if user != nil && b.Pool != nil {
		now := time.Now()
		var ticketID int64
		err := func() error {
			tx, err := b.Pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(ctx)
			if err := tx.QueryRow(ctx,
				`INSERT INTO tickets (user_id, title, category, status, priority, created_at, updated_at)
				 VALUES ($1,$2,$3,'open','medium',$4,$4) RETURNING id`,
				user.ID, title, st.category, now).Scan(&ticketID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO ticket_messages (ticket_id, user_id, message, is_admin, created_at)
				 VALUES ($1,$2,$3,false,$4)`, ticketID, user.ID, body, now); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}()
		if err != nil {
			b.log().Warn("人工客服工单落库失败", "user", user.ID, "error", err)
			b.Sender.SendMessage(ctx, tgID, "转接失败，请稍后再试，或在网页端「求片反馈」里开一单。", nil, nil)
			return true
		}
		b.notifyStaffSupport(ctx, fmt.Sprintf("🎫 新工单待处理 · 工单 #%d\n%s 提交了工单《%s》\n%s", ticketID, escHTML(user.Username), escHTML(title), escHTML(detail)), adminReplyMarkup(ticketID, 0))
		b.Sender.SendMessageFull(ctx, tgID,
			fmt.Sprintf("✅ 已为您转接人工客服，工单 #%d 已创建。客服回复后会在这里通知你，也可以发 /ticket 查看。", ticketID),
			markup([]map[string]any{cbBtn("🎫 我的工单", "menu:ticket")}), nil, nil)
		return true
	}

	// 未绑定：无站内账号可落工单，直达管理员转接。
	from := jMap(msg, "from")
	who := jStr(from, "username")
	if who != "" {
		who = "@" + who
	} else {
		who = jStr(from, "first_name")
	}
	// 目标 Telegram ID 必须在首行表头：管理员引用回复只解析
	// 首行（adminreply.go quoteReplyTarget），正文里的昵称/
	// 描述是用户可控文本、不许当目标来源。
	b.notifyStaffSupport(ctx, fmt.Sprintf("🎫 人工客服转接（未绑定账号） · Telegram ID %d\n%s 咨询《%s》\n%s", tgID, escHTML(who), escHTML(st.label), escHTML(detail)), adminReplyMarkup(0, tgID))
	b.Sender.SendMessage(ctx, tgID, "✅ 已为您转接人工客服。绑定站内账号后，回复会同步到你的工单里。", nil, nil)
	return true
}

func (b *Bot) notifyStaffSupport(ctx context.Context, staffText string, mk map[string]any) {
	if b.Sender == nil || b.Pool == nil {
		return
	}
	rows, err := b.Pool.Query(ctx,
		`SELECT telegram_id FROM web_users
		  WHERE is_staff = true AND is_active = true AND telegram_id IS NOT NULL`)
	if err != nil {
		return
	}
	var staffChats []int64
	for rows.Next() {
		var cid int64
		if err := rows.Scan(&cid); err == nil {
			staffChats = append(staffChats, cid)
		}
	}
	rows.Close()
	if len(staffChats) == 0 {
		return
	}
	sender := b.Sender
	bctx := context.WithoutCancel(ctx)
	safego.Go(b.log(), "tgbot-support-notify", func() {
		for _, cid := range staffChats {
			sender.SendMessageFull(bctx, cid, staffText, mk, nil, nil)
		}
	})
}
