package tgbot

// paidbot2.go 是公费服专属 bot 第二批状态图：工单列表／详情／追问
// 与家庭视图的 handler 与回调。
//
// 覆盖设计稿原口径（用户 2026-12-10 亲令「每个功能都需要有状态图」）：
//   - §8.1 工单回复「不带图」→ 回复提醒与详情均带工单状态卡；
//   - §5.1 P1-2「图只属于订阅总览」→ 求片／工单／家庭／钱包各出其卡。
//
// 追问态：进程内 map（tgID → ticketID），10 分钟过期，一次性消费。
// 追问写 ticket_messages、状态回 open，照 hUserReply
// （internal/plugins/builtin/tickets.go）的条件 UPDATE 抄 SQL。

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

type paidTicketFollowupState struct {
	userID   int64
	ticketID int64
	expires  time.Time
}

var paidTicketFollowups sync.Map // tgID(int64) -> paidTicketFollowupState

func paidTicketFollowupSet(tgID, userID, ticketID int64) {
	paidTicketFollowups.Store(tgID, paidTicketFollowupState{
		userID: userID, ticketID: ticketID, expires: time.Now().Add(10 * time.Minute),
	})
}

func paidTicketFollowupTake(tgID int64) (paidTicketFollowupState, bool) {
	v, ok := paidTicketFollowups.Load(tgID)
	if !ok {
		return paidTicketFollowupState{}, false
	}
	st := v.(paidTicketFollowupState)
	if time.Now().After(st.expires) {
		paidTicketFollowups.Delete(tgID)
		return paidTicketFollowupState{}, false
	}
	return st, true
}

func paidTicketFollowupClear(tgID int64) { paidTicketFollowups.Delete(tgID) }

// paidTicketBadge 派生工单徽：已关闭＞客服已回复＞待回复。
func paidTicketBadge(status string, lastIsAdmin *bool) string {
	if status == "closed" {
		return "已关闭"
	}
	if lastIsAdmin != nil && *lastIsAdmin {
		return "已回复"
	}
	return "待回复"
}

// requestsURL 是求片反馈页深链（/game/requests）。
func (b *Bot) requestsURL(ctx context.Context) string {
	base := strings.TrimRight(strings.TrimSpace(b.paidReadCfg(ctx, "site_url", "")), "/")
	if base == "" {
		return ""
	}
	return base + "/game/requests"
}

// HandleTicket 是 /ticket（P2-1 真实现）：本人最近 10 张工单列表，
// 每行带状态徽与详情按钮；详情发工单状态卡并挂起追问态。
//
// 工单归属用实际用户 ID（gate.User.ID）：工单是个人往来，主账号的
// 工单不对子账号可见；「子账号按主账号算」只管订阅／流量／钱包。
func (b *Bot) HandleTicket(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	if !b.paidBotEnabled(ctx) {
		return textReply(paidBotMaintenanceText)
	}
	tgID, ok := paidBotPrivateGuard(tgUser, chatID)
	if !ok {
		return textReply(paidBotPrivateOnlyText())
	}
	gate := b.resolvePaidGate(ctx, tgID)
	if gate == nil || gate.Tier == paidTierUnbound {
		return textReply(BindGuideText())
	}
	if gate.Tier == paidTierBanned {
		return textReply(paidBotFrozenText)
	}
	if b.Pool == nil {
		return textReply("工单列表暂时出不来，请稍后再试")
	}
	rows, err := b.Pool.Query(ctx,
		`SELECT id, title, status, updated_at FROM tickets
		  WHERE user_id = $1 ORDER BY updated_at DESC LIMIT 10`, gate.User.ID)
	if err != nil {
		b.log().Warn("工单列表查询失败", "user", gate.User.ID, "error", err)
		return textReply("工单列表暂时出不来，请稍后再试")
	}
	defer rows.Close()
	type ticketRow struct {
		id        int64
		title     string
		status    string
		updatedAt time.Time
	}
	var list []ticketRow
	for rows.Next() {
		var r ticketRow
		if err := rows.Scan(&r.id, &r.title, &r.status, &r.updatedAt); err != nil {
			b.log().Warn("工单列表行解析失败", "error", err)
			return textReply("工单列表暂时出不来，请稍后再试")
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return textReply("工单列表暂时出不来，请稍后再试")
	}
	if len(list) == 0 {
		return pairReply("🎫 我的工单\n\n你还没有工单，有问题可以在网页端「求片反馈」里新开一单。",
			markup([]map[string]any{urlBtn("去开一单", b.requestsURL(ctx))}, HomeRow()))
	}
	var sb strings.Builder
	sb.WriteString("🎫 我的工单\n\n")
	btnRows := make([][]map[string]any, 0, len(list)+1)
	for _, r := range list {
		var lastIsAdmin *bool
		err := b.Pool.QueryRow(ctx,
			`SELECT is_admin FROM ticket_messages WHERE ticket_id = $1 ORDER BY id DESC LIMIT 1`,
			r.id).Scan(&lastIsAdmin)
		if err != nil && err != pgx.ErrNoRows {
			b.log().Warn("工单最后消息查询失败", "ticket", r.id, "error", err)
		}
		badge := paidTicketBadge(r.status, lastIsAdmin)
		sb.WriteString(fmt.Sprintf("• %s #%d %s\n  %s\n", badge, r.id, r.title,
			r.updatedAt.Format("01-02 15:04")))
		btnRows = append(btnRows, []map[string]any{
			cbBtn(fmt.Sprintf("查看 #%d", r.id), fmt.Sprintf("ticket:view:%d", r.id)),
		})
	}
	sb.WriteString("\n点「查看」看详情，详情页可直接回复追问。")
	btnRows = append(btnRows, HomeRow())
	return pairReply(sb.String(), markup(btnRows...))
}

// handleTicketCallback 处理 ticket:view:<id>：发工单状态卡；
// 单子 open 时挂起追问态（下一条私聊文本即追问）。
func (b *Bot) handleTicketCallback(ctx context.Context, cq map[string]any) {
	data := jStr(cq, "data")
	cqID := jStr(cq, "id")
	fromUser := jMap(cq, "from")
	tgID, hasTG := tgIDOf(fromUser)
	msg := jMap(cq, "message")
	chat := jMap(msg, "chat")
	chatID, _ := jInt(chat, "id")
	b.Sender.AnswerCallbackQuery(ctx, cqID, nil, false)
	if !hasTG || chatID != tgID {
		return // 只私聊
	}
	idStr := strings.TrimPrefix(data, "ticket:view:")
	ticketID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || ticketID <= 0 {
		return
	}
	gate := b.resolvePaidGate(ctx, tgID)
	if gate == nil || gate.Tier == paidTierUnbound {
		b.Sender.SendMessage(ctx, chatID, BindGuideText(), nil, nil)
		return
	}
	if gate.Tier == paidTierBanned {
		b.Sender.SendMessage(ctx, chatID, paidBotFrozenText, nil, nil)
		return
	}
	if b.Pool == nil {
		b.Sender.SendMessage(ctx, chatID, "工单详情暂时出不来，请稍后再试", nil, nil)
		return
	}
	var status string
	err = b.Pool.QueryRow(ctx,
		`SELECT status FROM tickets WHERE id = $1 AND user_id = $2`,
		ticketID, gate.User.ID).Scan(&status)
	if err != nil {
		b.Sender.SendMessage(ctx, chatID, "这张工单不存在或不属于你", nil, nil)
		return
	}
	handled, _ := b.SendTicketStatusCard(ctx, gate.User.ID, ticketID)
	if !handled {
		b.Sender.SendMessage(ctx, chatID, "工单详情暂时出不来，请稍后再试", nil, nil)
		return
	}
	if status != "closed" {
		paidTicketFollowupSet(tgID, gate.User.ID, ticketID)
		b.Sender.SendMessage(ctx, chatID, "直接发消息即可追问这单（10 分钟内有效）。", nil, nil)
	}
}

// handleFamilyCallback 处理 family:view：家庭版主账号发家庭状态卡；
// 子账号回「请让主账号管理」；非家庭版主账号回防御文案
// （设计稿未定义此分支，见 PR 描述）。
func (b *Bot) handleFamilyCallback(ctx context.Context, cq map[string]any) {
	cqID := jStr(cq, "id")
	fromUser := jMap(cq, "from")
	tgID, hasTG := tgIDOf(fromUser)
	msg := jMap(cq, "message")
	chat := jMap(msg, "chat")
	chatID, _ := jInt(chat, "id")
	b.Sender.AnswerCallbackQuery(ctx, cqID, nil, false)
	if !hasTG || chatID != tgID {
		return // 只私聊
	}
	gate := b.resolvePaidGate(ctx, tgID)
	if gate == nil || gate.Tier == paidTierUnbound {
		b.Sender.SendMessage(ctx, chatID, BindGuideText(), nil, nil)
		return
	}
	if gate.Tier == paidTierBanned {
		b.Sender.SendMessage(ctx, chatID, paidBotFrozenText, nil, nil)
		return
	}
	if gate.IsSubAccount {
		b.Sender.SendMessage(ctx, chatID, "家庭成员由主账号管理，请让主账号管理。", nil, nil)
		return
	}
	handled, _ := b.sendFamilyCard(ctx, gate)
	if !handled {
		b.Sender.SendMessage(ctx, chatID, "你还没有开通家庭版，开通后可以在这里看家庭成员。", nil, nil)
	}
}

// consumeTicketFollowup 消费一条私聊非命令文本为工单追问。
// 无 pending 态、文本是命令、或用户未绑定时返回 false（不消费）。
func (b *Bot) consumeTicketFollowup(ctx context.Context, tgID int64, text string) bool {
	if strings.HasPrefix(strings.TrimSpace(text), "/") {
		return false
	}
	st, ok := paidTicketFollowupTake(tgID)
	if !ok {
		return false
	}
	paidTicketFollowupClear(tgID)
	if b.Pool == nil {
		return true
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return true
	}
	now := time.Now()
	// 条件 UPDATE：已关闭的单不 reopen（照 hUserReply）。
	var newStatus string
	err := b.Pool.QueryRow(ctx,
		`UPDATE tickets SET status = 'open', updated_at = $3
		  WHERE id = $1 AND user_id = $2 AND status != 'closed'
		  RETURNING status`, st.ticketID, st.userID, now).Scan(&newStatus)
	if err != nil {
		// 已关闭或不存在：不写消息，回关闭提示。
		b.Sender.SendMessageFull(ctx, tgID,
			"这单已关闭，有新问题请重新开单。",
			markup([]map[string]any{urlBtn("去开一单", b.requestsURL(ctx))}), nil, nil)
		return true
	}
	if _, err := b.Pool.Exec(ctx,
		`INSERT INTO ticket_messages (ticket_id, user_id, message, is_admin, created_at)
		   VALUES ($1, $2, $3, false, $4)`, st.ticketID, st.userID, text, now); err != nil {
		b.log().Warn("工单追问落库失败", "ticket", st.ticketID, "error", err)
		return true
	}
	// 通知管理员：站内信 in_app 已退役（2026-12-19），收敛到管理员
	// 绑定的 Telegram 私聊（与 HTTP 端 Staff() 同口径）。
	var username string
	_ = b.Pool.QueryRow(ctx, `SELECT username FROM web_users WHERE id = $1`, st.userID).Scan(&username)
	detail := text
	if r := []rune(detail); len(r) > 100 {
		detail = string(r[:100]) + "…"
	}
	if b.Sender != nil {
		// 工单号在首行表头：管理员引用回复只解析首行
		// （adminreply.go quoteReplyTarget）。
		staffText := fmt.Sprintf("🎫 工单有新追问 · 工单 #%d\n用户 %s 追问：%s", st.ticketID, escHTML(username), escHTML(detail))
		if rows, err := b.Pool.Query(ctx,
			`SELECT telegram_id FROM web_users
			  WHERE is_staff = true AND is_active = true AND telegram_id IS NOT NULL`); err == nil {
			var staffChats []int64
			for rows.Next() {
				var cid int64
				if err := rows.Scan(&cid); err == nil {
					staffChats = append(staffChats, cid)
				}
			}
			rows.Close()
			// 后台派发，不把 Telegram 外呼超时压进 bot 更新处理循环。
			if len(staffChats) > 0 {
				sender := b.Sender
				bctx := context.WithoutCancel(ctx)
				safego.Go(b.log(), "tgbot-ticket-followup-notify", func() {
					for _, cid := range staffChats {
						sender.SendMessageFull(bctx, cid, staffText, adminReplyMarkup(st.ticketID, 0), nil, nil)
					}
				})
			}
		}
	}
	// 发更新后的工单卡当作确认。
	b.SendTicketStatusCard(ctx, st.userID, st.ticketID)
	return true
}
