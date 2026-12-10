package tgbot

// 公费服专属 bot P1 Slice A 回归：门禁与命令骨架＋命令整套重整
// （2026-12-09 用户亲令：旧 19 条命令全部删除，新集 7 条）。
//
// 先红后绿：本文件先于实现写出，旧代码上编译失败即红。
// 纯函数测试不依赖真库；DB 测试走 MB_TEST_DATABASE_URL 门控。

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

const paidbotTestSchema = `
	DROP TABLE IF EXISTS tg_bind_codes;
	DROP TABLE IF EXISTS user_traffic_exchange_logs;
	DROP TABLE IF EXISTS user_traffic_usage_daily;
	DROP TABLE IF EXISTS user_wallet_balances;
	DROP TABLE IF EXISTS user_subscriptions;
	DROP TABLE IF EXISTS subscription_plans;
	DROP TABLE IF EXISTS system_configs;
	DROP TABLE IF EXISTS web_users;
	CREATE TABLE web_users (
		id bigint PRIMARY KEY, username varchar(50) NOT NULL,
		is_active boolean NOT NULL DEFAULT true,
		is_staff boolean NOT NULL DEFAULT false,
		admin_role varchar(20), token_version bigint NOT NULL DEFAULT 0,
		telegram_id bigint, tg_notify_seek boolean, tg_notify_expiry boolean,
		email text, password_hash text, public_id text,
		parent_user_id bigint, emby_username text, register_channel text,
		created_at timestamp, last_login_at timestamp, updated_at timestamp,
		show_on_leaderboard boolean);
	CREATE TABLE system_configs (key text PRIMARY KEY, value text);
	CREATE TABLE subscription_plans (id bigint PRIMARY KEY, name text, entitlements text);
	CREATE TABLE user_subscriptions (
		id bigint PRIMARY KEY, user_id bigint NOT NULL, plan_id bigint,
		realm_id bigint, start_date timestamp, end_date timestamp,
		status text, auto_renew boolean);
	CREATE TABLE user_traffic_usage_daily (
		user_id bigint NOT NULL, day date NOT NULL,
		relay_bytes bigint NOT NULL DEFAULT 0,
		local_bytes bigint NOT NULL DEFAULT 0,
		direct_plays bigint NOT NULL DEFAULT 0,
		PRIMARY KEY (user_id, day));
	CREATE TABLE user_traffic_exchange_logs (
		id bigserial PRIMARY KEY, user_id bigint NOT NULL,
		period_start date NOT NULL, bytes_credited bigint NOT NULL DEFAULT 0);
	CREATE TABLE user_wallet_balances (
		user_id bigint PRIMARY KEY, balance numeric NOT NULL DEFAULT 0,
		updated_at timestamp);
	CREATE TABLE tg_bind_codes (
		id bigserial PRIMARY KEY, user_id bigint, code text,
		telegram_id bigint, used_at timestamp, expires_at timestamp,
		fail_count int NOT NULL DEFAULT 0);
	-- 第二批：求片／工单／钱包卡的读表（与 paidbot2Schema 同口径；
	-- 共享 schema 贴近生产，/vip 的钱包卡才能在 P1 测试里真实发图）。
	CREATE TABLE IF NOT EXISTS movie_requests (
		id bigint PRIMARY KEY, user_id bigint NOT NULL, movie_name text NOT NULL,
		year text, type text, tmdb_id text, season text, note text,
		status text NOT NULL DEFAULT 'pending', admin_note text,
		emby_item_id text, realm_id bigint, push_target text,
		push_status text, push_message text, pushed_at timestamp,
		created_at timestamp, updated_at timestamp,
		vote_count int NOT NULL DEFAULT 0, title_only boolean,
		request_kind text, request_detail text, poster_url text);
	CREATE TABLE IF NOT EXISTS emby_missing_episode_records (
		id bigserial PRIMARY KEY, series_item_id bigint, series_name text,
		tmdb_id text, library_id bigint, missing_detail text,
		missing_count bigint, first_detected_at timestamp,
		last_checked_at timestamp, status text NOT NULL DEFAULT 'open');
	CREATE TABLE IF NOT EXISTS emby_items (
		id bigint PRIMARY KEY, guid text, item_type text,
		series_id bigint, merged_into_id bigint);
	CREATE TABLE IF NOT EXISTS tickets (
		id bigint PRIMARY KEY, user_id bigint NOT NULL, title text NOT NULL,
		category text NOT NULL DEFAULT 'other', status text NOT NULL DEFAULT 'open',
		priority text NOT NULL DEFAULT 'normal',
		created_at timestamp, updated_at timestamp);
	CREATE TABLE IF NOT EXISTS ticket_messages (
		id bigserial PRIMARY KEY, ticket_id bigint NOT NULL, user_id bigint,
		admin_id bigint, message text NOT NULL,
		is_admin boolean NOT NULL DEFAULT false, created_at timestamp);
	CREATE TABLE IF NOT EXISTS wallet_topup_orders (
		id bigint PRIMARY KEY, order_no text, user_id bigint NOT NULL,
		amount_usd_fen bigint NOT NULL DEFAULT 0, amount_cny_fen bigint,
		credit_usd_fen bigint, status text, payment_method text,
		created_at timestamp);
	CREATE TABLE IF NOT EXISTS station_messages (
		id bigserial PRIMARY KEY, from_user_id bigint, to_user_id bigint,
		title text, content text, message_type text, related_id bigint,
		is_read boolean NOT NULL DEFAULT false, created_at timestamp);
	CREATE TABLE IF NOT EXISTS tg_proactive_notices (
		id bigserial PRIMARY KEY, kind text NOT NULL, subject_id bigint NOT NULL,
		user_id bigint NOT NULL, title text, detail text, status text NOT NULL,
		attempts int NOT NULL DEFAULT 0, next_attempt_at timestamp,
		created_at timestamp, updated_at timestamp,
		UNIQUE (kind, subject_id, user_id));`

func paidbotTestBot(t *testing.T) (*Bot, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, paidbotTestSchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	cfg := bizcfg.New(pool)
	b := &Bot{Pool: pool, Cfg: cfg, Sender: NewSender(cfg)}
	return b, pool
}

func paidbotSeedUser(t *testing.T, pool *pgxpool.Pool, id int64, username string, tgID *int64, active bool, parentID *int64) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`INSERT INTO web_users (id, username, telegram_id, is_active, parent_user_id)
		 VALUES ($1, $2, $3, $4, $5)`,
		id, username, tgID, active, parentID); err != nil {
		t.Fatalf("seed user %d: %v", id, err)
	}
}

func paidbotSeedPlan(t *testing.T, pool *pgxpool.Pool, id int64, name, entitlements string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO subscription_plans (id, name, entitlements) VALUES ($1, $2, $3)`,
		id, name, entitlements); err != nil {
		t.Fatalf("seed plan %d: %v", id, err)
	}
}

func paidbotSeedSub(t *testing.T, pool *pgxpool.Pool, id, userID, planID int64, start, end time.Time) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO user_subscriptions (id, user_id, plan_id, start_date, end_date, status)
		 VALUES ($1, $2, $3, $4, $5, 'active')`,
		id, userID, planID, start, end); err != nil {
		t.Fatalf("seed sub %d: %v", id, err)
	}
}

func paidbotSetCfg(t *testing.T, pool *pgxpool.Pool, key, value string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO system_configs (key, value) VALUES ($1, $2)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		key, value); err != nil {
		t.Fatalf("set cfg %s: %v", key, err)
	}
}

func paidbotTGUser(tgID int64) map[string]any {
	return map[string]any{"id": tgID, "first_name": "Test"}
}

func paidbotSeedTraffic(t *testing.T, pool *pgxpool.Pool, userID int64, day time.Time, relay, local int64) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO user_traffic_usage_daily (user_id, day, relay_bytes, local_bytes)
		 VALUES ($1, $2, $3, $4)`,
		userID, day.Format("2006-01-02"), relay, local); err != nil {
		t.Fatalf("seed traffic: %v", err)
	}
}

func paidbotSeedWallet(t *testing.T, pool *pgxpool.Pool, userID int64, balance string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO user_wallet_balances (user_id, balance) VALUES ($1, $2)`,
		userID, balance); err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
}

// ---- 纯函数：字节与天数 ----

func TestPaidBotFormatBytes(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 GB"},
		{500 * 1024 * 1024 * 1024, "500 GB"},
		{1536 * 1024 * 1024 * 1024, "1.5 TB"},
		{320 * 1024 * 1024 * 1024, "320 GB"},
		{1200 * 1024 * 1024 * 1024, "1.2 TB"},
	}
	for _, c := range cases {
		if got := formatPaidBytes(c.in); got != c.want {
			t.Errorf("formatPaidBytes(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestPaidBotDaysUntil(t *testing.T) {
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.FixedZone("CST", 8*3600))
	end := time.Date(2027, 1, 21, 0, 0, 0, 0, time.FixedZone("CST", 8*3600))
	if got := paidDaysUntil(end, now); got != 43 {
		t.Errorf("paidDaysUntil = %d, want 43", got)
	}
}

// ---- 新命令集：旧 19 条一个不留 ----

var paidbotOldCommands = []string{
	"start", "help", "bind", "me", "request", "myrequests", "govlog",
	"report", "requestboard", "rules", "login", "bindings", "transfers",
	"whyplay", "wants", "reconcile", "rankpush", "playrank", "kk",
}

func TestPaidBotNewCommandSet(t *testing.T) {
	want := map[string]bool{
		"start": true, "help": true, "bind": true, "vip": true,
		"traffic": true, "ticket": true, "settings": true,
	}
	got := map[string]bool{}
	for _, c := range BotCommands {
		if got[c.Command] {
			t.Fatalf("BotCommands 重复 %q", c.Command)
		}
		got[c.Command] = true
	}
	if len(got) != len(want) {
		t.Fatalf("BotCommands = %v, want 恰好 %v", got, want)
	}
	for name := range want {
		if !got[name] {
			t.Errorf("BotCommands 缺 %q", name)
		}
	}
	for _, old := range paidbotOldCommands {
		if old == "start" || old == "help" || old == "bind" {
			continue // 同名新实现，见 TestPaidBotRewrittenEntries
		}
		if got[old] {
			t.Errorf("BotCommands 仍含旧命令 %q（用户亲令全部删除）", old)
		}
	}
}

func TestPaidBotCommandTableHasNoOldCommands(t *testing.T) {
	b := &Bot{}
	table := b.commandTable()
	want := []string{"/start", "/help", "/bind", "/vip", "/traffic", "/ticket", "/settings"}
	if len(table) != len(want) {
		t.Fatalf("commandTable 有 %d 条，want %d 条 %v", len(table), len(want), want)
	}
	for _, cmd := range want {
		if table[cmd] == nil {
			t.Errorf("commandTable 缺 %q", cmd)
		}
	}
	for _, old := range paidbotOldCommands {
		if old == "start" || old == "help" || old == "bind" {
			continue
		}
		if table["/"+old] != nil {
			t.Errorf("commandTable 仍含旧命令 /%s", old)
		}
	}
	for _, alias := range []string{"/account", "/level", "/renew"} {
		if table[alias] != nil {
			t.Errorf("commandTable 仍含旧别名 %s", alias)
		}
	}
}

func TestPaidBotHelpListsNewSetOnly(t *testing.T) {
	b := &Bot{}
	r := b.HandleHelp(context.Background(), paidbotTGUser(1), 1, "")
	for _, cmd := range []string{"/vip", "/traffic", "/ticket", "/settings", "/bind"} {
		if !strings.Contains(r.Text, cmd) {
			t.Errorf("帮助缺 %s：%q", cmd, r.Text)
		}
	}
	for _, old := range []string{"/request", "/myrequests", "/govlog", "/kk", "/bindings", "/whyplay", "/me"} {
		if strings.Contains(r.Text, old) {
			t.Errorf("帮助仍含旧命令 %s：%q", old, r.Text)
		}
	}
}

// TestPaidBotTicketIsStubOnly 已随 P2 删除：/ticket 占位已由真实现取代，
// 见 paidbot2_test.go 的 TestPaidBot2TicketList /
// TestPaidBot2TicketViewAndFollowup。

// ---- /vip 文字版四态（纯 builder） ----

func paidbotVipData(tier paidTier, daysLeft int, planName string, traffic *paidTraffic) paidVipCardData {
	sub := &paidSub{PlanID: 1, PlanName: planName, EndDate: time.Now().AddDate(0, 0, daysLeft)}
	gate := &paidGate{
		User:        &BotUser{ID: 1, Username: "夏夜"},
		Tier:        tier,
		EffectiveID: 1,
		Sub:         sub,
		HasAnySub:   true,
	}
	return paidVipCardData{Gate: gate, Traffic: traffic, BalanceCents: 1250, WalletURL: "https://www.aetrix.love/wallet"}
}

func TestVipCardTextFourStates(t *testing.T) {
	// 生效中（>7 天）：徽 有效。
	text, _ := buildVipCardText(paidbotVipData(paidTierActive, 43, "Global 家庭版", &paidTraffic{HasQuota: true, Quota: 1500 * 1024 * 1024 * 1024, Used: 300 * 1024 * 1024 * 1024, Remaining: 1200 * 1024 * 1024 * 1024, UsedPct: 20, ResetDate: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)}))
	for _, want := range []string{"有效", "会员生效中", "Global 家庭版", "剩余 1.2 TB / 1.5 TB", "钱包余额", "$12.50"} {
		if !strings.Contains(text, want) {
			t.Errorf("生效中卡缺 %q：%q", want, text)
		}
	}
	// 将到期（≤7 天）：徽 剩 N 天。
	text, _ = buildVipCardText(paidbotVipData(paidTierActive, 3, "Global 国际版", &paidTraffic{HasQuota: true, Quota: 500 * 1024 * 1024 * 1024, Used: 100 * 1024 * 1024 * 1024, Remaining: 400 * 1024 * 1024 * 1024, UsedPct: 20, ResetDate: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)}))
	for _, want := range []string{"剩 3 天", "会员还有 3 天到期", "提前续费不浪费剩余时长"} {
		if !strings.Contains(text, want) {
			t.Errorf("将到期卡缺 %q：%q", want, text)
		}
	}
	// 已过期：徽 已过期，无流量行。
	text, _ = buildVipCardText(paidbotVipData(paidTierActive, -5, "Global 国际版", nil))
	if !strings.Contains(text, "已过期") || !strings.Contains(text, "会员已于") {
		t.Errorf("已过期卡缺 已过期/会员已于：%q", text)
	}
	if strings.Contains(text, "流量") {
		t.Errorf("已过期卡不应有流量行：%q", text)
	}
	// 未订阅：徽 未订阅，无流量行，主标题 尚未订阅。
	gate := &paidGate{User: &BotUser{ID: 1, Username: "夏夜"}, Tier: paidTierNoSub, EffectiveID: 1, HasAnySub: false}
	text, _ = buildVipCardText(paidVipCardData{Gate: gate, BalanceCents: 0, WalletURL: "https://www.aetrix.love/wallet"})
	for _, want := range []string{"未订阅", "尚未订阅", "你还没有订阅，订阅后即可观看"} {
		if !strings.Contains(text, want) {
			t.Errorf("未订阅卡缺 %q：%q", want, text)
		}
	}
	if strings.Contains(text, "流量") {
		t.Errorf("未订阅卡不应有流量行：%q", text)
	}
}

func TestVipCardBadgeFollowsTraffic(t *testing.T) {
	// §7.7：订阅有效但流量将尽／用完时，徽写流量状态，不写「有效」。
	base := func(usedPct float64, exhausted bool) paidVipCardData {
		d := paidbotVipData(paidTierActive, 43, "Global 家庭版", &paidTraffic{
			HasQuota: true, Quota: 1500 * 1024 * 1024 * 1024,
			Used: 1200 * 1024 * 1024 * 1024, Remaining: 300 * 1024 * 1024 * 1024,
			UsedPct: usedPct, Exhausted: exhausted,
			ResetDate: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)})
		return d
	}
	text, _ := buildVipCardText(base(82, false))
	if !strings.Contains(text, "流量将尽") {
		t.Errorf("流量将尽卡徽应为「流量将尽」：%q", text)
	}
	if strings.Contains(text, "有效") {
		t.Errorf("流量将尽卡不应写「有效」：%q", text)
	}
	if !strings.Contains(text, "到期") {
		t.Errorf("流量将尽卡订阅行仍应写到期日：%q", text)
	}
	text, _ = buildVipCardText(base(100, true))
	if !strings.Contains(text, "流量用完") {
		t.Errorf("流量用完卡徽应为「流量用完」：%q", text)
	}
}

func TestVipCardSubaccountHasNoEconButtons(t *testing.T) {
	d := paidbotVipData(paidTierActive, 43, "Global 家庭版", &paidTraffic{HasQuota: true, Quota: 1500 * 1024 * 1024 * 1024, Used: 100 * 1024 * 1024 * 1024, Remaining: 1400 * 1024 * 1024 * 1024, UsedPct: 7, ResetDate: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)})
	d.Gate.IsSubAccount = true
	d.Gate.ParentName = "夏夜"
	text, mk := buildVipCardText(d)
	if !strings.Contains(text, "家庭子账号") {
		t.Errorf("子账号卡应标注「家庭子账号」：%q", text)
	}
	flat := fmt.Sprint(mk)
	for _, bad := range []string{"续费", "买流量"} {
		if strings.Contains(flat, bad) {
			t.Errorf("子账号卡不应有 %q 按钮：%v", bad, flat)
		}
	}
}

func TestTrafficCardTextThreeStates(t *testing.T) {
	mk := func(usedPct float64, exhausted bool, used, quota int64) *paidTraffic {
		return &paidTraffic{HasQuota: true, Quota: quota, Used: used,
			Remaining: quota - used, UsedPct: usedPct, Exhausted: exhausted,
			ResetDate: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)}
	}
	gb := int64(1024 * 1024 * 1024)
	text, _ := buildTrafficCardText(
		&paidGate{User: &BotUser{ID: 1, Username: "夏夜"}, Tier: paidTierActive, EffectiveID: 1},
		mk(20, false, 100*gb, 500*gb), "https://www.aetrix.love/wallet", 80)
	for _, want := range []string{"100 GB / 总额 500 GB（20%）", "400 GB", "12-21"} {
		if !strings.Contains(text, want) {
			t.Errorf("流量充足卡缺 %q：%q", want, text)
		}
	}
	text, _ = buildTrafficCardText(
		&paidGate{User: &BotUser{ID: 1, Username: "夏夜"}, Tier: paidTierActive, EffectiveID: 1},
		mk(82, false, 410*gb, 500*gb), "https://www.aetrix.love/wallet", 80)
	if !strings.Contains(text, "本月流量快用完了，还剩 90 GB") {
		t.Errorf("流量将尽卡文案不对：%q", text)
	}
	text, mk2 := buildTrafficCardText(
		&paidGate{User: &BotUser{ID: 1, Username: "夏夜"}, Tier: paidTierActive, EffectiveID: 1},
		mk(100, true, 500*gb, 500*gb), "https://www.aetrix.love/wallet", 80)
	if !strings.Contains(text, "本月流量用完了") {
		t.Errorf("流量用完卡文案不对：%q", text)
	}
	if !strings.Contains(fmt.Sprint(mk2), "买流量") {
		t.Errorf("流量用完卡应给「买流量」深链：%v", mk2)
	}
}

// ---- callback_data 不含账号信息 ----

func TestPaidBotCallbackDataHasNoAccountInfo(t *testing.T) {
	d := paidbotVipData(paidTierActive, 43, "Global 家庭版", &paidTraffic{HasQuota: true, Quota: 1500 * 1024 * 1024 * 1024, Used: 100 * 1024 * 1024 * 1024, Remaining: 1400 * 1024 * 1024 * 1024, UsedPct: 7, ResetDate: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)})
	_, mk := buildVipCardText(d)
	flat := fmt.Sprint(mk)
	for _, bad := range []string{"夏夜", "12345", "999888"} {
		if strings.Contains(flat, bad) {
			t.Errorf("vip markup 含账号信息 %q：%v", bad, flat)
		}
	}
	if !strings.Contains(flat, "vip:refresh") {
		t.Errorf("vip markup 应含 vip:refresh：%v", flat)
	}
	mk2 := buildSettingsMarkup()
	if !strings.Contains(fmt.Sprint(mk2), "settings:unbind") {
		t.Errorf("settings markup 应含 settings:unbind：%v", mk2)
	}
	if strings.Contains(fmt.Sprint(mk2), "12345") {
		t.Errorf("settings markup 含账号信息：%v", mk2)
	}
}

// ---- DB 门控测试 ----

func TestPaidGateTiers(t *testing.T) {
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	paidbotSeedPlan(t, pool, 1, "Global 家庭版", `{"monthly_traffic_bytes": 1610612736000}`)
	now := time.Now()
	tgActive := int64(910001)
	paidbotSeedUser(t, pool, 1, "夏夜", &tgActive, true, nil)
	paidbotSeedSub(t, pool, 1, 1, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	tgBanned := int64(910002)
	paidbotSeedUser(t, pool, 2, "封禁号", &tgBanned, false, nil)
	tgNoSub := int64(910003)
	paidbotSeedUser(t, pool, 3, "无订阅", &tgNoSub, true, nil)
	parentID := int64(1)
	tgChild := int64(910004)
	paidbotSeedUser(t, pool, 4, "子账号", &tgChild, true, &parentID)

	if g := b.resolvePaidGate(ctx, 999999); g == nil || g.Tier != paidTierUnbound {
		t.Fatalf("未绑定档 = %+v, want tier %s", g, paidTierUnbound)
	}
	if g := b.resolvePaidGate(ctx, tgBanned); g.Tier != paidTierBanned {
		t.Errorf("封禁档 = %s, want %s", g.Tier, paidTierBanned)
	}
	if g := b.resolvePaidGate(ctx, tgNoSub); g.Tier != paidTierNoSub {
		t.Errorf("无订阅档 = %s, want %s", g.Tier, paidTierNoSub)
	}
	if g := b.resolvePaidGate(ctx, tgActive); g.Tier != paidTierActive || g.EffectiveID != 1 {
		t.Errorf("有效档 = %+v, want tier %s eff 1", g, paidTierActive)
	}
	if g := b.resolvePaidGate(ctx, tgChild); g.Tier != paidTierActive || !g.IsSubAccount || g.EffectiveID != 1 || g.ParentName != "夏夜" {
		t.Errorf("子账号档 = %+v, want active/子账号/eff 1/归属夏夜", g)
	}
}

func TestVipFourStatesViaHandler(t *testing.T) {
	paidcardEnsureFonts(t)
	// Slice B：/vip 走 sendVipCard 发图，caption 即文字版；四态断言
	// 改走捕获到的 sendPhoto caption（Handler 本身回 Silent）。
	// 第二批契约变更：一次 /vip 发两张卡（订阅卡＋钱包卡），
	// vip 卡在偶数位、钱包卡在奇数位；封禁仍不发图。
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	capSrv := &paidCardCaptureServer{}
	srv := httptest.NewServer(http.HandlerFunc(capSrv.handler))
	t.Cleanup(srv.Close)
	oldBase := APIBase
	APIBase = srv.URL
	t.Cleanup(func() { APIBase = oldBase })
	paidbotSetCfg(t, pool, "telegram_bot_token", "TESTTOKEN_SENTINEL_123")
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	paidbotSeedPlan(t, pool, 1, "Global 国际版", `{"monthly_traffic_bytes": 536870912000}`)
	now := time.Now()
	// 生效中（43 天）。
	tg1 := int64(920001)
	paidbotSeedUser(t, pool, 11, "u1", &tg1, true, nil)
	paidbotSeedSub(t, pool, 11, 11, 1, now.AddDate(0, -1, 0), now.AddDate(0, 0, 43))
	paidbotSeedWallet(t, pool, 11, "12.50")
	r := b.HandleVip(ctx, paidbotTGUser(tg1), tg1, "")
	if !r.Silent {
		t.Errorf("/vip 生效中应发图回 Silent，got %+v", r)
	}
	caps := capSrv.photoCaptions()
	if len(caps) != 2 || !strings.Contains(caps[0], "会员生效中") ||
		!strings.Contains(caps[0], "钱包余额") || !strings.Contains(caps[0], "$12.50") {
		t.Errorf("/vip 生效中 caption 不对：%v", caps)
	}
	if !strings.Contains(caps[1], "余额正常") {
		t.Errorf("/vip 生效中应顺带发钱包余额正常卡：%v", caps)
	}
	// 将到期（3 天）。
	tg2 := int64(920002)
	paidbotSeedUser(t, pool, 12, "u2", &tg2, true, nil)
	paidbotSeedSub(t, pool, 12, 12, 1, now.AddDate(0, -1, 0), now.AddDate(0, 0, 3))
	paidbotSeedWallet(t, pool, 12, "12.50")
	b.HandleVip(ctx, paidbotTGUser(tg2), tg2, "")
	caps = capSrv.photoCaptions()
	if len(caps) != 4 || !strings.Contains(caps[2], "剩 3 天") {
		t.Errorf("/vip 将到期 caption 不对：%v", caps)
	}
	if !strings.Contains(caps[3], "余额正常") {
		t.Errorf("/vip 将到期应顺带发钱包卡：%v", caps)
	}
	// 已过期。
	tg3 := int64(920003)
	paidbotSeedUser(t, pool, 13, "u3", &tg3, true, nil)
	paidbotSeedSub(t, pool, 13, 13, 1, now.AddDate(0, -2, 0), now.AddDate(0, 0, -5))
	paidbotSeedWallet(t, pool, 13, "12.50")
	b.HandleVip(ctx, paidbotTGUser(tg3), tg3, "")
	caps = capSrv.photoCaptions()
	if len(caps) != 6 || !strings.Contains(caps[4], "已过期") || strings.Contains(caps[4], "流量") {
		t.Errorf("/vip 已过期 caption 不对：%v", caps)
	}
	if !strings.Contains(caps[5], "余额正常") {
		t.Errorf("/vip 已过期应顺带发钱包卡：%v", caps)
	}
	// 从未订阅（无钱包行 → 余额 $0.00 → 余额不足卡）。
	tg4 := int64(920004)
	paidbotSeedUser(t, pool, 14, "u4", &tg4, true, nil)
	b.HandleVip(ctx, paidbotTGUser(tg4), tg4, "")
	caps = capSrv.photoCaptions()
	if len(caps) != 8 || !strings.Contains(caps[6], "你还没有订阅") || strings.Contains(caps[6], "流量") {
		t.Errorf("/vip 未订阅 caption 不对：%v", caps)
	}
	if !strings.Contains(caps[7], "余额不足") {
		t.Errorf("/vip 未订阅应顺带发钱包余额不足卡：%v", caps)
	}
	// 封禁：只有冻结提示（文字回，不发图）。
	tg5 := int64(920005)
	paidbotSeedUser(t, pool, 15, "u5", &tg5, false, nil)
	paidbotSeedSub(t, pool, 15, 15, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	r = b.HandleVip(ctx, paidbotTGUser(tg5), tg5, "")
	if r.Text != paidBotFrozenText {
		t.Errorf("/vip 封禁应只回冻结提示，got %q", r.Text)
	}
	if len(capSrv.photoCaptions()) != 8 {
		t.Errorf("/vip 封禁不应发图，captions=%v", capSrv.photoCaptions())
	}
}

func TestTrafficThreeStatesViaHandler(t *testing.T) {
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	paidbotSeedPlan(t, pool, 1, "Global 国际版", `{"monthly_traffic_bytes": 536870912000}`)
	now := time.Now()
	gb := int64(1024 * 1024 * 1024)
	mkUser := func(id int64, tg int64, usedGB int64) {
		paidbotSeedUser(t, pool, id, fmt.Sprintf("t%d", id), &tg, true, nil)
		paidbotSeedSub(t, pool, id, id, 1, now.AddDate(0, 0, -5), now.AddDate(0, 1, 0))
		paidbotSeedTraffic(t, pool, id, now, usedGB*gb, 0)
	}
	tg1 := int64(930001)
	mkUser(21, tg1, 100)
	r := b.HandleTraffic(ctx, paidbotTGUser(tg1), tg1, "")
	if !strings.Contains(r.Text, "100 GB / 总额 500 GB（20%）") {
		t.Errorf("/traffic 充足不对：%q", r.Text)
	}
	tg2 := int64(930002)
	mkUser(22, tg2, 410)
	r = b.HandleTraffic(ctx, paidbotTGUser(tg2), tg2, "")
	if !strings.Contains(r.Text, "本月流量快用完了") {
		t.Errorf("/traffic 将尽不对：%q", r.Text)
	}
	tg3 := int64(930003)
	mkUser(23, tg3, 500)
	r = b.HandleTraffic(ctx, paidbotTGUser(tg3), tg3, "")
	if !strings.Contains(r.Text, "本月流量用完了") || !strings.Contains(fmt.Sprint(r.Markup), "买流量") {
		t.Errorf("/traffic 用完不对：%q markup=%v", r.Text, r.Markup)
	}
}

func TestVipGroupRefusalHasNoData(t *testing.T) {
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	paidbotSeedPlan(t, pool, 1, "Global 国际版", `{"monthly_traffic_bytes": 536870912000}`)
	now := time.Now()
	tg := int64(940001)
	paidbotSeedUser(t, pool, 31, "群里的人", &tg, true, nil)
	paidbotSeedSub(t, pool, 31, 31, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	groupChat := int64(-100123)
	for _, h := range []struct {
		name string
		fn   func() Reply
	}{
		{"vip", func() Reply { return b.HandleVip(ctx, paidbotTGUser(tg), groupChat, "") }},
		{"traffic", func() Reply { return b.HandleTraffic(ctx, paidbotTGUser(tg), groupChat, "") }},
		{"settings", func() Reply { return b.HandleSettings(ctx, paidbotTGUser(tg), groupChat, "") }},
	} {
		r := h.fn()
		if !strings.Contains(r.Text, "请私聊我使用") {
			t.Errorf("群里 /%s 应回「请私聊我使用」，got %q", h.name, r.Text)
		}
		for _, bad := range []string{"Global", "会员生效中", "钱包余额", "群里的人", "流量", "解绑"} {
			if strings.Contains(r.Text, bad) {
				t.Errorf("群里 /%s 泄露了 %q：%q", h.name, bad, r.Text)
			}
		}
	}
}

func TestVipRateLimit(t *testing.T) {
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	paidbotSeedPlan(t, pool, 1, "Global 国际版", `{"monthly_traffic_bytes": 536870912000}`)
	now := time.Now()
	tg := int64(950001)
	paidbotSeedUser(t, pool, 41, "高频", &tg, true, nil)
	paidbotSeedSub(t, pool, 41, 41, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	limited := false
	for i := 0; i < 11; i++ {
		r := b.HandleVip(ctx, paidbotTGUser(tg), tg, "")
		if strings.Contains(r.Text, "查得太频繁了，稍后再试") {
			limited = true
		}
	}
	if !limited {
		t.Error("11 次 /vip 应触发限流（缺省 10 次/分钟）")
	}
}

func TestPaidBotDisabled(t *testing.T) {
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	paidbotSetCfg(t, pool, "paid_bot_enabled", "false")
	tg := int64(960001)
	paidbotSeedUser(t, pool, 51, "关总开关", &tg, true, nil)
	for _, h := range []struct {
		name string
		fn   func() Reply
	}{
		{"vip", func() Reply { return b.HandleVip(ctx, paidbotTGUser(tg), tg, "") }},
		{"traffic", func() Reply { return b.HandleTraffic(ctx, paidbotTGUser(tg), tg, "") }},
		{"settings", func() Reply { return b.HandleSettings(ctx, paidbotTGUser(tg), tg, "") }},
		{"ticket", func() Reply { return b.HandleTicket(ctx, paidbotTGUser(tg), tg, "") }},
	} {
		if r := h.fn(); !strings.Contains(r.Text, "服务台维护中") {
			t.Errorf("总开关关时 /%s 应回维护中，got %q", h.name, r.Text)
		}
	}
	// 绑定入口不受总开关影响。
	r := b.HandleBind(ctx, paidbotTGUser(tg), tg, "")
	if strings.Contains(r.Text, "服务台维护中") {
		t.Errorf("总开关关时 /bind 不应回维护中，got %q", r.Text)
	}
}

func TestPaidBotCardSwitchOffStillText(t *testing.T) {
	// Slice B：卡开关只决定发图还是发文字，文字版内容本身与开关无关。
	// 断言改走 vipCardReply（builder 层）；Handler 层发图/发文字的
	// 等价性由 TestPaidCardVipHandlerPhotoPath 覆盖。
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	paidbotSeedPlan(t, pool, 1, "Global 国际版", `{"monthly_traffic_bytes": 536870912000}`)
	now := time.Now()
	tg := int64(970001)
	paidbotSeedUser(t, pool, 61, "卡开关", &tg, true, nil)
	paidbotSeedSub(t, pool, 61, 61, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	on, _, err := b.vipCardReply(ctx, tg, tg)
	if err != nil {
		t.Fatalf("vipCardReply: %v", err)
	}
	paidbotSetCfg(t, pool, "paid_bot_card_enabled", "false")
	tg2 := int64(970002)
	paidbotSeedUser(t, pool, 62, "卡开关", &tg2, true, nil)
	paidbotSeedSub(t, pool, 62, 62, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	off, _, err := b.vipCardReply(ctx, tg2, tg2)
	if err != nil {
		t.Fatalf("vipCardReply: %v", err)
	}
	norm := func(s string, id int64) string {
		return strings.ReplaceAll(s, "ID "+strconv.FormatInt(id, 10), "ID X")
	}
	if norm(on, 61) != norm(off, 62) {
		t.Errorf("卡开关关了也应走同一文字版：\non=%q\noff=%q", on, off)
	}
}

func TestSettingsUnbindFlow(t *testing.T) {
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	capSrv := &captureTGServer{}
	srv := httptest.NewServer(http.HandlerFunc(capSrv.handler))
	t.Cleanup(srv.Close)
	oldBase := APIBase
	APIBase = srv.URL
	t.Cleanup(func() { APIBase = oldBase })
	paidbotSetCfg(t, pool, "telegram_bot_token", "TESTTOKEN_SENTINEL_123")
	tg := int64(980001)
	paidbotSeedUser(t, pool, 71, "解绑者", &tg, true, nil)

	// /settings 有解绑入口。
	r := b.HandleSettings(ctx, paidbotTGUser(tg), tg, "")
	if !strings.Contains(fmt.Sprint(r.Markup), "settings:unbind") {
		t.Fatalf("/settings 应有解绑入口，markup=%v", r.Markup)
	}
	// 第一次点：二次确认，不解绑。
	b.HandleCallback(ctx, map[string]any{
		"id": "cq1", "data": "settings:unbind",
		"from":    map[string]any{"id": float64(tg)},
		"message": map[string]any{"chat": map[string]any{"id": float64(tg)}, "message_id": float64(10)},
	})
	var still *int64
	if err := pool.QueryRow(ctx, `SELECT telegram_id FROM web_users WHERE id = 71`).Scan(&still); err != nil || still == nil || *still != tg {
		t.Fatalf("一次确认不应解绑，telegram_id=%v err=%v", still, err)
	}
	body := capSrv.last(t)
	if txt, _ := body["text"].(string); !strings.Contains(txt, "确认解绑") {
		t.Fatalf("一次确认应出确认文案，got %v", body)
	}
	// 第二次点：解绑。
	b.HandleCallback(ctx, map[string]any{
		"id": "cq2", "data": "settings:unbind:confirm",
		"from":    map[string]any{"id": float64(tg)},
		"message": map[string]any{"chat": map[string]any{"id": float64(tg)}, "message_id": float64(10)},
	})
	var after *int64
	if err := pool.QueryRow(ctx, `SELECT telegram_id FROM web_users WHERE id = 71`).Scan(&after); err != nil || after != nil {
		t.Fatalf("二次确认后 telegram_id 应为 NULL，got %v err=%v", after, err)
	}
	// 解绑后零通知：再进 DM 只看到未绑定卡。
	r = b.HandleVip(ctx, paidbotTGUser(tg), tg, "")
	if !strings.Contains(r.Text, "绑定") || strings.Contains(r.Text, "会员生效中") {
		t.Errorf("解绑后 /vip 应只看到未绑定卡，got %q", r.Text)
	}
	// 限流：重新绑回后立即再解绑应被 1 次/分钟拦住。
	if _, err := pool.Exec(ctx, `UPDATE web_users SET telegram_id = $1 WHERE id = 71`, tg); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	b.HandleCallback(ctx, map[string]any{
		"id": "cq3", "data": "settings:unbind:confirm",
		"from":    map[string]any{"id": float64(tg)},
		"message": map[string]any{"chat": map[string]any{"id": float64(tg)}, "message_id": float64(11)},
	})
	var still2 *int64
	if err := pool.QueryRow(ctx, `SELECT telegram_id FROM web_users WHERE id = 71`).Scan(&still2); err != nil || still2 == nil {
		t.Errorf("1 分钟内二次解绑应被限流（仍绑定），telegram_id=%v err=%v", still2, err)
	}
	// 全程无 token 泄露进 TG 请求。
	for _, bd := range capSrv.bodies {
		if strings.Contains(fmt.Sprint(bd), "TESTTOKEN_SENTINEL_123") {
			t.Errorf("TG 请求含 token：%v", bd)
		}
	}
}

func TestBindSuccessSendsVipCard(t *testing.T) {
	paidcardEnsureFonts(t)
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	// Slice B：绑定成功发卡走 sendVipCard 发图（multipart 捕获断言 caption）。
	capSrv := &paidCardCaptureServer{}
	srv := httptest.NewServer(http.HandlerFunc(capSrv.handler))
	t.Cleanup(srv.Close)
	oldBase := APIBase
	APIBase = srv.URL
	t.Cleanup(func() { APIBase = oldBase })
	paidbotSetCfg(t, pool, "telegram_bot_token", "TESTTOKEN_SENTINEL_123")
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	paidbotSeedPlan(t, pool, 1, "Global 国际版", `{"monthly_traffic_bytes": 536870912000}`)
	now := time.Now()
	tg := int64(990001)
	paidbotSeedUser(t, pool, 81, "新绑定", nil, true, nil)
	paidbotSeedSub(t, pool, 81, 81, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	if _, err := pool.Exec(ctx,
		`INSERT INTO tg_bind_codes (user_id, code, expires_at) VALUES (81, '123456', $1)`,
		now.Add(10*time.Minute)); err != nil {
		t.Fatalf("seed code: %v", err)
	}
	msg := b.VerifyBindCode(ctx, tg, tg, "123456")
	if !strings.Contains(msg, "绑定成功") {
		t.Fatalf("VerifyBindCode 应成功，got %q", msg)
	}
	caps := capSrv.photoCaptions()
	found := false
	for _, c := range caps {
		if strings.Contains(c, "Global 国际版") && strings.Contains(c, "会员生效中") {
			found = true
		}
	}
	if !found {
		t.Errorf("绑定成功后应立即发出 /vip 状态卡图，captions=%v methods=%v", caps, capSrv.methods())
	}
	for _, call := range capSrv.calls {
		if bytes.Contains(call.PhotoBytes, []byte("TESTTOKEN_SENTINEL_123")) {
			t.Errorf("图片字节含 token")
		}
		for _, v := range call.Fields {
			if strings.Contains(v, "TESTTOKEN_SENTINEL_123") {
				t.Errorf("TG 请求含 token：%q", v)
			}
		}
	}
}
