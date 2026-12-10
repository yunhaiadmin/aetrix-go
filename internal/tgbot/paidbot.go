// paidbot.go 是公费服专属 bot P1 Slice A：门禁与命令骨架。
//
// 设计稿 ~/workspace/goals/aetrix-go/hidden_files/
// paid-service-bot-design-20261209.md §2.1/§4.1/§4.3/§5.1/§6.1/
// §7.1/§7.2/§7.6/§7.7/§9/§10.4/§10.5/§12.1 步骤①。
// 2026-12-09 用户亲令：旧 19 条命令全部删除，新集 7 条
// （start/help/bind/vip/traffic/ticket/settings）。
//
// 本片只出文字版状态卡。Slice B 在 sendVipCard 内接渲染器
// （见该函数的接图口子注释），不改 handler 签名。
package tgbot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// ---- 配置键（system_configs，全部有缺省） ----

const (
	paidBotEnabledKey     = "paid_bot_enabled"
	paidBotCardEnabledKey = "paid_bot_card_enabled"
	paidBotCardRateKey    = "paid_bot_card_rate_per_min"
	// Slice B 补种（§10.5；Slice A 未种）：卡缓存硬 TTL 与流量
	// 「将尽」阈值，全部有缺省（见 bizcfg seed）。
	paidBotCardCacheTTLKey = "paid_bot_card_cache_ttl_seconds"
	paidBotTrafficWarnKey  = "paid_bot_traffic_warn_pct"
)

const (
	paidBotFrozenText      = "账号已被停用，请联系客服"
	paidBotMaintenanceText = "服务台维护中，请稍后再试"
	paidBotTooFrequentText = "查得太频繁了，稍后再试"
)

var errPaidBotPrivateOnly = errors.New("paid bot: private chat required")

// paidBotPrivateOnlyText 是群里发个人命令的统一回文（无任何数据）。
func paidBotPrivateOnlyText() string {
	return Card(Title("私聊使用", nil),
		[]string{Row("🔒", "使用方式", "请私聊我使用")})
}

// paidReadCfg 是 Cfg/Pool 为空时回缺省的配置读（纯函数测试与
// Sender 未注入的旧调用方不 panic）。
func (b *Bot) paidReadCfg(ctx context.Context, key, def string) string {
	if b == nil || b.Cfg == nil || b.Pool == nil {
		return def
	}
	return b.ReadCfg(ctx, key, def)
}

func paidCfgIsTrue(v, def string) bool {
	s := strings.ToLower(strings.TrimSpace(v))
	switch s {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return strings.ToLower(strings.TrimSpace(def)) == "true"
	}
}

// paidBotEnabled 是总开关（缺省 true；关了新命令组回维护中，
// 旧功能——绑定入口 /start /help——不受影响）。
func (b *Bot) paidBotEnabled(ctx context.Context) bool {
	return paidCfgIsTrue(b.paidReadCfg(ctx, paidBotEnabledKey, "true"), "true")
}

// paidBotCardEnabled 是卡片开关（缺省 true；本片只读它决定
// 文字版是否预留接图口子——关了也走文字版）。
func (b *Bot) paidBotCardEnabled(ctx context.Context) bool {
	return paidCfgIsTrue(b.paidReadCfg(ctx, paidBotCardEnabledKey, "true"), "true")
}

// paidBotCardRatePerMin 是 /vip 限流（缺省 10 次/分钟/人）。
func (b *Bot) paidBotCardRatePerMin(ctx context.Context) int {
	raw := strings.TrimSpace(b.paidReadCfg(ctx, paidBotCardRateKey, "10"))
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 10
	}
	if n > 600 {
		return 600
	}
	return n
}

// paidBotTrafficWarnPct 是流量「将尽」阈值（缺省 80，可配；
// 本片只配成可配键，预警提醒本身是 P3、不做）。
func (b *Bot) paidBotTrafficWarnPct(ctx context.Context) int {
	raw := strings.TrimSpace(b.paidReadCfg(ctx, paidBotTrafficWarnKey, "80"))
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 80
	}
	return paidWarnPctOrDefault(n)
}

// paidBotCardCacheTTLSeconds 是卡缓存硬 TTL（缺省 900 秒＝15 分钟）。
func (b *Bot) paidBotCardCacheTTLSeconds(ctx context.Context) int {
	raw := strings.TrimSpace(b.paidReadCfg(ctx, paidBotCardCacheTTLKey, "900"))
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 900
	}
	if n > 86400 {
		return 86400
	}
	return n
}

// walletURL 是续费/买流量深链（site_url + /wallet，不带参数）。
func (b *Bot) walletURL(ctx context.Context) string {
	base := strings.TrimRight(strings.TrimSpace(b.paidReadCfg(ctx, "site_url", "")), "/")
	if base == "" {
		return ""
	}
	return base + "/wallet"
}

// ---- 门禁（§2.1：每次现查，不缓存进会话） ----

type paidTier string

const (
	paidTierUnbound paidTier = "unbound"
	paidTierNoSub   paidTier = "nosub"
	paidTierActive  paidTier = "active"
	paidTierBanned  paidTier = "banned"
)

// paidSub 是一行订阅（有效行或最近一行过期行）。
type paidSub struct {
	PlanID    int64
	PlanName  string
	StartDate time.Time
	EndDate   time.Time
}

// paidGate 是 DM 入口统一判定结果。
type paidGate struct {
	User         *BotUser
	Tier         paidTier
	EffectiveID  int64 // 子账号按主账号算
	IsSubAccount bool
	ParentName   string
	Sub          *paidSub // 有效订阅行；无有效时为最近一行（可能已过期）
	HasAnySub    bool
}

// resolvePaidGate 对齐 §2.1 分档：A 未绑定 / B 已绑定无有效订阅 /
// C 已绑定有有效订阅 / 封禁（只判 is_active，不查订阅、不查流量）/
// 家庭子账号（parent_user_id 非空，数据按主账号算）。
func (b *Bot) resolvePaidGate(ctx context.Context, tgID int64) *paidGate {
	if b == nil || b.Pool == nil {
		return &paidGate{Tier: paidTierUnbound}
	}
	user := b.Resolve(ctx, tgID)
	if user == nil {
		return &paidGate{Tier: paidTierUnbound}
	}
	if !user.IsActive {
		return &paidGate{User: user, Tier: paidTierBanned, EffectiveID: user.ID}
	}
	effID := user.ID
	isSub := false
	parentName := ""
	if user.ParentUserID != nil {
		effID = *user.ParentUserID
		isSub = true
		if p := b.UserByID(ctx, effID); p != nil {
			parentName = p.Username
		}
	}
	g := &paidGate{User: user, Tier: paidTierNoSub, EffectiveID: effID,
		IsSubAccount: isSub, ParentName: parentName}
	now := wallNow()
	var planID int64
	var planName *string
	var start, end time.Time
	err := b.Pool.QueryRow(ctx,
		`SELECT s.plan_id, p.name, s.start_date, s.end_date
		   FROM user_subscriptions s
		   LEFT JOIN subscription_plans p ON p.id = s.plan_id
		  WHERE s.user_id = $1 AND s.status = 'active' AND s.end_date > $2
		  ORDER BY s.end_date DESC LIMIT 1`,
		effID, now).Scan(&planID, &planName, &start, &end)
	if err == nil {
		name := "会员"
		if planName != nil && *planName != "" {
			name = *planName
		}
		g.Sub = &paidSub{PlanID: planID, PlanName: name, StartDate: start, EndDate: end}
		g.Tier = paidTierActive
		g.HasAnySub = true
		return g
	}
	var hasAny bool
	_ = b.Pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM user_subscriptions WHERE user_id = $1)`,
		effID).Scan(&hasAny)
	g.HasAnySub = hasAny
	if hasAny {
		var eplanID int64
		var eplanName *string
		var estart, eend time.Time
		err := b.Pool.QueryRow(ctx,
			`SELECT s.plan_id, p.name, s.start_date, s.end_date
			   FROM user_subscriptions s
			   LEFT JOIN subscription_plans p ON p.id = s.plan_id
			  WHERE s.user_id = $1
			  ORDER BY s.end_date DESC LIMIT 1`,
			effID).Scan(&eplanID, &eplanName, &estart, &eend)
		if err == nil {
			name := "会员"
			if eplanName != nil && *eplanName != "" {
				name = *eplanName
			}
			g.Sub = &paidSub{PlanID: eplanID, PlanName: name, StartDate: estart, EndDate: eend}
		}
	}
	return g
}

// ---- 流量与钱包（只读 usage_summary 口径） ----

type paidTraffic struct {
	HasQuota  bool
	Quota     int64
	Used      int64
	Remaining int64
	UsedPct   float64
	Exhausted bool
	ResetDate time.Time
}

// paidPeriodBounds 是流量周期锚点（订阅开始日、按月滚动、钳月末），
// 与 biz.periodBounds 同口径（UTC 零点日期）。
func paidPeriodBounds(anchorDay int, ref time.Time) (time.Time, time.Time) {
	anchorInMonth := func(year int, month time.Month) time.Time {
		last := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
		d := anchorDay
		if d > last {
			d = last
		}
		return time.Date(year, month, d, 0, 0, 0, 0, time.UTC)
	}
	cur := anchorInMonth(ref.Year(), ref.Month())
	if cur.After(ref) {
		year, month := ref.Year(), ref.Month()-1
		if month == 0 {
			year, month = year-1, time.December
		}
		cur = anchorInMonth(year, month)
	}
	year, month := cur.Year(), cur.Month()+1
	if month == 13 {
		year, month = year+1, time.January
	}
	return cur, anchorInMonth(year, month)
}

func paidRound1(f float64) float64 {
	return math.Round(f*10) / 10
}

// loadPaidTeamPool 对齐 biz trafficUsageSummary 的团队池分支
// （econPlayEligibleTeam + teamPoolUserIDs）：用户属于有效团队时，
// 配额取团队套餐流量、周期锚点取团队锚点、用量取全池汇总
// （relay+local，不扣包型抵扣——biz 团队分支 credit 为 0）。
// 无团队 / 团队未激活 / 团队已过期时回 nil，调用方走个人口径。
// 只读 biz 的原函数，不改 biz。
func (b *Bot) loadPaidTeamPool(ctx context.Context, effID int64, now time.Time) *paidTraffic {
	var teamID, ownerID int64
	var status string
	var planBytes *int64
	var anchorDay *int64
	var startedAt, expiresAt *time.Time
	err := b.Pool.QueryRow(ctx,
		`SELECT id, owner_id, status, plan_traffic_bytes,
		        plan_period_anchor_day, plan_started_at, plan_expires_at
		   FROM teams WHERE owner_id = $1 AND status != 'dissolved'
		  ORDER BY id DESC LIMIT 1`,
		effID).Scan(&teamID, &ownerID, &status, &planBytes, &anchorDay, &startedAt, &expiresAt)
	if err != nil {
		err = b.Pool.QueryRow(ctx,
			`SELECT t.id, t.owner_id, t.status, t.plan_traffic_bytes,
			        t.plan_period_anchor_day, t.plan_started_at, t.plan_expires_at
			   FROM teams t JOIN team_members m ON m.team_id = t.id
			  WHERE m.user_id = $1 AND t.status != 'dissolved'
			  ORDER BY t.id DESC LIMIT 1`,
			effID).Scan(&teamID, &ownerID, &status, &planBytes, &anchorDay, &startedAt, &expiresAt)
		if err != nil {
			return nil
		}
	}
	if status != "active" || expiresAt == nil || !expiresAt.After(wallNow()) {
		return nil
	}
	anchor := int64(1)
	if anchorDay != nil && *anchorDay != 0 {
		anchor = *anchorDay
	} else if startedAt != nil {
		anchor = int64(startedAt.Day())
	}
	ref := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	start, end := paidPeriodBounds(int(anchor), ref)
	out := &paidTraffic{ResetDate: end}
	if planBytes == nil {
		return out
	}
	rows, err := b.Pool.Query(ctx,
		`SELECT user_id FROM team_members WHERE team_id = $1`, teamID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	poolIDs := []int64{ownerID}
	seen := map[int64]bool{ownerID: true}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil
		}
		if !seen[id] {
			seen[id] = true
			poolIDs = append(poolIDs, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil
	}
	var relay, local int64
	_ = b.Pool.QueryRow(ctx,
		`SELECT coalesce(sum(relay_bytes), 0), coalesce(sum(local_bytes), 0)
		   FROM user_traffic_usage_daily
		  WHERE user_id = ANY($1) AND day >= $2 AND day < $3`,
		poolIDs, start.Format("2006-01-02"), end.Format("2006-01-02")).Scan(&relay, &local)
	used := relay + local
	out.HasQuota = true
	out.Quota = *planBytes
	out.Used = used
	rem := *planBytes - used
	if rem < 0 {
		rem = 0
	}
	out.Remaining = rem
	if *planBytes != 0 {
		out.UsedPct = paidRound1(float64(used) * 100.0 / float64(*planBytes))
	}
	out.Exhausted = used >= *planBytes
	return out
}

// loadPaidTraffic 读有效订阅用户的流量：团队池口径优先（见
// loadPaidTeamPool）；无团队时走个人口径：配额取套餐
// monthly_traffic_bytes（无则 traffic_default_monthly_bytes）；
// 已用取 user_traffic_usage_daily（relay+local）扣包型抵扣
// （user_traffic_exchange_logs）。
func (b *Bot) loadPaidTraffic(ctx context.Context, effID int64, sub *paidSub) *paidTraffic {
	if sub == nil {
		return &paidTraffic{}
	}
	now := wallNow()
	if team := b.loadPaidTeamPool(ctx, effID, now); team != nil {
		return team
	}
	var quota *int64
	func() {
		var raw *string
		err := b.Pool.QueryRow(ctx,
			`SELECT entitlements FROM subscription_plans WHERE id = $1`,
			sub.PlanID).Scan(&raw)
		if err != nil || raw == nil {
			return
		}
		var ents map[string]any
		if err := json.Unmarshal([]byte(*raw), &ents); err != nil {
			return
		}
		if v, ok := ents["monthly_traffic_bytes"]; ok {
			if f, ok := v.(float64); ok && f > 0 {
				n := int64(f)
				quota = &n
			}
		}
	}()
	if quota == nil {
		raw := strings.TrimSpace(b.paidReadCfg(ctx, "traffic_default_monthly_bytes", ""))
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			quota = &n
		}
	}
	ref := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	start, end := paidPeriodBounds(sub.StartDate.Day(), ref)
	out := &paidTraffic{ResetDate: end}
	if quota == nil {
		return out
	}
	out.HasQuota = true
	out.Quota = *quota
	var relay, local int64
	_ = b.Pool.QueryRow(ctx,
		`SELECT coalesce(sum(relay_bytes), 0), coalesce(sum(local_bytes), 0)
		   FROM user_traffic_usage_daily
		  WHERE user_id = $1 AND day >= $2 AND day < $3`,
		effID, start.Format("2006-01-02"), end.Format("2006-01-02")).Scan(&relay, &local)
	var credit int64
	_ = b.Pool.QueryRow(ctx,
		`SELECT coalesce(sum(bytes_credited), 0) FROM user_traffic_exchange_logs
		  WHERE user_id = $1 AND period_start = $2`,
		effID, start.Format("2006-01-02")).Scan(&credit)
	gross := relay + local
	applied := credit
	if applied > gross {
		applied = gross
	}
	used := gross - applied
	if used < 0 {
		used = 0
	}
	out.Used = used
	rem := *quota - used
	if rem < 0 {
		rem = 0
	}
	out.Remaining = rem
	if *quota != 0 {
		out.UsedPct = paidRound1(float64(used) * 100.0 / float64(*quota))
	}
	out.Exhausted = used >= *quota
	return out
}

// loadWalletBalanceCents 读钱包余额（美元转美分）。
func (b *Bot) loadWalletBalanceCents(ctx context.Context, userID int64) int64 {
	var balance *float64
	err := b.Pool.QueryRow(ctx,
		`SELECT balance FROM user_wallet_balances WHERE user_id = $1`,
		userID).Scan(&balance)
	if err != nil || balance == nil {
		return 0
	}
	return int64(math.Round(*balance * 100))
}

func formatPaidMoney(cents int64) string {
	return fmt.Sprintf("$%.2f", float64(cents)/100)
}

func formatPaidBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const gb = int64(1024 * 1024 * 1024)
	if n >= 1024*gb {
		return trimPaidFloat1(float64(n)/float64(1024*gb)) + " TB"
	}
	return trimPaidFloat1(float64(n)/float64(gb)) + " GB"
}

func trimPaidFloat1(v float64) string {
	s := strconv.FormatFloat(v, 'f', 1, 64)
	if strings.HasSuffix(s, ".0") {
		s = s[:len(s)-2]
	}
	return s
}

func formatPaidPct(p float64) string {
	if p == math.Trunc(p) {
		return strconv.FormatInt(int64(p), 10) + "%"
	}
	return trimPaidFloat1(p) + "%"
}

// paidDaysUntil 按上海日期算剩余天数（精确到日，不到时分）。
func paidDaysUntil(end, now time.Time) int {
	loc := shanghaiLoc()
	e := end.In(loc)
	n := now.In(loc)
	ed := time.Date(e.Year(), e.Month(), e.Day(), 0, 0, 0, 0, loc)
	nd := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc)
	return int(ed.Sub(nd).Hours() / 24)
}

// ---- /vip 文字版（§6.1 字段＋§7.7 主结论优先级） ----

type paidVipCardData struct {
	Gate         *paidGate
	Traffic      *paidTraffic
	BalanceCents int64
	WalletURL    string
	LoginURL     string
	WarnPct      int // 流量「将尽」阈值（0 → 缺省 80）
}

// vipMainConclusion 是 §7.7 主结论（只写最高一级）：
// 已过期 > 流量用完 > 将到期（≤7 天）> 流量将尽（≥warnPct）> 一切正常。
// 2026-12-09 定稿 mockup：流量三态卡的顶行徽跟着流量状态走。
// warnPct<=0 时取缺省 80（与 paidWarnPctOrDefault 同口径）。
func vipMainConclusion(gate *paidGate, traffic *paidTraffic, now time.Time, warnPct int) (badge, headline string) {
	if gate.Tier != paidTierActive {
		if gate.Sub != nil {
			return "已过期", fmt.Sprintf("会员已于 %s 到期，续费后恢复观看",
				gate.Sub.EndDate.Format("2006-01-02"))
		}
		return "未订阅", "你还没有订阅，订阅后即可观看"
	}
	days := paidDaysUntil(gate.Sub.EndDate, now)
	// 防御：tier 标 active 但 end_date 已过（脏数据/手工拼的 gate），
	// 按 §7.7 优先级 2 走已过期，不出「剩 -N 天」。
	if days <= 0 {
		return "已过期", fmt.Sprintf("会员已于 %s 到期，续费后恢复观看",
			gate.Sub.EndDate.Format("2006-01-02"))
	}
	if traffic != nil && traffic.HasQuota && traffic.Exhausted {
		return "流量用完", fmt.Sprintf("本月流量用完了，买流量或等 %s 日重置",
			traffic.ResetDate.Format("01-02"))
	}
	if days <= 7 {
		return fmt.Sprintf("剩 %d 天", days),
			fmt.Sprintf("会员还有 %d 天到期，续费后时长往后叠加，提前续费不浪费剩余时长", days)
	}
	if traffic != nil && traffic.HasQuota && traffic.UsedPct >= float64(paidWarnPctOrDefault(warnPct)) {
		return "流量将尽", fmt.Sprintf("本月流量快用完了，还剩 %s", formatPaidBytes(traffic.Remaining))
	}
	return "有效", "会员生效中"
}

// buildVipCardText 是纯文字状态卡＋内联按钮（本片文字版；
// Slice B 在 sendVipCard 内接渲染器，caption 即此文本）。
func buildVipCardText(d paidVipCardData) (string, map[string]any) {
	gate := d.Gate
	now := wallNow()
	badge, headline := vipMainConclusion(gate, d.Traffic, now, d.WarnPct)
	planName := "尚未订阅"
	if gate.Sub != nil {
		planName = gate.Sub.PlanName
	}
	rows := []string{
		Row("💳", "套餐", "<b>"+escHTML(planName)+"</b>"),
		Row("👤", "账号", escHTML(gate.User.Username)+" · ID "+strconv.FormatInt(gate.User.ID, 10)),
	}
	if gate.IsSubAccount {
		rows = append(rows, Row("👨‍👩‍👧", "家庭", "家庭子账号（归属："+escHTML(gate.ParentName)+"）"))
	} else if gate.Tier == paidTierActive && strings.Contains(planName, "家庭") {
		rows = append(rows, Row("👨‍👩‍👧", "家庭", "家庭版 · 主账号"))
	}
	if gate.Tier == paidTierActive && d.Traffic != nil && d.Traffic.HasQuota {
		rows = append(rows,
			Row("📊", "流量", fmt.Sprintf("剩余 %s / %s（已用 %s）",
				formatPaidBytes(d.Traffic.Remaining), formatPaidBytes(d.Traffic.Quota),
				formatPaidPct(d.Traffic.UsedPct))),
			Row("🗓️", "重置", fmt.Sprintf("本月流量 %s 重置", d.Traffic.ResetDate.Format("01-02"))),
		)
	}
	switch {
	case gate.Tier == paidTierActive:
		days := paidDaysUntil(gate.Sub.EndDate, now)
		if days <= 0 {
			rows = append(rows, Row("⏰", "到期",
				fmt.Sprintf("已于 %s 到期", gate.Sub.EndDate.Format("2006-01-02"))))
		} else {
			rows = append(rows, Row("⏰", "到期",
				fmt.Sprintf("到期 %s · 剩余 %d 天", gate.Sub.EndDate.Format("2006-01-02"), days)))
		}
	case gate.Sub != nil:
		rows = append(rows, Row("⏰", "到期",
			fmt.Sprintf("已于 %s 到期", gate.Sub.EndDate.Format("2006-01-02"))))
	default:
		rows = append(rows, Row("⏰", "到期", "订阅后即可观看"))
	}
	rows = append(rows, Row("💰", "钱包余额", formatPaidMoney(d.BalanceCents)))
	text := Card(Title("我的会员 · "+badge, nil), rows, headline)

	// 子账号禁经济动作：不出续费／购流量按钮（后端 403 是兜底）。
	// 一张卡最多一个主按钮（§7.7）：最高优先级的操作。
	var btnRows [][]map[string]any
	if !gate.IsSubAccount && d.WalletURL != "" {
		switch {
		case badge == "已过期":
			btnRows = append(btnRows, []map[string]any{urlBtn("💳 续费", d.WalletURL)})
		case badge == "未订阅":
			btnRows = append(btnRows, []map[string]any{urlBtn("💳 去订阅", d.WalletURL)})
		case strings.HasPrefix(badge, "剩 "):
			btnRows = append(btnRows, []map[string]any{urlBtn("💳 续费", d.WalletURL)})
		case badge == "流量用完" || badge == "流量将尽":
			btnRows = append(btnRows, []map[string]any{urlBtn("💳 买流量", d.WalletURL)})
		}
	}
	// 快捷登录（/login 的承接）：一键免密进站，不是经济动作。
	if d.LoginURL != "" {
		btnRows = append(btnRows, []map[string]any{urlBtn("🚀 一键免密进入控制面板", d.LoginURL)})
	}
	// 第二批：家庭版主账号加「家庭成员」回调按钮（家庭状态卡入口）；
	// 子账号与非家庭版不显示（设计 §5.2 P2-2，仅家庭版主账号可见）。
	// 家庭按钮是辅助导航，与主按钮不冲突（主按钮仍只有一个）。
	if !gate.IsSubAccount && gate.Tier == paidTierActive && strings.Contains(planName, "家庭") {
		btnRows = append(btnRows, []map[string]any{cbBtn("👨‍👩‍👧 家庭成员", "family:view")})
	}
	btnRows = append(btnRows, []map[string]any{cbBtn("🔄 刷新", "vip:refresh")})
	return text, map[string]any{"inline_keyboard": btnRows}
}

// buildTrafficCardText 是 /traffic 纯文字卡（§7.2 三态；不附状态图）。
// warnPct<=0 时取缺省 80。
func buildTrafficCardText(gate *paidGate, traffic *paidTraffic, walletURL string, warnPct int) (string, map[string]any) {
	if gate.Tier != paidTierActive {
		if gate.Sub != nil {
			text := Card(Title("我的流量", nil),
				[]string{Row("⏰", "订阅状态", fmt.Sprintf("会员已于 %s 到期", gate.Sub.EndDate.Format("2006-01-02")))},
				"续费后恢复流量查看。")
			var mk map[string]any
			if walletURL != "" {
				mk = markup([]map[string]any{urlBtn("💳 去订阅", walletURL)})
			}
			return text, mk
		}
		text := Card(Title("我的流量", nil),
			[]string{Row("📦", "订阅状态", "你还没有订阅")},
			"订阅后即可查看流量。")
		var mk map[string]any
		if walletURL != "" {
			mk = markup([]map[string]any{urlBtn("💳 去订阅", walletURL)})
		}
		return text, mk
	}
	if traffic == nil || !traffic.HasQuota {
		return Card(Title("我的流量", nil),
			[]string{Row("📊", "流量", "流量信息暂时查不到，请稍后再试")}), nil
	}
	var headline string
	var mk map[string]any
	switch {
	case traffic.Exhausted:
		headline = fmt.Sprintf("本月流量用完了，买流量或等 %s 日重置", traffic.ResetDate.Format("01-02"))
		if walletURL != "" {
			mk = markup([]map[string]any{urlBtn("💳 买流量", walletURL)})
		}
	case traffic.UsedPct >= float64(paidWarnPctOrDefault(warnPct)):
		headline = fmt.Sprintf("本月流量快用完了，还剩 %s", formatPaidBytes(traffic.Remaining))
		if walletURL != "" {
			mk = markup([]map[string]any{urlBtn("💳 买流量", walletURL)})
		}
	default:
		headline = fmt.Sprintf("本月流量剩余 %s / 总额 %s",
			formatPaidBytes(traffic.Remaining), formatPaidBytes(traffic.Quota))
	}
	rows := []string{
		Row("📊", "本月已用", fmt.Sprintf("%s / 总额 %s（%s）",
			formatPaidBytes(traffic.Used), formatPaidBytes(traffic.Quota), formatPaidPct(traffic.UsedPct))),
		Row("💾", "剩余", formatPaidBytes(traffic.Remaining)),
		Row("🗓️", "重置日", traffic.ResetDate.Format("2006-01-02")),
	}
	return Card(Title("我的流量", nil), rows, headline), mk
}

// ---- 个人查询入口（私聊断言＋门禁＋限流） ----

// paidBotPrivateGuard 是个人查询入口的私聊断言：群聊直接回
// 私聊提示，不回任何数据（§9；图是 Slice B 的，本片先断言）。
func paidBotPrivateGuard(tgUser map[string]any, chatID int64) (int64, bool) {
	tgID, hasID := tgIDOf(tgUser)
	if !hasID || chatID != tgID {
		return 0, false
	}
	return tgID, true
}

// vipCardData 组装 /vip 卡数据＋文字版（绑定成功发卡、/vip、
// 刷新回调共用）。断言私聊：群聊调它直接返回私聊提示（不发卡）。
func (b *Bot) vipCardData(ctx context.Context, tgID, chatID int64) (paidVipCardData, string, map[string]any, error) {
	empty := paidVipCardData{}
	if chatID != tgID {
		return empty, paidBotPrivateOnlyText(), b.PrivateOnlyMarkup(ctx), errPaidBotPrivateOnly
	}
	gate := b.resolvePaidGate(ctx, tgID)
	if gate == nil || gate.Tier == paidTierUnbound {
		return empty, BindGuideText(), nil, nil
	}
	if gate.Tier == paidTierBanned {
		return empty, paidBotFrozenText, nil, nil
	}
	var traffic *paidTraffic
	if gate.Tier == paidTierActive {
		traffic = b.loadPaidTraffic(ctx, gate.EffectiveID, gate.Sub)
	}
	balance := b.loadWalletBalanceCents(ctx, gate.EffectiveID)
	var loginURL string
	if b.Cfg != nil {
		loginURL = b.BuildLoginURL(ctx, gate.User)
	}
	d := paidVipCardData{
		Gate: gate, Traffic: traffic, BalanceCents: balance,
		WalletURL: b.walletURL(ctx), LoginURL: loginURL,
		WarnPct: b.paidBotTrafficWarnPct(ctx),
	}
	text, mk := buildVipCardText(d)
	return d, text, mk, nil
}

// vipCardReply 组装 /vip 文字卡（绑定成功发卡、刷新回调共用）。
func (b *Bot) vipCardReply(ctx context.Context, tgID, chatID int64) (string, map[string]any, error) {
	_, text, mk, err := b.vipCardData(ctx, tgID, chatID)
	return text, mk, err
}

// paidCardPNG 取状态卡图字节：先查缓存（指纹＋15 分钟硬 TTL），
// 未命中再渲染；任何一步失败回 false（调用方回落文字版）。
// 失败只记一条不带用户数据的日志。
func (b *Bot) paidCardPNG(ctx context.Context, d paidVipCardData) ([]byte, bool) {
	if d.Gate == nil || d.Gate.User == nil {
		return nil, false
	}
	fp := paidCardFingerprint(d)
	now := wallNow()
	if pngBytes, ok := paidCardCacheStore.get(d.Gate.User.ID, fp, now); ok {
		return pngBytes, true
	}
	in := paidCardInputFromData(d, now)
	pngBytes, _, err := paidCardRenderFunc(in)
	if err != nil {
		b.log().Warn("tg vip 卡渲染失败，回落文字版", "error", err)
		return nil, false
	}
	paidCardCacheStore.put(d.Gate.User.ID, fp, pngBytes, now,
		time.Duration(b.paidBotCardCacheTTLSeconds(ctx))*time.Second)
	return pngBytes, true
}

func (b *Bot) sendVipText(ctx context.Context, chatID int64, text string, mk map[string]any) error {
	ok, reason := b.Sender.SendMessageFull(ctx, chatID, text, mk, nil, nil)
	if !ok {
		b.log().Warn("tg vip 卡发送失败", "error", reason)
		return errors.New(reason)
	}
	return nil
}

// sendVipCard 是状态卡发送入口（§4.1 第 4 步：绑定成功当场发卡；
// /vip 与刷新回调共用）。Slice B 接图：paidBotCardEnabled 为 true
// 时改走 sendPhoto 发图（caption 即 vipCardReply 的文本），
// 关了继续走文字版；渲染或发图失败 → 不重试、不阻塞 → 回落
// 纯文字卡＋一行提示。Handler 签名不许改。
func (b *Bot) sendVipCard(ctx context.Context, tgID, chatID int64) error {
	if chatID != tgID {
		// 渲染函数入口断言私聊：群聊不发卡（也不发降级文字版）。
		b.log().Warn("tg vip 卡拒绝群聊发送", "chat", chatID)
		return errPaidBotPrivateOnly
	}
	if !b.paidBotEnabled(ctx) {
		return nil
	}
	d, text, mk, err := b.vipCardData(ctx, tgID, chatID)
	if err != nil {
		return err
	}
	if b.Sender == nil {
		return nil
	}
	// 未绑定/封禁只有文字版（vipCardData 已给文案），不进渲染器。
	if d.Gate == nil || d.Gate.Tier == paidTierUnbound || d.Gate.Tier == paidTierBanned {
		return b.sendVipText(ctx, chatID, text, mk)
	}
	if b.paidBotCardEnabled(ctx) {
		if pngBytes, ok := b.paidCardPNG(ctx, d); ok {
			if ok2, reason := b.Sender.SendPhotoBytes(ctx, chatID, text, mk, pngBytes, nil); ok2 {
				return nil
			} else {
				b.log().Warn("tg vip 卡图片发送失败，回落文字版", "error", reason)
			}
		}
		text = paidCardFallbackText(text)
	}
	return b.sendVipText(ctx, chatID, text, mk)
}

// refreshVipCard 是 vip:refresh 回调的发图版：图消息改 caption，
// 文字消息改文本；渲染失败改文字版。原消息形态未知时先试
// caption、再试文本，两路都失败才新发一条。
func (b *Bot) refreshVipCard(ctx context.Context, tgID, chatID, messageID int64) {
	d, text, mk, err := b.vipCardData(ctx, tgID, chatID)
	if err != nil {
		return
	}
	if b.Sender == nil {
		return
	}
	if d.Gate != nil && d.Gate.Tier != paidTierUnbound && d.Gate.Tier != paidTierBanned &&
		b.paidBotCardEnabled(ctx) {
		if _, ok := b.paidCardPNG(ctx, d); ok {
			if ok2, _ := b.Sender.EditMessageCaption(ctx, chatID, messageID, text, mk, nil); ok2 {
				return
			}
		} else {
			text = paidCardFallbackText(text)
		}
	}
	if ok, _ := b.Sender.EditMessageText(ctx, chatID, messageID, text, mk, nil); !ok {
		b.Sender.SendMessageFull(ctx, chatID, text, mk, nil, nil)
	}
}

// HandleVip 是 /vip（P1-1）：私聊状态卡（图版走 sendVipCard，
// 发完回 Silent、不再由 router 补发文字）。
func (b *Bot) HandleVip(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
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
	if allowed, _ := defaultLimiter.Check(
		fmt.Sprintf("paidbot:vip:%d", tgID), b.paidBotCardRatePerMin(ctx), 60); !allowed {
		return textReply(paidBotTooFrequentText)
	}
	if err := b.sendVipCard(ctx, tgID, chatID); err != nil {
		return textReply("会员卡暂时出不来，请稍后再试")
	}
	// 第二批：/vip 是钱包的查看面，顺带发钱包状态卡（异常／正常各出对应卡）。
	// 钱包卡发图失败时内部回落文字，不影响 /vip 本身；未绑定／封禁前面已拦截。
	_, _ = b.sendWalletCard(ctx, gate)
	return Reply{Silent: true}
}

// HandleTraffic 是 /traffic（P1-2）：纯文字流量卡。
func (b *Bot) HandleTraffic(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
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
	if gate.Tier != paidTierActive {
		text, mk := buildTrafficCardText(gate, nil, b.walletURL(ctx), b.paidBotTrafficWarnPct(ctx))
		return pairReply(text, mk)
	}
	traffic := b.loadPaidTraffic(ctx, gate.EffectiveID, gate.Sub)
	text, mk := buildTrafficCardText(gate, traffic, b.walletURL(ctx), b.paidBotTrafficWarnPct(ctx))
	return pairReply(text, mk)
}

// ---- /settings：自助解绑（P1 只放解绑入口，通知开关是 P2） ----

func buildSettingsMarkup() map[string]any {
	return markup(
		[]map[string]any{cbBtn("🔓 解绑 Telegram", "settings:unbind")},
		HomeRow(),
	)
}

func buildSettingsConfirmMarkup() map[string]any {
	return markup(
		[]map[string]any{cbBtn("✅ 确认解绑", "settings:unbind:confirm")},
		[]map[string]any{cbBtn("↩ 取消", "settings:cancel")},
	)
}

func settingsText() string {
	return Card(Title("服务台设置", nil), []string{
		Row("🔓", "解绑 Telegram", "解绑后不再收到任何 TG 通知；订阅与播放资格不受影响"),
		Row("🔔", "通知开关", "求片／到期提醒开关即将上线"),
	})
}

// HandleSettings 是 /settings（P1-5 骨架）：只放解绑入口。
func (b *Bot) HandleSettings(ctx context.Context, tgUser map[string]any, chatID int64, args string) Reply {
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
	return pairReply(settingsText(), buildSettingsMarkup())
}

// ---- 回调：vip:refresh / settings:*（callback_data 只带动作键，
// 不带 user_id、不带任何账号信息；身份只从 from.id 取） ----

func (b *Bot) handleVipCallback(ctx context.Context, cq map[string]any) {
	data := jStr(cq, "data")
	cqID := jStr(cq, "id")
	fromUser := jMap(cq, "from")
	tgID, hasTG := tgIDOf(fromUser)
	msg := jMap(cq, "message")
	chat := jMap(msg, "chat")
	chatID, hasChat := jInt(chat, "id")
	messageID, hasMsg := jInt(msg, "message_id")
	if !hasTG || !hasChat || !hasMsg {
		return
	}
	if chatID != tgID {
		toast := "请私聊我使用"
		b.Sender.AnswerCallbackQuery(ctx, cqID, &toast, false)
		return
	}
	if data != "vip:refresh" {
		return
	}
	if allowed, _ := defaultLimiter.Check(
		fmt.Sprintf("paidbot:vip:%d", tgID), b.paidBotCardRatePerMin(ctx), 60); !allowed {
		toast := paidBotTooFrequentText
		b.Sender.AnswerCallbackQuery(ctx, cqID, &toast, false)
		return
	}
	b.Sender.AnswerCallbackQuery(ctx, cqID, nil, false)
	b.refreshVipCard(ctx, tgID, chatID, messageID)
}

func (b *Bot) handleSettingsCallback(ctx context.Context, cq map[string]any) {
	data := jStr(cq, "data")
	cqID := jStr(cq, "id")
	fromUser := jMap(cq, "from")
	tgID, hasTG := tgIDOf(fromUser)
	msg := jMap(cq, "message")
	chat := jMap(msg, "chat")
	chatID, hasChat := jInt(chat, "id")
	messageID, hasMsg := jInt(msg, "message_id")
	if !hasTG || !hasChat || !hasMsg {
		return
	}
	if chatID != tgID {
		toast := "请私聊我使用"
		b.Sender.AnswerCallbackQuery(ctx, cqID, &toast, false)
		return
	}
	b.Sender.AnswerCallbackQuery(ctx, cqID, nil, false)
	switch data {
	case "settings:unbind":
		text := Card(Title("解绑 Telegram", nil),
			[]string{Row("⚠️", "确认", "解绑后将不再收到任何 TG 通知；订阅与播放资格不受影响。")},
			"确认解绑吗？")
		if ok, _ := b.Sender.EditMessageText(ctx, chatID, messageID, text, buildSettingsConfirmMarkup(), nil); !ok {
			b.Sender.SendMessageFull(ctx, chatID, text, buildSettingsConfirmMarkup(), nil, nil)
		}
	case "settings:unbind:confirm":
		// 二次确认＋限流 1 次/分钟/人；解绑复用网站 hTgUnbind 的
		// 同一条 SQL（telegram_id 置 NULL）。
		if allowed, _ := defaultLimiter.Check(
			fmt.Sprintf("paidbot:unbind:%d", tgID), 1, 60); !allowed {
			text := "解绑操作太频繁了，请 1 分钟后再试。"
			b.Sender.EditMessageText(ctx, chatID, messageID, text, buildSettingsMarkup(), nil)
			return
		}
		user := b.Resolve(ctx, tgID)
		if user == nil {
			b.Sender.EditMessageText(ctx, chatID, messageID, BindGuideText(), nil, nil)
			return
		}
		if _, err := b.Pool.Exec(ctx,
			`UPDATE web_users SET telegram_id = NULL, updated_at = $2 WHERE id = $1`,
			user.ID, wallNow()); err != nil {
			b.log().Error("TG 解绑写入失败", "error", err)
			return
		}
		text := Card(Title("已解绑", nil),
			[]string{Row("✅", "解绑状态", "已解绑，不再收到 TG 通知")},
			"如需重新绑定，在网页端获取绑定码后发送 /bind 绑定码。")
		b.Sender.EditMessageText(ctx, chatID, messageID, text, BackMarkup(), nil)
	case "settings:cancel":
		b.Sender.EditMessageText(ctx, chatID, messageID, settingsText(), buildSettingsMarkup(), nil)
	}
}
