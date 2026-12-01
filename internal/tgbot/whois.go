// whois.go 对齐 tg_bot/whois.py：管理员审计反查（全卡，只读）
// 与群内精简卡（find_lite_user / render_whois_lite）。
package tgbot

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	whoisRecentLimit = 5
	whoisMaxUsers    = 10
	whoisUAShort     = 42
)

var hitLabels = map[string]string{
	"ip_login": "登录 IP", "ip_play": "播放 IP", "tg": "TG 号",
	"name": "用户名", "device": "设备/客户端", "ua": "登录设备",
}

func whoisFmtTime(t *time.Time) string {
	if t == nil {
		return "—"
	}
	return t.Format("2006-01-02 15:04")
}

// pyIsDigit 对齐 Python str.isdigit（Unicode 数字）。
func pyIsDigit(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// pyParseDigits 把 Unicode 数字串转 int64（Python int() 同效）。
func pyParseDigits(s string) (int64, bool) {
	var n int64
	for _, r := range s {
		d, ok := ndDigitValue(r)
		if !ok {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

// ndDigitValue 回 Unicode Nd 类数字的数值（各文字系统的数字都是
// 连续 10 个码点一块）。
func ndDigitValue(r rune) (int64, bool) {
	if r >= '0' && r <= '9' {
		return int64(r - '0'), true
	}
	if !unicode.IsDigit(r) {
		return 0, false
	}
	for _, rt := range unicode.Nd.R16 {
		lo, hi, stride := rune(rt.Lo), rune(rt.Hi), rune(rt.Stride)
		if r >= lo && r <= hi && stride == 1 {
			return int64((r - lo) % 10), true
		}
	}
	for _, rt := range unicode.Nd.R32 {
		lo, hi, stride := rune(rt.Lo), rune(rt.Hi), rune(rt.Stride)
		if r >= lo && r <= hi && stride == 1 {
			return int64((r - lo) % 10), true
		}
	}
	return 0, false
}

// classifyWhois 对齐 whois._classify。
func classifyWhois(keyword string) string {
	if pyIsDigit(keyword) {
		return "tg"
	}
	if ip := net.ParseIP(keyword); ip != nil {
		return "ip"
	}
	return "text"
}

type whoisMatch struct {
	User *BotUser
	Hits map[string]bool
}

// FindUsers 对齐 whois.find_users（按 user id 升序）。
func (b *Bot) FindUsers(ctx context.Context, keyword string) []whoisMatch {
	kind := classifyWhois(keyword)
	found := map[int64]*whoisMatch{}
	collect := func(u *BotUser, hit string) {
		if u == nil {
			return
		}
		m, ok := found[u.ID]
		if !ok {
			m = &whoisMatch{User: u, Hits: map[string]bool{}}
			found[u.ID] = m
		}
		m.Hits[hit] = true
	}
	usersByIDs := func(ids map[int64]bool) []*BotUser {
		if len(ids) == 0 {
			return nil
		}
		list := make([]int64, 0, len(ids))
		for id := range ids {
			list = append(list, id)
		}
		rows, err := b.Pool.Query(ctx,
			`SELECT `+webUserCols+` FROM web_users WHERE id = ANY($1)`, list)
		if err != nil {
			return nil
		}
		defer rows.Close()
		var out []*BotUser
		for rows.Next() {
			if u, err := scanBotUser(rows); err == nil {
				out = append(out, u)
			}
		}
		return out
	}
	distinctIDs := func(query string, arg any) map[int64]bool {
		rows, err := b.Pool.Query(ctx, query, arg)
		if err != nil {
			return map[int64]bool{}
		}
		defer rows.Close()
		out := map[int64]bool{}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err == nil {
				out[id] = true
			}
		}
		return out
	}
	switch kind {
	case "tg":
		if n, ok := pyParseDigits(keyword); ok {
			var u *BotUser
			row := b.Pool.QueryRow(ctx,
				`SELECT `+webUserCols+` FROM web_users WHERE telegram_id = $1`, n)
			if scanned, err := scanBotUser(row); err == nil {
				u = scanned
			}
			collect(u, "tg")
		}
	case "ip":
		loginUIDs := distinctIDs(
			`SELECT DISTINCT user_id FROM login_logs
			  WHERE ip = $1 AND user_id IS NOT NULL`, keyword)
		// user_id 为空的失败登录行按 username 归户。
		nrows, err := b.Pool.Query(ctx,
			`SELECT DISTINCT username FROM login_logs
			  WHERE ip = $1 AND user_id IS NULL AND username IS NOT NULL`, keyword)
		if err == nil {
			var names []string
			for nrows.Next() {
				var nm string
				if err := nrows.Scan(&nm); err == nil {
					names = append(names, nm)
				}
			}
			nrows.Close()
			if len(names) > 0 {
				orows, err := b.Pool.Query(ctx,
					`SELECT `+webUserCols+` FROM web_users WHERE username = ANY($1)`,
					names)
				if err == nil {
					defer orows.Close()
					for orows.Next() {
						if u, err := scanBotUser(orows); err == nil {
							loginUIDs[u.ID] = true
						}
					}
				}
			}
		}
		for _, u := range usersByIDs(loginUIDs) {
			collect(u, "ip_login")
		}
		playUIDs := distinctIDs(
			`SELECT DISTINCT user_id FROM emby_playback_sessions
			  WHERE remote_addr = $1 AND user_id IS NOT NULL`, keyword)
		for _, u := range usersByIDs(playUIDs) {
			collect(u, "ip_play")
		}
	default:
		like := "%" + keyword + "%"
		rows, err := b.Pool.Query(ctx,
			`SELECT `+webUserCols+` FROM web_users WHERE username ILIKE $1`, like)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				if u, err := scanBotUser(rows); err == nil {
					collect(u, "name")
				}
			}
		}
		deviceUIDs := b.distinctDeviceUIDs(ctx, keyword, like)
		for _, u := range usersByIDs(deviceUIDs) {
			collect(u, "device")
		}
		uaUIDs := distinctIDs(
			`SELECT DISTINCT user_id FROM login_logs
			  WHERE user_agent ILIKE $1 AND user_id IS NOT NULL`, like)
		for _, u := range usersByIDs(uaUIDs) {
			collect(u, "ua")
		}
	}
	ids := make([]int64, 0, len(found))
	for id := range found {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]whoisMatch, 0, len(ids))
	for _, id := range ids {
		out = append(out, *found[id])
	}
	return out
}

func (b *Bot) distinctDeviceUIDs(ctx context.Context, keyword, like string) map[int64]bool {
	rows, err := b.Pool.Query(ctx,
		`SELECT DISTINCT user_id FROM emby_playback_sessions
		  WHERE user_id IS NOT NULL
		    AND (device_id = $1 OR device_name ILIKE $2 OR client_name ILIKE $2)`,
		keyword, like)
	if err != nil {
		return map[int64]bool{}
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			out[id] = true
		}
	}
	return out
}

func (b *Bot) loginLines(ctx context.Context, userID int64) []string {
	rows, err := b.Pool.Query(ctx,
		`SELECT ip, user_agent, success, reason, created_at FROM login_logs
		  WHERE user_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2`,
		userID, whoisRecentLimit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var ip, ua, reason *string
		var success *bool
		var created *time.Time
		if err := rows.Scan(&ip, &ua, &success, &reason, &created); err != nil {
			continue
		}
		uaText := ""
		if ua != nil {
			uaText = strings.TrimSpace(*ua)
		}
		if r := []rune(uaText); len(r) > whoisUAShort {
			uaText = string(r[:whoisUAShort]) + "…"
		}
		ipText := "—"
		if ip != nil {
			ipText = *ip
		}
		line := fmt.Sprintf("%s · %s", whoisFmtTime(created), escHTML(ipText))
		if uaText != "" {
			line += " · " + escHTML(uaText)
		}
		if success == nil || !*success {
			r := "未知"
			if reason != nil {
				r = *reason
			}
			line += fmt.Sprintf(" · 失败（%s）", escHTML(r))
		}
		lines = append(lines, line)
	}
	return lines
}

func (b *Bot) playLines(ctx context.Context, userID int64) []string {
	rows, err := b.Pool.Query(ctx,
		`SELECT item_id, client_name, device_name, start_time
		   FROM emby_playback_sessions
		  WHERE user_id = $1 ORDER BY start_time DESC, id DESC LIMIT $2`,
		userID, whoisRecentLimit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	type playRow struct {
		itemID     *int64
		clientName *string
		deviceName *string
		startTime  *time.Time
	}
	var plays []playRow
	var itemIDs []int64
	for rows.Next() {
		var pr playRow
		if err := rows.Scan(&pr.itemID, &pr.clientName, &pr.deviceName,
			&pr.startTime); err != nil {
			continue
		}
		plays = append(plays, pr)
		if pr.itemID != nil {
			itemIDs = append(itemIDs, *pr.itemID)
		}
	}
	if len(plays) == 0 {
		return nil
	}
	names := map[int64]*string{}
	if len(itemIDs) > 0 {
		irows, err := b.Pool.Query(ctx,
			`SELECT id, name FROM emby_items WHERE id = ANY($1)`, itemIDs)
		if err == nil {
			defer irows.Close()
			for irows.Next() {
				var id int64
				var nm *string
				if err := irows.Scan(&id, &nm); err == nil {
					names[id] = nm
				}
			}
		}
	}
	var lines []string
	for _, pr := range plays {
		name := "未知条目"
		if pr.itemID != nil {
			if nm, ok := names[*pr.itemID]; ok && nm != nil && *nm != "" {
				name = *nm
			}
		}
		client := ""
		if pr.clientName != nil && *pr.clientName != "" {
			client = *pr.clientName
		} else if pr.deviceName != nil {
			client = *pr.deviceName
		}
		client = strings.TrimSpace(client)
		line := fmt.Sprintf("%s · %s", whoisFmtTime(pr.startTime), escHTML(name))
		if client != "" {
			line += " · " + escHTML(client)
		}
		lines = append(lines, line)
	}
	return lines
}

func (b *Bot) whoisBindingLine(ctx context.Context, userID int64) string {
	rows := b.allBindings(ctx, userID)
	if len(rows) == 0 {
		return "未绑定网盘"
	}
	var parts []string
	for _, r := range rows {
		provider, ok := providerText[r.Provider]
		if !ok {
			provider = escHTML(r.Provider)
		}
		status, ok := bindingStatusText[r.Status]
		if !ok {
			status = escHTML(r.Status)
		}
		label := "None"
		if r.AccountLabel != nil {
			label = *r.AccountLabel
		}
		parts = append(parts, fmt.Sprintf("%s「%s」%s",
			provider, escHTML(label), status))
	}
	return strings.Join(parts, "；")
}

func (b *Bot) userWhoisRows(ctx context.Context, user *BotUser, hits map[string]bool) []string {
	badges := ""
	if user.IsStaff {
		badges += "｜管理员"
	}
	if !user.IsActive {
		badges += "｜已停用"
	}
	var hitNames []string
	for h := range hits {
		hitNames = append(hitNames, h)
	}
	sort.Strings(hitNames)
	var hitLabelsOut []string
	for _, h := range hitNames {
		hitLabelsOut = append(hitLabelsOut, hitLabels[h])
	}
	logins := b.loginLines(ctx, user.ID)
	plays := b.playLines(ctx, user.ID)
	loginText := "暂无记录"
	if len(logins) > 0 {
		loginText = strings.Join(logins, "\n")
	}
	playText := "暂无记录"
	if len(plays) > 0 {
		playText = strings.Join(plays, "\n")
	}
	tgText := "未绑定"
	if user.TelegramID != nil {
		tgText = strconv.FormatInt(*user.TelegramID, 10)
	}
	return []string{
		Row("👤", "账号", fmt.Sprintf("<b>%s</b>（#%d）%s",
			escHTML(user.Username), user.ID, badges)),
		Row("🎯", "命中", strings.Join(hitLabelsOut, "、")),
		Row("✈️", "TG 绑定", tgText),
		Row("🕐", "最近登录", loginText),
		Row("▶️", "最近播放", playText),
		Row("🔗", "网盘绑定", b.whoisBindingLine(ctx, user.ID)),
	}
}

// RenderWhois 对齐 whois.render_whois。
func (b *Bot) RenderWhois(ctx context.Context, keyword string) string {
	keyword = strings.TrimSpace(keyword)
	matches := b.FindUsers(ctx, keyword)
	if len(matches) == 0 {
		return Card(Title("账号反查", nil), []string{
			Row("🔍", "关键词", escHTML(keyword)),
			Row("📭", "结果", "没查到匹配的账号"),
		})
	}
	rows := []string{
		Row("🔍", "关键词", escHTML(keyword)),
		Row("👥", "命中账号", fmt.Sprintf("%d 个", len(matches))),
	}
	shown := matches
	if len(shown) > whoisMaxUsers {
		shown = shown[:whoisMaxUsers]
	}
	for _, m := range shown {
		rows = append(rows, b.userWhoisRows(ctx, m.User, m.Hits)...)
	}
	if len(matches) > whoisMaxUsers {
		rows = append(rows, Row("⚠️", "已截断",
			fmt.Sprintf("命中过多，只显示前 %d 个，其余 %d 个未列",
				whoisMaxUsers, len(matches)-whoisMaxUsers)))
	}
	text := Card(Title("账号反查", nil), rows)
	if r := []rune(text); len(r) > 3900 {
		text = string(r[:3900]) + "\n…（结果过长已截断）"
	}
	return text
}

// ---- 群内精简卡 ----

// FindLiteUser 对齐 whois.find_lite_user。
func (b *Bot) FindLiteUser(ctx context.Context, keyword string) *BotUser {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil
	}
	if pyIsDigit(keyword) {
		n, ok := pyParseDigits(keyword)
		if !ok {
			return nil
		}
		u, err := scanBotUser(b.Pool.QueryRow(ctx,
			`SELECT `+webUserCols+` FROM web_users WHERE telegram_id = $1`, n))
		if err != nil {
			return nil
		}
		return u
	}
	u, err := scanBotUser(b.Pool.QueryRow(ctx,
		`SELECT `+webUserCols+` FROM web_users WHERE username = $1`, keyword))
	if err == nil {
		return u
	}
	u, err = scanBotUser(b.Pool.QueryRow(ctx,
		`SELECT `+webUserCols+` FROM web_users
		  WHERE username ILIKE $1 ORDER BY id LIMIT 1`, "%"+keyword+"%"))
	if err != nil {
		return nil
	}
	return u
}

var liteProviderShort = map[string]string{
	"drive": "谷歌盘", "pan115": "115 网盘", "quark": "夸克盘",
}

// bindingLiteLine 对齐 whois._binding_lite_line。
func (b *Bot) bindingLiteLine(ctx context.Context, userID int64) string {
	rows := b.allBindings(ctx, userID)
	if len(rows) == 0 {
		return "💾 未绑定"
	}
	groups := map[string][]string{}
	var order []string
	for idx, r := range rows {
		if _, ok := groups[r.Provider]; !ok {
			order = append(order, r.Provider)
		}
		label := ""
		if r.AccountLabel != nil {
			label = strings.TrimSpace(*r.AccountLabel)
		}
		if label == "" {
			label = fmt.Sprintf("盘%d", idx+1)
		}
		var status string
		if _, known := bindingStatusText[r.Status]; known && r.Status != "active" {
			status = "✕" + bindingStatusText[r.Status]
		} else if r.Status == "active" {
			status = "✓"
		} else {
			status = escHTML(r.Status)
		}
		groups[r.Provider] = append(groups[r.Provider],
			fmt.Sprintf("%s %s", escHTML(label), status))
	}
	var parts []string
	for _, provider := range order {
		name, ok := liteProviderShort[provider]
		if !ok {
			if full, ok2 := providerText[provider]; ok2 {
				name = full
			} else {
				name = escHTML(provider)
			}
		}
		items := groups[provider]
		parts = append(parts, fmt.Sprintf("%s ×%d：%s",
			name, len(items), strings.Join(items, " · ")))
	}
	return "💾 " + strings.Join(parts, "；")
}

// subscriptionLiteLine 对齐 whois._subscription_lite_line。
func (b *Bot) subscriptionLiteLine(ctx context.Context, userID int64) string {
	var status *string
	var endDate *time.Time
	err := b.Pool.QueryRow(ctx,
		`SELECT status, end_date FROM user_subscriptions
		  WHERE user_id = $1 ORDER BY end_date DESC LIMIT 1`,
		userID).Scan(&status, &endDate)
	if err != nil {
		return "暂无订阅"
	}
	end := "未知"
	if endDate != nil {
		end = endDate.Format("2006-01-02")
	}
	active := status != nil && *status == "active" &&
		endDate != nil && endDate.After(wallNow())
	state := "已结束"
	if active {
		state = "生效中"
	}
	return fmt.Sprintf("%s（至 %s）", state, end)
}

// RenderWhoisLite 对齐 whois.render_whois_lite。
func (b *Bot) RenderWhoisLite(ctx context.Context, user *BotUser, tgDisplayName *string) string {
	info := LevelInfoOf(user)
	status := "正常"
	if !user.IsActive {
		status = "已停用"
	}
	display := "—"
	if tgDisplayName != nil {
		display = escHTML(*tgDisplayName)
	}
	rows := []string{
		Row("👤", "账号", fmt.Sprintf("<b>%s</b>（#%d）",
			escHTML(user.Username), user.ID)),
		Row("✈️", "TG 显示名", display),
		Row("⭐", "等级", fmt.Sprintf("Lv.%d %s", info.Level, escHTML(info.Name))),
		Row("📦", "订阅", b.subscriptionLiteLine(ctx, user.ID)),
		Row("🔗", "网盘绑定", b.bindingLiteLine(ctx, user.ID)),
		Row("🚦", "账号状态", status),
	}
	return Card(Title("账号速览", nil), rows)
}
