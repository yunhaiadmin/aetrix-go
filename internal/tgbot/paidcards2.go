package tgbot

// paidcards2.go 是公费服专属 bot 第二批状态图：求片 5 态／工单 3 态／
// 家庭 3 态／钱包 3 态的渲染接线（2026-12-10 用户亲令「机器人每个
// 功能都需要有状态图」）。
//
// 视觉真源：paid-bot-card-mockup-part2.html（14 张卡 08–21）＋
// 第一批渲染器 paidcard.go（复用基底／徽／logo／缓存／降级）。
//
// 被用户新令覆盖的设计稿原口径（代码与 PR 描述须写明）：
//   - §5.1 P1-2「图只属于订阅总览」：已被覆盖——流量三态卡已在
//     第一批，求片／工单／家庭／钱包卡在本批。
//   - §8.1 求片状态变化／工单回复「不带图」：已被覆盖——本批
//     求片与工单提醒实际带图发。
//   - §7.6 钱包「有未支付订单」不单独成态：已被覆盖——21 号卡
//     做成一张带待支付小字的独立卡。
// 其余判定条件、阈值、文案、操作均按设计稿 §7 原文。

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// ---- 时间格式（mockup 混用两种：提交／上架／撤回用全式，
// 最后检查／回复／关闭用短式） ----

func paidFmtFull(t time.Time) string  { return t.Format("2006-01-02 15:04") }
func paidFmtShort(t time.Time) string { return t.Format("01-02 15:04") }

func paidUserLine(username string, userID int64) string {
	return username + " · ID " + strconv.FormatInt(userID, 10)
}

func paidSiteBase(ctx context.Context, b *Bot) string {
	return strings.TrimRight(strings.TrimSpace(b.paidReadCfg(ctx, "site_url", "")), "/")
}

func paidTruncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// paidSeasonShort 把求片 season 值写成卡面格式（mockup「S01 共 12 集」）。
func paidSeasonShort(season *string) string {
	if season == nil {
		return ""
	}
	text := strings.TrimSpace(*season)
	if text == "" || text == "all" {
		return ""
	}
	if text == "0" {
		return "特别篇"
	}
	if n, err := strconv.Atoi(text); err == nil && n > 0 {
		return fmt.Sprintf("S%02d", n)
	}
	return text
}

// ---- 求片 ----

type paidSeekCardData struct {
	RequestID    int64
	Username     string
	UserID       int64
	MovieName    string
	Type         string // 剧集/电影
	Kind         string // seek/chase/missing_episodes
	Status       string // pending/approved/completed/rejected/withdrawn
	Season       *string
	AdminNote    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	EmbyItemID   *string
	MissingCount int // chase/missing_episodes 缺集数（-1 = 未知）
	LastChecked  *time.Time
	EpisodeCount int // completed 已入库集数（-1 = 未知/不适用）
}

// paidSeekCardInput 把求片数据映射成渲染输入（§7.3＋mockup 08–12）。
func paidSeekCardInput(d paidSeekCardData, now time.Time) paidCardInput {
	in := paidCardInput{Theme: "dark", UserLine: paidUserLine(d.Username, d.UserID)}
	family := "《" + d.MovieName + "》"
	if d.Type != "" {
		family += " · " + d.Type
	}
	in.FamilyLine = family
	switch d.Status {
	case "approved":
		in.Badge, in.BadgeStyle = "进行中", paidCardBadgeDoing
		in.PlanName = "已通过，正在找片"
		if (d.Kind == "chase" || d.Kind == "missing_episodes") && d.MissingCount >= 0 {
			line := fmt.Sprintf("进行中 · 追新中，缺 %d 集", d.MissingCount)
			if d.LastChecked != nil {
				line += " · 最后检查 " + paidFmtShort(*d.LastChecked)
			}
			in.ExpiryLine = line
		} else {
			in.ExpiryLine = "进行中 · 通过于 " + paidFmtShort(d.UpdatedAt)
		}
		in.BalanceLine = "在「我的求片」查看进度"
	case "completed":
		in.Badge, in.BadgeStyle = "已上架", paidCardBadgeOK
		in.PlanName = "已入库，可以看了"
		line := "已上架 · " + paidFmtFull(d.UpdatedAt)
		if d.EpisodeCount >= 0 {
			if s := paidSeasonShort(d.Season); s != "" {
				line += fmt.Sprintf(" · %s 共 %d 集", s, d.EpisodeCount)
			} else {
				line += fmt.Sprintf(" · 共 %d 集", d.EpisodeCount)
			}
		}
		in.ExpiryLine = line
		in.BalanceLine = "去详情页观看"
	case "rejected":
		in.Badge, in.BadgeStyle = "未通过", paidCardBadgeBad
		in.PlanName = "这次没通过"
		if strings.TrimSpace(d.AdminNote) != "" {
			in.ExpiryLine = "未通过 · 原因：" + strings.TrimSpace(d.AdminNote)
		} else {
			in.ExpiryLine = "未通过"
		}
		in.BalanceLine = "重新求片"
	case "withdrawn":
		in.Badge, in.BadgeStyle = "已撤回", paidCardBadgeIdle
		in.PlanName = "你已撤回这条求片"
		in.PlanDim, in.ExpiryDim, in.HideBalanceRow = true, true, true
		in.ExpiryLine = "已撤回 · 撤回于 " + paidFmtFull(d.UpdatedAt) + " · 终态"
	default: // pending 与未知状态：按待处理兜底（loader 只放行已知状态）。
		in.Badge, in.BadgeStyle = "待处理", paidCardBadgeWarn
		in.PlanName = "已收到，正在排队"
		in.ExpiryLine = "待处理 · 提交于 " + paidFmtFull(d.CreatedAt)
		in.BalanceLine = "可撤回 · 在「我的求片」查看"
	}
	return in
}

// paidSeekCardMarkup 是求片卡的唯一主按钮（URL 深链；已撤回无操作）。
func paidSeekCardMarkup(b *Bot, ctx context.Context, d paidSeekCardData) map[string]any {
	base := paidSiteBase(ctx, b)
	if base == "" {
		return nil
	}
	requests := base + "/game/requests?tab=mine"
	switch d.Status {
	case "completed":
		if d.EmbyItemID != nil && *d.EmbyItemID != "" {
			return markup([]map[string]any{urlBtn("去看看", base+"/media/"+*d.EmbyItemID)})
		}
		return markup([]map[string]any{urlBtn("去看看", requests)})
	case "rejected":
		return markup([]map[string]any{urlBtn("重新求片", base+"/game/requests")})
	case "withdrawn":
		return nil
	default:
		return markup([]map[string]any{urlBtn("查看我的求片", requests)})
	}
}

// loadSeekCardData 现查一条求片的卡数据（每次现查，不读缓存的状态结论）。
func (b *Bot) loadSeekCardData(ctx context.Context, requestID int64) (*paidSeekCardData, error) {
	d := &paidSeekCardData{RequestID: requestID, MissingCount: -1, EpisodeCount: -1}
	var kind, status, typ, name, note *string
	var season, emby, tmdbID *string
	var created, updated time.Time
	err := b.Pool.QueryRow(ctx,
		`SELECT user_id, movie_name, type, request_kind, status, season,
		        admin_note, created_at, updated_at, emby_item_id, tmdb_id
		   FROM movie_requests WHERE id = $1`, requestID).Scan(
		&d.UserID, &d.MovieName, &typ, &kind, &status, &season,
		&note, &created, &updated, &emby, &tmdbID)
	if err != nil {
		return nil, err
	}
	_ = name
	d.Type = strValOf(typ)
	d.Kind = strValOf(kind)
	if d.Kind == "" {
		d.Kind = "seek"
	}
	d.Status = strValOf(status)
	d.Season = season
	d.AdminNote = strValOf(note)
	d.CreatedAt, d.UpdatedAt = created, updated
	d.EmbyItemID = emby
	if err := b.Pool.QueryRow(ctx,
		`SELECT username FROM web_users WHERE id = $1`, d.UserID).Scan(&d.Username); err != nil {
		return nil, err
	}
	// 追新/补集：缺集数与最后检查走 emby_missing_episode_records 活表。
	if d.Kind == "chase" || d.Kind == "missing_episodes" {
		if tmdbID != nil && *tmdbID != "" {
			var cnt *int64
			var last *time.Time
			if err := b.Pool.QueryRow(ctx,
				`SELECT missing_count, last_checked_at FROM emby_missing_episode_records
				  WHERE tmdb_id = $1 AND status = 'open' LIMIT 1`, *tmdbID).Scan(&cnt, &last); err == nil {
				if cnt != nil {
					d.MissingCount = int(*cnt)
				}
				d.LastChecked = last
			}
		}
	}
	// 已上架：集数走 emby_items（GUID → series 行 → episode 计数）。
	if d.Status == "completed" && emby != nil && *emby != "" {
		var seriesID int64
		if err := b.Pool.QueryRow(ctx,
			`SELECT id FROM emby_items WHERE guid = $1 AND item_type = 'series'`, *emby).Scan(&seriesID); err == nil {
			var n int64
			if err := b.Pool.QueryRow(ctx,
				`SELECT count(*) FROM emby_items
				  WHERE series_id = $1 AND item_type = 'episode' AND merged_into_id IS NULL`,
				seriesID).Scan(&n); err == nil {
				d.EpisodeCount = int(n)
			}
		}
	}
	return d, nil
}

// ---- 工单 ----

type paidTicketCardData struct {
	TicketID    int64
	Username    string
	UserID      int64
	Title       string
	Status      string // open/closed
	LastIsAdmin *bool  // 最后一条是谁发的（nil = 无人回复）
	LastMessage string
	LastAt      *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// paidTicketCardInput 把工单数据映射成渲染输入（§7.4＋mockup 13–15）。
func paidTicketCardInput(d paidTicketCardData, now time.Time) paidCardInput {
	in := paidCardInput{Theme: "dark", UserLine: paidUserLine(d.Username, d.UserID)}
	in.FamilyLine = "工单 · " + d.Title
	switch {
	case d.Status == "closed":
		in.Badge, in.BadgeStyle = "已关闭", paidCardBadgeIdle
		in.PlanName = "这单已关闭"
		in.PlanDim, in.ExpiryDim = true, true
		in.ExpiryLine = "已关闭 · 关闭于 " + paidFmtShort(d.UpdatedAt) + " · 已解决"
		in.BalanceLine = "有新问题请重新开单"
	case d.LastIsAdmin != nil && *d.LastIsAdmin:
		in.Badge, in.BadgeStyle = "已回复", paidCardBadgeDoing
		in.PlanName = "客服已回复，去看看"
		at := ""
		if d.LastAt != nil {
			at = paidFmtShort(*d.LastAt)
		}
		in.ExpiryLine = "已回复 · 客服 " + at + " 回复：" + paidTruncRunes(d.LastMessage, 30)
		in.BalanceLine = "查看回复 · 继续追问"
	default:
		in.Badge, in.BadgeStyle = "待回复", paidCardBadgeWarn
		in.PlanName = "已收到，等客服回复"
		in.ExpiryLine = "待回复 · 你 " + paidFmtShort(d.CreatedAt) + " 发起 · 暂无客服回复"
		in.BalanceLine = "发消息追问"
	}
	return in
}

// paidTicketCardCaption 是工单卡的 caption（详情摘要；客服回复原文截断）。
// framing 按「影事」口吻：数据行（标题、回复原文）一字不动，
// 只把「工单」改成「你的工单」。
func paidTicketCardCaption(d paidTicketCardData) string {
	switch {
	case d.Status == "closed":
		return "你的工单 · " + d.Title + "\n这单已关闭，有新问题请重新开单。"
	case d.LastIsAdmin != nil && *d.LastIsAdmin:
		return "你的工单 · " + d.Title + "\n客服已回复：" + paidTruncRunes(d.LastMessage, 120)
	default:
		return "你的工单 · " + d.Title + "\n已收到，等客服回复。发消息即可追问。"
	}
}

// paidTicketCardMarkup 是工单卡的按钮：已关闭给「重新开单」深链，
// 其余两态的操作是「发文字追问」，不挂按钮。
func paidTicketCardMarkup(b *Bot, ctx context.Context, d paidTicketCardData) map[string]any {
	if d.Status != "closed" {
		return nil
	}
	if base := paidSiteBase(ctx, b); base != "" {
		return markup([]map[string]any{urlBtn("重新开单", base+"/game/requests")})
	}
	return nil
}

// loadTicketCardData 现查一张工单的卡数据。
func (b *Bot) loadTicketCardData(ctx context.Context, ticketID int64) (*paidTicketCardData, error) {
	d := &paidTicketCardData{TicketID: ticketID}
	if err := b.Pool.QueryRow(ctx,
		`SELECT user_id, title, status, created_at, updated_at
		   FROM tickets WHERE id = $1`, ticketID).Scan(
		&d.UserID, &d.Title, &d.Status, &d.CreatedAt, &d.UpdatedAt); err != nil {
		return nil, err
	}
	if err := b.Pool.QueryRow(ctx,
		`SELECT username FROM web_users WHERE id = $1`, d.UserID).Scan(&d.Username); err != nil {
		return nil, err
	}
	var msg *string
	var isAdmin *bool
	var at *time.Time
	if err := b.Pool.QueryRow(ctx,
		`SELECT message, is_admin, created_at FROM ticket_messages
		  WHERE ticket_id = $1 ORDER BY id DESC LIMIT 1`, ticketID).Scan(&msg, &isAdmin, &at); err != nil && err != pgx.ErrNoRows {
		return nil, err
	}
	d.LastMessage = strValOf(msg)
	d.LastIsAdmin = isAdmin
	d.LastAt = at
	return d, nil
}

// ---- 家庭 ----

type paidFamilyMember struct {
	Username string
	IsMain   bool
	Abnormal bool // 已停用
}

type paidFamilyCardData struct {
	Username    string
	UserID      int64
	PlanName    string
	Limit       int
	ActiveCount int                // 在用名额（活跃子账号数）
	Members     []paidFamilyMember // 首行是主账号，其余是子账号
}

// paidFamilyCardInput 把家庭数据映射成渲染输入（§7.5＋mockup 16–18）。
func paidFamilyCardInput(d paidFamilyCardData, now time.Time) paidCardInput {
	in := paidCardInput{Theme: "dark", UserLine: paidUserLine(d.Username, d.UserID)}
	in.FamilyLine = "家庭版 · 主账号"
	in.HideExpiryRow = true
	abnormal := false
	for _, m := range d.Members {
		row := m.Username
		if m.IsMain {
			row += "（主账号）"
		}
		if m.Abnormal {
			abnormal = true
			in.ExtraRows = append(in.ExtraRows, paidCardExtraRow{Text: row + " · 已停用", BadSuffix: "已停用"})
		} else {
			in.ExtraRows = append(in.ExtraRows, paidCardExtraRow{Text: row + " · 正常"})
		}
	}
	switch {
	case abnormal:
		in.Badge, in.BadgeStyle = "有成员异常", paidCardBadgeBad
		in.PlanName = "有成员被停用"
		in.BalanceLine = "去「家庭管理」处理"
	case d.ActiveCount >= d.Limit:
		in.Badge, in.BadgeStyle = "名额已满", paidCardBadgeIdle
		in.PlanName = fmt.Sprintf("家庭成员已满（%d/%d）", d.ActiveCount, d.Limit)
		in.BalanceLine = "在「家庭管理」查看成员"
	default:
		in.Badge = fmt.Sprintf("还可加 %d 人", d.Limit-d.ActiveCount)
		in.BadgeStyle = paidCardBadgeOK
		in.PlanName = fmt.Sprintf("家庭成员 %d/%d，还可加 %d 人", d.ActiveCount, d.Limit, d.Limit-d.ActiveCount)
		in.BalanceLine = "在「家庭管理」添加成员"
	}
	return in
}

// paidFamilyCardCaption 是家庭卡的 caption（framing 按「影事」口吻：
// 数据行（PlanName）一字不动，只把「家庭成员」改成「你的家庭」）。
func paidFamilyCardCaption(in paidCardInput) string {
	return "你的家庭\n" + in.PlanName
}

// paidFamilyCardMarkup 是家庭卡的唯一主按钮：管理成员深链。
func paidFamilyCardMarkup(b *Bot, ctx context.Context) map[string]any {
	if base := paidSiteBase(ctx, b); base != "" {
		return markup([]map[string]any{urlBtn("管理成员", base+"/game/account/team")})
	}
	return nil
}

// loadFamilyCardData 现查家庭版主账号的卡数据（gate 已判定是家庭版
// 主账号；子账号不进这里）。名额上限走套餐 entitlements 的
// sub_account_limit（与 biz subaccounts.go 同口径）。
func (b *Bot) loadFamilyCardData(ctx context.Context, gate *paidGate) (*paidFamilyCardData, error) {
	d := &paidFamilyCardData{
		Username: gate.User.Username, UserID: gate.User.ID,
		PlanName: gate.Sub.PlanName,
	}
	if gate.Sub != nil {
		var raw *string
		if err := b.Pool.QueryRow(ctx,
			`SELECT entitlements FROM subscription_plans WHERE id = $1`,
			gate.Sub.PlanID).Scan(&raw); err == nil && raw != nil {
			var ents map[string]any
			if err := json.Unmarshal([]byte(*raw), &ents); err == nil {
				if v, ok := ents["sub_account_limit"]; ok {
					if f, ok := v.(float64); ok && f > 0 {
						d.Limit = int(f)
					}
				}
			}
		}
	}
	rows, err := b.Pool.Query(ctx,
		`SELECT id, username, is_active FROM web_users
		  WHERE parent_user_id = $1 ORDER BY id ASC`, gate.EffectiveID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	d.Members = append(d.Members, paidFamilyMember{Username: gate.User.Username, IsMain: true})
	for rows.Next() {
		var id int64
		var name string
		var active *bool
		if err := rows.Scan(&id, &name, &active); err != nil {
			return nil, err
		}
		abnormal := active == nil || !*active
		if !abnormal {
			d.ActiveCount++
		}
		d.Members = append(d.Members, paidFamilyMember{Username: name, Abnormal: abnormal})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return d, nil
}

// ---- 钱包 ----

// paidWalletLowCents 是余额不足阈值（§7.6：够买一次 100GB，$0.30）。
const paidWalletLowCents = 30

type paidWalletCardData struct {
	Username          string
	UserID            int64
	PlanName          string
	Expiry            *time.Time // 订阅到期日（nil = 无订阅）
	BalanceCents      int64
	UnpaidCount       int
	UnpaidAmountCents int64 // 最早一笔待支付单的金额
	UnpaidAt          *time.Time
}

// paidWalletCardInput 把钱包数据映射成渲染输入（§7.6＋mockup 19–21）。
// 有未支付订单优先于余额不足（付了那单余额就回来，是更优先的动作）。
func paidWalletCardInput(d paidWalletCardData, now time.Time) paidCardInput {
	in := paidCardInput{Theme: "dark", UserLine: paidUserLine(d.Username, d.UserID)}
	in.PlanName = "钱包余额 " + formatPaidMoney(d.BalanceCents)
	if d.Expiry != nil {
		in.FamilyLine = d.PlanName + " · 到期 " + d.Expiry.Format("2006-01-02")
	} else {
		in.FamilyLine = "暂无订阅"
	}
	switch {
	case d.UnpaidCount > 0:
		in.Badge, in.BadgeStyle = "待支付", paidCardBadgeWarn
		at := ""
		if d.UnpaidAt != nil {
			at = paidFmtShort(*d.UnpaidAt)
		}
		in.ExpiryLine = fmt.Sprintf("有 %d 笔充值待支付 · %s · %s 创建",
			d.UnpaidCount, formatPaidMoney(d.UnpaidAmountCents), at)
		in.BalanceLine = "去钱包完成支付"
	case d.BalanceCents < paidWalletLowCents:
		in.Badge, in.BadgeStyle = "余额不足", paidCardBadgeWarn
		in.PlanWarn, in.ExpiryWarn = true, true
		in.ExpiryLine = "余额不足 · 不够买一次流量，100GB 需 $0.30"
		in.BalanceLine = "去钱包充值"
	default:
		in.Badge, in.BadgeStyle = "余额正常", paidCardBadgeOK
		in.ExpiryLine = "余额正常 · 够买一次 100GB 流量（$0.30）"
		in.BalanceLine = "去钱包充值"
	}
	return in
}

// paidWalletCardCaption 是钱包卡的 caption（framing 按「影事」口吻：
// 数据行（PlanName、ExpiryLine：金额／笔数／日期）一字不动，
// 只把「钱包」改成「你的钱包」）。
func paidWalletCardCaption(in paidCardInput) string {
	return "你的钱包\n" + in.PlanName + "\n" + in.ExpiryLine
}

// paidWalletCardMarkup 是钱包卡的唯一主按钮：去钱包深链。
func paidWalletCardMarkup(b *Bot, ctx context.Context) map[string]any {
	if u := b.walletURL(ctx); u != "" {
		return markup([]map[string]any{urlBtn("去钱包", u)})
	}
	return nil
}

// loadWalletCardData 现查钱包卡数据（余额与待支付单都按 EffectiveID
// 算，子账号按主账号算——与 /vip 同口径）。
func (b *Bot) loadWalletCardData(ctx context.Context, gate *paidGate) (*paidWalletCardData, error) {
	d := &paidWalletCardData{Username: gate.User.Username, UserID: gate.User.ID}
	if gate.Sub != nil {
		d.PlanName = gate.Sub.PlanName
		exp := gate.Sub.EndDate
		d.Expiry = &exp
	}
	d.BalanceCents = b.loadWalletBalanceCents(ctx, gate.EffectiveID)
	var count int64
	if err := b.Pool.QueryRow(ctx,
		`SELECT count(*) FROM wallet_topup_orders
		  WHERE user_id = $1 AND status = 'pending'`, gate.EffectiveID).Scan(&count); err != nil {
		return nil, err
	}
	d.UnpaidCount = int(count)
	if count > 0 {
		var amount int64
		var at time.Time
		if err := b.Pool.QueryRow(ctx,
			`SELECT amount_usd_fen, created_at FROM wallet_topup_orders
			  WHERE user_id = $1 AND status = 'pending'
			  ORDER BY created_at ASC LIMIT 1`, gate.EffectiveID).Scan(&amount, &at); err != nil {
			return nil, err
		}
		d.UnpaidAmountCents = amount
		d.UnpaidAt = &at
	}
	return d, nil
}

// ---- 发送骨架（与 SendExpiryReminderCard 同口径） ----

// paidCard2Fingerprint 是第二批卡的缓存指纹：种类＋关键状态＋
// 图面数字（只缓存图字节，状态结论每次现查）。
func paidCard2Fingerprint(kind string, parts ...string) string {
	return kind + "|" + strings.Join(parts, "|")
}

// paidCard2PNG 取第二批卡图字节：先查进程内缓存，未命中再渲染。
func (b *Bot) paidCard2PNG(ctx context.Context, userID int64, fp string, in paidCardInput) ([]byte, bool) {
	now := wallNow()
	if pngBytes, ok := paidCardCacheStore.get(userID, fp, now); ok {
		return pngBytes, true
	}
	pngBytes, _, err := paidCardRenderFunc(in)
	if err != nil {
		b.log().Warn("tg 第二批卡渲染失败，回落文字版")
		return nil, false
	}
	paidCardCacheStore.put(userID, fp, pngBytes, now,
		time.Duration(b.paidBotCardCacheTTLSeconds(ctx))*time.Second)
	return pngBytes, true
}

// paidCard2Gate 是第二批卡发送前的通用门禁：总开关／卡开关／
// Sender／用户绑定／封禁。未接手回 handled=false（调用方走原有
// 文字路径）；接手后返回 gate 与 tgID。
func (b *Bot) paidCard2Gate(ctx context.Context, userID int64) (*paidGate, int64, bool) {
	if b == nil || b.Sender == nil || b.Pool == nil {
		return nil, 0, false
	}
	if !b.paidBotEnabled(ctx) || !b.paidBotCardEnabled(ctx) {
		return nil, 0, false
	}
	var tgID *int64
	if err := b.Pool.QueryRow(ctx,
		`SELECT telegram_id FROM web_users WHERE id = $1`, userID).Scan(&tgID); err != nil || tgID == nil {
		return nil, 0, false
	}
	gate := b.resolvePaidGate(ctx, *tgID)
	if gate == nil || gate.Tier == paidTierUnbound || gate.Tier == paidTierBanned {
		return nil, 0, false
	}
	return gate, *tgID, true
}

// paidCard2Send 发一张第二批卡：图成功算送达；渲染／发图失败回落
// 文字版＋提示行；文字回落再失败才算未送达。只发往用户本人 DM。
func (b *Bot) paidCard2Send(ctx context.Context, userID int64, fp string, in paidCardInput, caption string, mk map[string]any) (handled, ok bool) {
	_, tgID, handled := b.paidCard2Gate(ctx, userID)
	if !handled {
		return false, false
	}
	if pngBytes, ok := b.paidCard2PNG(ctx, userID, fp, in); ok {
		if ok2, reason := b.Sender.SendPhotoBytes(ctx, tgID, caption, mk, pngBytes, nil); ok2 {
			b.log().Info("tg 第二批状态卡已发送")
			return true, true
		} else {
			b.log().Warn("tg 第二批卡图片发送失败，回落文字版", "error", reason)
		}
	}
	text := paidCardFallbackText(caption)
	if ok2, reason := b.Sender.SendMessageFull(ctx, tgID, text, mk, nil, nil); ok2 {
		return true, true
	} else {
		b.log().Warn("tg 第二批卡文字回落发送失败", "error", reason)
		return true, false
	}
}

// SendSeekStatusCard 发求片状态变化卡（§8.1 新令：带图发）。
// caption 沿用通知原文（title＋content，调用方即 biz 接线），
// 不另写文案。handled=false 时调用方走原有 notify 文字路径。
func (b *Bot) SendSeekStatusCard(ctx context.Context, userID, requestID int64, title, content string) (handled, ok bool) {
	d, err := b.loadSeekCardData(ctx, requestID)
	if err != nil {
		b.log().Warn("tg 求片卡数据读取失败", "error", err)
		return false, false
	}
	if d.UserID != userID {
		// 归属不符（附议人收到的应是自己的卡，调用方按人传参）：
		// 不发错人的卡。
		return false, false
	}
	fp := paidCard2Fingerprint("seek", strconv.FormatInt(requestID, 10), d.Status,
		strconv.Itoa(d.MissingCount), strconv.Itoa(d.EpisodeCount))
	in := paidSeekCardInput(*d, wallNow())
	caption := paidReminderCaption(title, content)
	return b.paidCard2Send(ctx, userID, fp, in, caption, paidSeekCardMarkup(b, ctx, *d))
}

// SendTicketStatusCard 发工单状态卡（§8.1 新令：客服回复带图）。
func (b *Bot) SendTicketStatusCard(ctx context.Context, userID, ticketID int64) (handled, ok bool) {
	d, err := b.loadTicketCardData(ctx, ticketID)
	if err != nil {
		b.log().Warn("tg 工单卡数据读取失败", "error", err)
		return false, false
	}
	if d.UserID != userID {
		return false, false
	}
	last := "none"
	if d.LastIsAdmin != nil {
		if *d.LastIsAdmin {
			last = "admin"
		} else {
			last = "user"
		}
	}
	fp := paidCard2Fingerprint("ticket", strconv.FormatInt(ticketID, 10), d.Status, last,
		d.UpdatedAt.Format("20060102150405"))
	in := paidTicketCardInput(*d, wallNow())
	return b.paidCard2Send(ctx, userID, fp, in,
		paidTicketCardCaption(*d), paidTicketCardMarkup(b, ctx, *d))
}

// sendFamilyCard 发家庭视图卡（仅家庭版主账号；子账号调它回 false）。
func (b *Bot) sendFamilyCard(ctx context.Context, gate *paidGate) (handled, ok bool) {
	if gate == nil || gate.IsSubAccount || gate.Tier != paidTierActive ||
		!strings.Contains(gate.Sub.PlanName, "家庭") {
		return false, false
	}
	d, err := b.loadFamilyCardData(ctx, gate)
	if err != nil {
		b.log().Warn("tg 家庭卡数据读取失败", "error", err)
		return false, false
	}
	fp := paidCard2Fingerprint("family", strconv.FormatInt(gate.EffectiveID, 10),
		strconv.Itoa(d.ActiveCount), strconv.Itoa(d.Limit),
		strconv.Itoa(len(d.Members)))
	in := paidFamilyCardInput(*d, wallNow())
	caption := paidFamilyCardCaption(in)
	return b.paidCard2Send(ctx, gate.User.ID, fp, in, caption, paidFamilyCardMarkup(b, ctx))
}

// sendWalletCard 发钱包卡（状态按现查结论：待支付＞余额不足＞正常）。
// 返回 (handled, ok)：未接手时 handled=false。
func (b *Bot) sendWalletCard(ctx context.Context, gate *paidGate) (handled, ok bool) {
	if gate == nil {
		return false, false
	}
	d, err := b.loadWalletCardData(ctx, gate)
	if err != nil {
		b.log().Warn("tg 钱包卡数据读取失败", "error", err)
		return false, false
	}
	state := "ok"
	if d.UnpaidCount > 0 {
		state = "unpaid"
	} else if d.BalanceCents < paidWalletLowCents {
		state = "low"
	}
	fp := paidCard2Fingerprint("wallet", strconv.FormatInt(gate.EffectiveID, 10), state,
		strconv.FormatInt(d.BalanceCents, 10), strconv.Itoa(d.UnpaidCount))
	in := paidWalletCardInput(*d, wallNow())
	caption := paidWalletCardCaption(in)
	return b.paidCard2Send(ctx, gate.User.ID, fp, in, caption, paidWalletCardMarkup(b, ctx))
}

// sendWalletCardIfAbnormal 只在钱包异常（余额不足／有未支付订单）
// 时发钱包卡（到期提醒的钱包行触点；正常时不打扰）。
func (b *Bot) sendWalletCardIfAbnormal(ctx context.Context, gate *paidGate) {
	if gate == nil {
		return
	}
	d, err := b.loadWalletCardData(ctx, gate)
	if err != nil {
		return
	}
	if d.UnpaidCount == 0 && d.BalanceCents >= paidWalletLowCents {
		return
	}
	_, _ = b.sendWalletCard(ctx, gate)
}
