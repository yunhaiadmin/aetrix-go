// features.go 对齐 tg_bot/features.py：账号卡、求片提交/列表、
// 快捷登录、求片榜、群规、治理日志、会员等级、举报。
package tgbot

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// boundUser 对齐 features._bound_user。
func (b *Bot) boundUser(ctx context.Context, tgUser map[string]any) *BotUser {
	id, _ := tgIDOf(tgUser)
	if id == 0 {
		return nil
	}
	return b.Resolve(ctx, id)
}

// ---- 白名单（codes.py 口径） ----

// WhitelistTitle 对齐 codes.WHITELIST_TITLE。
const WhitelistTitle = "创世元老"

// whitelistTraces 对齐 codes._whitelist_traces：回有核销痕迹的
// user_id 集合（CodeRedemption 为主＋used_by CSV 兜底）。
func (b *Bot) whitelistTraces(ctx context.Context) map[int64]bool {
	found := map[int64]bool{}
	rows, err := b.Pool.Query(ctx,
		`SELECT id, used_by FROM registration_codes WHERE code_type = 3`)
	if err != nil {
		return found
	}
	var codeIDs []int64
	usedBy := map[int64]string{}
	for rows.Next() {
		var id int64
		var ub *string
		if err := rows.Scan(&id, &ub); err == nil {
			codeIDs = append(codeIDs, id)
			if ub != nil {
				usedBy[id] = *ub
			}
		}
	}
	rows.Close()
	if len(codeIDs) == 0 {
		return found
	}
	rrows, err := b.Pool.Query(ctx,
		`SELECT user_id FROM code_redemptions
		  WHERE code_kind = 'reg' AND code_id = ANY($1)`, codeIDs)
	if err == nil {
		for rrows.Next() {
			var uid int64
			if err := rrows.Scan(&uid); err == nil {
				found[uid] = true
			}
		}
		rrows.Close()
	}
	for _, cid := range codeIDs {
		for _, part := range strings.Split(usedBy[cid], ",") {
			part = strings.TrimSpace(part)
			if part != "" && isAllDigits(part) {
				if n, err := strconv.ParseInt(part, 10, 64); err == nil {
					found[n] = true
				}
			}
		}
	}
	return found
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}

// IsWhitelistAccount 对齐 codes.is_whitelist_account：有痕迹且
// 订阅长期在位（active 且 end_date > now + 18250 天）。
func (b *Bot) IsWhitelistAccount(ctx context.Context, user *BotUser) bool {
	if user == nil {
		return false
	}
	if !b.whitelistTraces(ctx)[user.ID] {
		return false
	}
	threshold := wallNow().AddDate(0, 0, 18250)
	var exists bool
	err := b.Pool.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM user_subscriptions
		    WHERE user_id = $1 AND status = 'active' AND end_date > $2)`,
		user.ID, threshold).Scan(&exists)
	return err == nil && exists
}

// WhitelistSerialFor 对齐 codes.whitelist_serial_for（裸查）。
func (b *Bot) WhitelistSerialFor(ctx context.Context, userID int64) *int64 {
	var serial *int64
	err := b.Pool.QueryRow(ctx,
		`SELECT serial FROM whitelist_serials WHERE user_id = $1`,
		userID).Scan(&serial)
	if err != nil {
		return nil
	}
	return serial
}

// whitelistIdentity 对齐 features._whitelist_identity：判定异常
// 回落普通版式（Go 侧查询失败按非白名单处理，同效）。
func (b *Bot) whitelistIdentity(ctx context.Context, user *BotUser) (title string, serial *int64, ok bool) {
	if user == nil {
		return "", nil, false
	}
	if !b.IsWhitelistAccount(ctx, user) {
		return "", nil, false
	}
	// 编号口径：codes.whitelist_serial_for 优先；Python 的三处
	// 探查兜底（user 属性 / codes 同名函数 / whitelist_accounts
	// 名单行）在现行代码里都取不到值（WebUser 无该属性、codes
	// 无该函数、名单行无 serial 键），故只保留唯一口径。
	return WhitelistTitle, b.WhitelistSerialFor(ctx, user.ID), true
}

func whitelistRows(title string, serial *int64) []string {
	rows := []string{Row("👑", "专属称号", "<b>"+escHTML(title)+"</b>")}
	if serial != nil && *serial != 0 {
		rows = append(rows, Row("🔢", "创世编号", fmt.Sprintf("No.%d", *serial)))
	}
	return rows
}

// bindingsLine 对齐 features._bindings_line：仅 active 行、只认 Drive。
func (b *Bot) bindingsLine(ctx context.Context, userID int64) string {
	rows, err := b.Pool.Query(ctx,
		`SELECT provider FROM user_storage_bindings
		  WHERE user_id = $1 AND status = 'active'`, userID)
	providers := map[string]bool{}
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err == nil {
				providers[p] = true
			}
		}
	}
	var names []string
	if providers["drive"] {
		names = append(names, "Drive 已绑 ✓")
	}
	if len(names) == 0 {
		return "网盘：未绑定，绑定后才能点播"
	}
	return "网盘：" + strings.Join(names, "、")
}

// bar 对齐 features._bar：进度条（frac 钳 0–1、格数四舍五入）。
func bar(frac float64, width int) string {
	f := frac
	if f < 0 {
		f = 0
	}
	if f > 1 {
		f = 1
	}
	filled := int(f*float64(width) + 0.5)
	if filled > width {
		filled = width
	}
	if filled < 0 {
		filled = 0
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

// 等级表（features._DEFAULT_LEVEL_ROWS；member_xp 列已删，xp 恒 0）。
var defaultLevelRows = []struct {
	Level     int
	Name      string
	Threshold int
}{
	{1, "初幕", 0}, {2, "影迷", 100}, {3, "鉴赏家", 500},
	{4, "放映师", 1500}, {5, "造梦者", 5000}, {6, "传奇", 15000},
}

// LevelInfo 是 features._level_info 的快照形态。
type LevelInfo struct {
	Level         int
	Name          string
	XP            int
	CurThreshold  int
	NextLevel     *int
	NextName      *string
	NextThreshold *int
	XPToNext      *int
}

// LevelInfoOf 对齐 features._level_info（xp 恒 0：member_xp 列已删）。
func LevelInfoOf(user *BotUser) LevelInfo {
	xp := 0
	level := 1
	for _, t := range defaultLevelRows {
		if xp >= t.Threshold {
			level = t.Level
		}
	}
	var cur = defaultLevelRows[0]
	found := false
	for _, t := range defaultLevelRows {
		if t.Level == level {
			cur = t
			found = true
			break
		}
	}
	if !found {
		var below []struct {
			Level     int
			Name      string
			Threshold int
		}
		for _, t := range defaultLevelRows {
			if t.Threshold <= xp {
				below = append(below, t)
			}
		}
		if len(below) > 0 {
			cur = below[len(below)-1]
		} else {
			cur = defaultLevelRows[0]
		}
		level = cur.Level
	}
	info := LevelInfo{Level: cur.Level, Name: cur.Name, XP: xp, CurThreshold: cur.Threshold}
	for _, t := range defaultLevelRows {
		if t.Level > cur.Level {
			nl, nn, nt := t.Level, t.Name, t.Threshold
			xn := t.Threshold - xp
			info.NextLevel, info.NextName, info.NextThreshold, info.XPToNext = &nl, &nn, &nt, &xn
			break
		}
	}
	return info
}

// levelValue 对齐 features._level_value。
func levelValue(info LevelInfo) string {
	if info.NextLevel == nil {
		return fmt.Sprintf("Lv.%d %s · 经验 %d（已满级）",
			info.Level, escHTML(info.Name), info.XP)
	}
	span := *info.NextThreshold - info.CurThreshold
	frac := 1.0
	if span > 0 {
		frac = float64(info.XP-info.CurThreshold) / float64(span)
	}
	return fmt.Sprintf("Lv.%d %s · 经验 %d／%d %s（距 Lv.%d %s还差 %d 经验）",
		info.Level, escHTML(info.Name), info.XP, *info.NextThreshold,
		bar(frac, 10), *info.NextLevel, escHTML(*info.NextName), *info.XPToNext)
}

// subscriptionSummary 对齐 features._subscription_summary。
func (b *Bot) subscriptionSummary(ctx context.Context, user *BotUser) string {
	now := wallNow()
	rows, err := b.Pool.Query(ctx,
		`SELECT s.status, s.end_date, p.name
		   FROM user_subscriptions s
		   LEFT JOIN subscription_plans p ON p.id = s.plan_id
		  WHERE s.user_id = $1 ORDER BY s.end_date DESC`, user.ID)
	if err != nil {
		return "暂无"
	}
	defer rows.Close()
	for rows.Next() {
		// status 可空口径：指针中转扫，NULL 按空串落值（R7 硬化）。
		var statusPtr *string
		var endDate *time.Time
		var planName *string
		if err := rows.Scan(&statusPtr, &endDate, &planName); err != nil {
			continue
		}
		status := ""
		if statusPtr != nil {
			status = *statusPtr
		}
		if status == "active" && endDate != nil && endDate.After(now) {
			name := "会员"
			if planName != nil && *planName != "" {
				name = *planName
			}
			return fmt.Sprintf("%s：生效中，%s 到期",
				escHTML(name), endDate.Format("2006-01-02"))
		}
	}
	return "暂无"
}

// AccountCard 对齐 features.account_card（/me、/account、用户面板共用）。
func (b *Bot) AccountCard(ctx context.Context, user *BotUser, displayName string) string {
	greet := displayName
	if greet == "" {
		greet = user.Username
	}
	if greet == "" {
		greet = "朋友"
	}
	rows := []string{
		Row("🆔", "用户编号", user.ID),
		Row("👤", "账号名称", "<b>"+escHTML(user.Username)+"</b>"),
		Row("🔗", "网盘绑定", afterColon(b.bindingsLine(ctx, user.ID))),
		Row("📦", "订阅状态", b.subscriptionSummary(ctx, user)),
	}
	if title, serial, ok := b.whitelistIdentity(ctx, user); ok {
		wr := whitelistRows(title, serial)
		merged := make([]string, 0, len(rows)+len(wr))
		merged = append(merged, rows[:2]...)
		merged = append(merged, wr...)
		merged = append(merged, rows[2:]...)
		return Card(Title(fmt.Sprintf("欢迎回来，%s！", title), &greet), merged)
	}
	return Card(Title("欢迎进入用户面板！", &greet), rows)
}

func afterColon(text string) string {
	if i := strings.Index(text, "："); i >= 0 {
		return text[i+len("："):]
	}
	return text
}

// HandleAccount 对齐 features.handle_account。
func (b *Bot) HandleAccount(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	user := b.boundUser(ctx, tgUser)
	if user == nil {
		return textReply(Card(Title("账号中心", nil),
			[]string{Row("🔒", "账号状态", "需要先绑定网站账号")},
			"发送 /bind 查看绑定方法。"))
	}
	return textReply(b.AccountCard(ctx, user, ""))
}

func requestHelp() string {
	return Card(Title("求片", nil), []string{
		Row("🎬", "提交方式", "私聊发送 <code>/request 片名</code>"),
		Row("🗓️", "附加信息", "<code>/request 片名 | 2026 | 想看国语版</code>"),
		Row("📋", "查看进度", "发送 <code>/myrequests</code> 查看自己的求片"),
	})
}

// KeyNewRequest 对齐 features.KEY_NEW_REQUEST。
const KeyNewRequest = "tg_notify_new_request_enabled"

// NewRequestNotifyEnabled 对齐 features.new_request_notify_enabled：
// 缺行/空值/读失败都按开。
func (b *Bot) NewRequestNotifyEnabled(ctx context.Context) bool {
	var v *string
	err := b.Pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, KeyNewRequest).Scan(&v)
	if err != nil {
		b.log().Warn("新求片提醒开关读取失败", "error", err)
		return true
	}
	if v == nil {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(*v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// notifyStaffAboutRequest 对齐 features._notify_staff_about_request。
func (b *Bot) notifyStaffAboutRequest(ctx context.Context, requestID int64, user *BotUser, name string) {
	if !b.NewRequestNotifyEnabled(ctx) {
		return
	}
	rows, err := b.Pool.Query(ctx,
		`SELECT telegram_id FROM web_users
		  WHERE is_staff IS TRUE AND is_active IS TRUE
		    AND telegram_id IS NOT NULL`)
	if err != nil {
		return
	}
	defer rows.Close()
	var tgIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			tgIDs = append(tgIDs, id)
		}
	}
	text := Card(Title("新的求片请求", nil), []string{
		Row("👤", "用户", escHTML(user.Username)),
		Row("🎬", "片名", "<b>"+escHTML(name)+"</b>"),
		Row("🔢", "请求编号", fmt.Sprintf("<code>#%d</code>", requestID)),
	})
	for _, tgID := range tgIDs {
		if ok, _ := b.Sender.SendMessageFull(ctx, tgID, text, nil, nil, nil); !ok {
			b.log().Warn("TG 求片管理员通知失败", "request", requestID)
		}
	}
}

// HandleRequest 对齐 features.handle_request（经注入的 SeekCreate
// 走 media_seek 核心；插件面与总开关门在 CreateSeek 之前）。
func (b *Bot) HandleRequest(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	user := b.boundUser(ctx, tgUser)
	if user == nil {
		return textReply(Card(Title("求片", nil),
			[]string{Row("🔒", "账号状态", "需要先绑定网站账号")},
			"发送 /bind 查看绑定方法。"))
	}
	raw := strings.TrimSpace(args)
	if raw == "" {
		return textReply(requestHelp())
	}
	parts := splitNTrim(raw, "|", 3)
	name := ""
	if len(parts) > 0 {
		name = parts[0]
	}
	if name == "" {
		return textReply("请填写片名。\n\n" + requestHelp())
	}
	var year, note *string
	if len(parts) >= 2 && parts[1] != "" {
		year = &parts[1]
	}
	if len(parts) >= 3 && parts[2] != "" {
		note = &parts[2]
	}
	if len([]rune(name)) > 255 {
		return textReply("片名太长，请控制在 255 个字符以内。")
	}
	if b.PluginFaceEnabled != nil && !b.PluginFaceEnabled(ctx, SeekCenterPluginIDConst) {
		return textReply("⛔ 求片功能已停用。")
	}
	if b.SeekEnabled != nil && !b.SeekEnabled(ctx) {
		return textReply("⛔ 求片功能目前已关闭。")
	}
	if b.SeekCreate == nil {
		b.log().Error("TG 求片提交失败：SeekCreate 未注入", "user", user.ID)
		return textReply("求片提交失败，请稍后再试。")
	}
	requestID, err := b.SeekCreate(ctx, user, name, year, note)
	if err != nil {
		if se, ok := err.(*SeekError); ok {
			return textReply(escHTML(se.Detail))
		}
		b.log().Error("TG 求片提交失败", "user", user.ID, "error", err)
		return textReply("求片提交失败，请稍后再试。")
	}
	b.notifyStaffAboutRequest(ctx, requestID, user, name)
	return textReply(Card(Title("求片已提交", nil), []string{
		Row("🎬", "影片名称", fmt.Sprintf("《%s》", escHTML(name))),
		Row("🔢", "请求编号", fmt.Sprintf("<code>#%d</code>", requestID)),
		Row("🔔", "后续状态", "会在网站和 Telegram 通知中更新"),
	}))
}

// SeekCenterPluginIDConst 对齐 plugins.registry.SEEK_CENTER_PLUGIN_ID。
const SeekCenterPluginIDConst = "aetrix.seek-center"

// splitNTrim 对齐 Python str.split(sep, maxsplit) 后逐个 strip：
// 注意 Python "a|b|c|d".split("|", 2) 得 3 段（尾段含剩余竖线）。
func splitNTrim(s, sep string, maxParts int) []string {
	parts := strings.SplitN(s, sep, maxParts)
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// HandleMyRequests 对齐 features.handle_my_requests。
func (b *Bot) HandleMyRequests(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	user := b.boundUser(ctx, tgUser)
	if user == nil {
		return textReply(Card(Title("我的求片", nil),
			[]string{Row("🔒", "账号状态", "需要先绑定网站账号")},
			"发送 /bind 查看方法。"))
	}
	rows, err := b.Pool.Query(ctx,
		`SELECT id, movie_name, status, admin_note, created_at
		   FROM movie_requests
		  WHERE user_id = $1 AND status != 'withdrawn'
		  ORDER BY created_at DESC LIMIT 10`, user.ID)
	if err != nil {
		return textReply(Card(Title("我的求片", nil),
			[]string{Row("🎬", "求片记录", "还没有求片记录")},
			"发送 /request 片名 提交第一条求片。"))
	}
	defer rows.Close()
	labels := map[string]string{
		"pending": "排队中", "approved": "处理中", "completed": "已入库",
		"rejected": "未通过", "cancelled": "已取消",
	}
	var cardRows []string
	for rows.Next() {
		var id int64
		var movieName string
		// status 可空口径：指针中转扫，NULL 按空串落值（R7 硬化）。
		var statusPtr *string
		var adminNote *string
		var createdAt *time.Time
		if err := rows.Scan(&id, &movieName, &statusPtr, &adminNote, &createdAt); err != nil {
			continue
		}
		status := ""
		if statusPtr != nil {
			status = *statusPtr
		}
		label, ok := labels[status]
		if !ok {
			label = status
			if label == "" {
				label = "未知"
			}
		}
		date := ""
		if createdAt != nil {
			date = createdAt.Format("01-02")
		}
		cardRows = append(cardRows, Row("🎬",
			fmt.Sprintf("#%d %s", id, escHTML(movieName)),
			fmt.Sprintf("%s <i>%s</i>", label, date)))
		if adminNote != nil && *adminNote != "" {
			noteRunes := []rune(escHTML(*adminNote))
			if len(noteRunes) > 120 {
				noteRunes = noteRunes[:120]
			}
			cardRows = append(cardRows, Row("📝", "处理备注", "备注："+string(noteRunes)))
		}
	}
	if len(cardRows) == 0 {
		return textReply(Card(Title("我的求片", nil),
			[]string{Row("🎬", "求片记录", "还没有求片记录")},
			"发送 /request 片名 提交第一条求片。"))
	}
	return textReply(Card(Title("我的求片", nil), cardRows))
}

// HandleLogin 对齐 features.handle_login（回 (text, markup) 元组）。
func (b *Bot) HandleLogin(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	user := b.boundUser(ctx, tgUser)
	if user == nil {
		return textReply(Card(Title("快捷登录", nil),
			[]string{Row("🔒", "账号状态", "需要先绑定网站账号")},
			"发送 /bind 查看方法。"))
	}
	url := b.BuildLoginURL(ctx, user)
	if url == "" {
		return textReply("暂时无法生成登录链接，请联系管理员检查站点地址配置。")
	}
	text := Card(Title("快捷登录", nil), []string{
		Row("⏱️", "有效时间", "链接 10 分钟内有效，只能使用一次。请不要转发给别人。"),
	})
	return pairReply(text, markup([]map[string]any{urlBtn("打开控制面板", url)}))
}

// HandleRequestBoard 对齐 features.handle_request_board（加权附议序）。
func (b *Bot) HandleRequestBoard(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	if b.PluginFaceEnabled != nil && !b.PluginFaceEnabled(ctx, SeekCenterPluginIDConst) {
		return textReply(Card(Title("求片榜", nil),
			[]string{Row("🔥", "当前榜单", "求片功能已停用")}))
	}
	rows, err := b.Pool.Query(ctx,
		`SELECT id, movie_name, season, vote_count FROM movie_requests
		  WHERE status = 'pending'
		  ORDER BY (
		    SELECT coalesce(sum(coalesce(v.weight_snapshot, 1)), 0)
		      FROM movie_request_votes v WHERE v.request_id = movie_requests.id
		  ) DESC, created_at DESC LIMIT 10`)
	if err != nil {
		return textReply(Card(Title("求片榜", nil),
			[]string{Row("🔥", "当前榜单", "没有排队中的求片")}))
	}
	defer rows.Close()
	var cardRows []string
	idx := 0
	for rows.Next() {
		var id int64
		var movieName string
		var season *string
		var voteCount *int64
		if err := rows.Scan(&id, &movieName, &season, &voteCount); err != nil {
			continue
		}
		idx++
		seasonText := ""
		if season != nil && *season != "" && *season != "all" {
			seasonText = fmt.Sprintf("（%s）", escHTML(*season))
		}
		var votes int64
		if voteCount != nil {
			votes = *voteCount
		}
		cardRows = append(cardRows, Row("🔥",
			fmt.Sprintf("第 %d 名", idx),
			fmt.Sprintf("%s%s · %d 人想看", escHTML(movieName), seasonText, votes)))
	}
	if len(cardRows) == 0 {
		return textReply(Card(Title("求片榜", nil),
			[]string{Row("🔥", "当前榜单", "没有排队中的求片")}))
	}
	cardRows = append([]string{Row("🔥", "排序方式", "按加权热度排序")}, cardRows...)
	return textReply(Card(Title("求片榜", nil), cardRows))
}

// HandleRules 对齐 features.handle_rules。
func (b *Bot) HandleRules(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	configured := b.GetCfg(ctx, "tg_group_rules", "")
	rules := strings.TrimSpace(configured)
	if rules == "" {
		rules = "1. 请勿刷屏、广告或发布与影视服务无关的链接。\n" +
			"2. 兑换码、账号和续费等隐私操作请私聊机器人。\n" +
			"3. 求片请使用 /request，重复求片会被合并。\n" +
			"4. 请遵守群公告和管理员安排。"
	}
	return textReply(Card(Title("群规与使用说明", nil), nil,
		strings.Split(escHTML(rules), "\n")...))
}

var govlogActionText = map[string]string{
	"freeze": "停权", "release": "解封", "downgrade": "降级",
}

// HandleGovlog 对齐 features.handle_govlog（仅 Lv.6；等级恒 Lv.1
// 口径下现行恒拒——member_level 列已删，getattr 默认 1）。
func (b *Bot) HandleGovlog(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	user := b.boundUser(ctx, tgUser)
	if user == nil {
		return textReply("请先绑定账号后再查看治理审计日志。")
	}
	if LevelInfoOf(user).Level < 6 {
		return textReply("治理审计日志仅 Lv.6 传奇可见。")
	}
	entries := b.ListAuditLogs(ctx, 10)
	if len(entries) == 0 {
		return textReply(Card(Title("治理审计日志", nil),
			[]string{Row("📋", "最近记录", "暂无记录")}))
	}
	userIDs := map[int64]bool{}
	for _, e := range entries {
		if e.ActorUserID != nil {
			userIDs[*e.ActorUserID] = true
		}
		if e.TargetUserID != nil {
			userIDs[*e.TargetUserID] = true
		}
	}
	names := map[int64]string{}
	if len(userIDs) > 0 {
		ids := make([]int64, 0, len(userIDs))
		for id := range userIDs {
			ids = append(ids, id)
		}
		rows, err := b.Pool.Query(ctx,
			`SELECT id, username FROM web_users WHERE id = ANY($1)`, ids)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var id int64
				var name string
				if err := rows.Scan(&id, &name); err == nil {
					names[id] = name
				}
			}
		}
	}
	var lines []string
	for _, e := range entries {
		actionText, ok := govlogActionText[e.Action]
		if !ok {
			actionText = e.Action
		}
		actor := "系统"
		if e.ActorUserID != nil {
			if n, ok := names[*e.ActorUserID]; ok {
				actor = n
			} else {
				actor = "系统"
				// Python: names.get(actor_id, "系统")——查不到回「系统」。
			}
		}
		var target string
		if e.TargetUserID != nil {
			if n, ok := names[*e.TargetUserID]; ok {
				target = n
			} else {
				target = fmt.Sprintf("用户%d", *e.TargetUserID)
			}
		} else if e.TargetRef != nil && *e.TargetRef != "" {
			target = *e.TargetRef
		} else {
			target = "—"
		}
		created := ""
		if e.CreatedAt != nil {
			created = e.CreatedAt.Format("01-02 15:04")
		}
		label := created
		if label == "" {
			label = "记录"
		}
		lines = append(lines, Row("📋", label,
			fmt.Sprintf("%s %s %s", escHTML(actor), actionText, escHTML(target))))
	}
	return textReply(Card(Title("治理审计日志（最近 10 条）", nil), lines))
}

// HandleLevel 对齐 features.handle_level。
func (b *Bot) HandleLevel(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	user := b.boundUser(ctx, tgUser)
	if user == nil {
		return textReply(Card(Title("会员等级", nil),
			[]string{Row("🔒", "账号状态", "会员等级需要先绑定网站账号")},
			"发送 /bind 查看绑定方法。"))
	}
	info := LevelInfoOf(user)
	level := info.Level
	var progress string
	if info.NextLevel == nil {
		progress = fmt.Sprintf("经验 %d（已满级）", info.XP)
	} else {
		span := *info.NextThreshold - info.CurThreshold
		frac := 1.0
		if span > 0 {
			frac = float64(info.XP-info.CurThreshold) / float64(span)
		}
		progress = fmt.Sprintf("经验 %d／%d %s（距 Lv.%d %s还差 %d 经验）",
			info.XP, *info.NextThreshold, bar(frac, 10),
			*info.NextLevel, escHTML(*info.NextName), *info.XPToNext)
	}
	rows := []string{
		Row("👤", "账号名称", fmt.Sprintf("%s · ⭐ Lv.%d %s",
			escHTML(user.Username), level, escHTML(info.Name))),
		Row("⭐", "经验进度", progress),
	}
	if b.IsGovernanceFrozen(ctx, user.ID) {
		rows = append(rows, Row("⚠️", "治理状态",
			"治理特权已被冻结（附议仍按 1 票计，举报／复核暂停）"))
	}
	rw := ReviewWeight(level)
	rwText := "无（Lv.3 起获得）"
	if rw != 0 {
		rwText = strconv.Itoa(rw)
	}
	govlogRow := "治理审计日志：仅 Lv.6 可见（/govlog）"
	if level >= 6 {
		govlogRow = "治理审计日志：Lv.6 可用 /govlog 只读查看"
	}
	rows = append(rows,
		Row("⚖️", "附议权重", "附议权重：每人 1 票"),
		Row("🚩", "举报复核", fmt.Sprintf(
			"举报复核：Lv.3 权重 1、Lv.4 权重 2、Lv.5 权重 2、Lv.6 权重 3（我的权重：%s）", rwText)),
		Row("📋", "治理审计", govlogRow),
	)
	return textReply(Card(Title("会员等级！", &user.Username), rows))
}

var reportReasonAliases = map[string]string{
	"spam": "spam", "刷屏": "spam", "广告": "spam",
	"duplicate": "duplicate", "重复": "duplicate",
	"violation": "violation", "违规": "violation",
}

var reportReasonNames = map[string]string{
	"spam": "刷屏／广告", "duplicate": "重复求片", "violation": "违规内容",
}

func reportHelp() string {
	return Card(Title("举报求片", nil), []string{
		Row("🚩", "提交方式", "私聊发送 <code>/report 求片编号 原因 [补充说明]</code>"),
		Row("🔢", "求片编号", "来自 /myrequests（如 #123）"),
		Row("📝", "举报原因", "刷屏、重复、违规"),
		Row("💡", "举报示例", "<code>/report 123 刷屏 这条求了好几次了</code>"),
	})
}

// HandleReport 对齐 features.handle_report。
func (b *Bot) HandleReport(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
	user := b.boundUser(ctx, tgUser)
	if user == nil {
		return textReply(Card(Title("举报", nil),
			[]string{Row("🔒", "账号状态", "举报需要先绑定网站账号")},
			"发送 /bind 查看绑定方法。"))
	}
	parts := strings.Fields(args)
	if len(parts) < 2 {
		// Python split(None, 2) 与 Fields 在前两段上同效；第三段
		// （补充说明）须保留内部空格，单独再切一次。
		return textReply(reportHelp())
	}
	parts = splitMaxN(args, 3)
	targetRaw := strings.TrimLeft(parts[0], "#")
	targetID, err := strconv.ParseInt(targetRaw, 10, 64)
	if err != nil {
		// Python int("12a") 抛 ValueError；注意 int("+12")/int(" 12")
		// 在 Python 合法，ParseInt 对 "+12" 同样合法。
		return textReply("求片编号须为数字（如 123）。\n\n" + reportHelp())
	}
	reason, ok := reportReasonAliases[parts[1]]
	if !ok {
		return textReply("举报原因只能是：刷屏、重复、违规。\n\n" + reportHelp())
	}
	var detail *string
	if len(parts) > 2 {
		d := strings.TrimSpace(parts[2])
		detail = &d
	}
	reportID, govErr := b.CreateReport(ctx, user, targetID, reason, detail)
	if govErr != nil {
		return textReply("⛔ " + escHTML(govErr.Detail))
	}
	title := fmt.Sprintf("求片 #%d", targetID)
	var movieName string
	err = b.Pool.QueryRow(ctx,
		`SELECT movie_name FROM movie_requests WHERE id = $1`, targetID).Scan(&movieName)
	if err == nil {
		title = fmt.Sprintf("《%s》", escHTML(movieName))
	}
	return textReply(Card(Title("举报已提交", nil), []string{
		Row("🎬", "求片标题", title),
		Row("🔢", "举报编号", fmt.Sprintf("<code>#%d</code>", reportID)),
		Row("📝", "举报原因", reportReasonNames[reason]),
		Row("⚖️", "处理进度", "进入复核流程，结果会在复核后更新"),
	}))
}

// splitMaxN 对齐 Python str.split(None, maxsplit=n-1)：按空白切、
// 最多 n 段，尾段保留内部空白（但首尾空白按 split 语义去掉）。
func splitMaxN(s string, n int) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var out []string
	rest := s
	for len(out) < n-1 {
		idx := strings.IndexAny(rest, " \t\n\r\v\f")
		if idx < 0 {
			break
		}
		out = append(out, rest[:idx])
		rest = strings.TrimLeft(rest[idx:], " \t\n\r\v\f")
		if rest == "" {
			break
		}
	}
	if rest != "" {
		out = append(out, rest)
	}
	return out
}
