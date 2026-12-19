package tgbot

// 公费服专属 bot 第二批状态图回归：接线（求片／工单提醒带图、
// /ticket 列表＋详情＋追问、家庭视图、钱包卡挂 /vip 与到期提醒）。
//
// 先红后绿：本文件先于实现写出，旧代码上编译失败即红
// （handleTicketCallback / handleFamilyCallback /
// consumeTicketFollowup 未定义；HandleTicket 仍是占位）。
// DB 测试走 MB_TEST_DATABASE_URL 门控；发图走
// paidcardBotWithCapture 的本地桩（不碰真 Telegram、不碰生产）。

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const paidbot2Schema = `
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
	CREATE TABLE IF NOT EXISTS tg_proactive_notices (
		id bigserial PRIMARY KEY, kind text NOT NULL, subject_id bigint NOT NULL,
		user_id bigint NOT NULL, title text, detail text, status text NOT NULL,
		attempts int NOT NULL DEFAULT 0, next_attempt_at timestamp,
		created_at timestamp, updated_at timestamp,
		UNIQUE (kind, subject_id, user_id));`

func paidbot2Setup(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), paidbot2Schema); err != nil {
		t.Fatalf("paidbot2 schema: %v", err)
	}
	// 各测共用一个 scratch 库：每测先清空，避免上一测的单据／工单残留
	// （待支付单、工单号等）串进下一测的断言。
	if _, err := pool.Exec(context.Background(), `TRUNCATE
		movie_requests, emby_missing_episode_records, emby_items,
		tickets, ticket_messages, wallet_topup_orders,
		tg_proactive_notices RESTART IDENTITY`); err != nil {
		t.Fatalf("paidbot2 truncate: %v", err)
	}
}

func paidbot2SeedRequest(t *testing.T, pool *pgxpool.Pool, id, userID int64, name, kind, status string) {
	t.Helper()
	now := time.Now()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO movie_requests (id, user_id, movie_name, type, tmdb_id, season,
		      request_kind, status, admin_note, created_at, updated_at)
		   VALUES ($1, $2, $3, '剧集', '106379', '1', $4, $5, '', $6, $6)`,
		id, userID, name, kind, status, now); err != nil {
		t.Fatalf("seed request %d: %v", id, err)
	}
}

func paidbot2SeedMissing(t *testing.T, pool *pgxpool.Pool, tmdb string, count int64, last time.Time) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO emby_missing_episode_records (series_item_id, series_name, tmdb_id,
		      missing_detail, missing_count, last_checked_at, status)
		   VALUES (100, '疾风劲草', $1, '{}', $2, $3, 'open')`, tmdb, count, last); err != nil {
		t.Fatalf("seed missing: %v", err)
	}
}

func paidbot2SeedSeries(t *testing.T, pool *pgxpool.Pool, guid string, episodes int) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO emby_items (id, guid, item_type) VALUES (100, $1, 'series')`, guid); err != nil {
		t.Fatalf("seed series: %v", err)
	}
	for i := 1; i <= episodes; i++ {
		if _, err := pool.Exec(context.Background(),
			`INSERT INTO emby_items (id, guid, item_type, series_id) VALUES ($1, $2, 'episode', 100)`,
			1000+i, fmt.Sprintf("guid-ep-%d", i)); err != nil {
			t.Fatalf("seed episode %d: %v", i, err)
		}
	}
}

func paidbot2SeedTicket(t *testing.T, pool *pgxpool.Pool, id, userID int64, title, status string) {
	t.Helper()
	now := time.Now()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO tickets (id, user_id, title, category, status, priority, created_at, updated_at)
		   VALUES ($1, $2, $3, 'payment', $4, 'normal', $5, $5)`,
		id, userID, title, status, now); err != nil {
		t.Fatalf("seed ticket %d: %v", id, err)
	}
}

func paidbot2SeedTicketMessage(t *testing.T, pool *pgxpool.Pool, ticketID, userID int64, message string, isAdmin bool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO ticket_messages (ticket_id, user_id, message, is_admin, created_at)
		   VALUES ($1, $2, $3, $4, now())`, ticketID, userID, message, isAdmin); err != nil {
		t.Fatalf("seed ticket message: %v", err)
	}
}

func paidbot2SeedOrder(t *testing.T, pool *pgxpool.Pool, id, userID, amountFen int64, status string, created time.Time) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO wallet_topup_orders (id, order_no, user_id, amount_usd_fen, status, created_at)
		   VALUES ($1, $2, $3, $4, $5, $6)`, id, fmt.Sprintf("ORD%d", id), userID, amountFen, status, created); err != nil {
		t.Fatalf("seed order %d: %v", id, err)
	}
}

// ---- 求片卡发送 ----

func TestPaidBot2SeekCardApprovedChase(t *testing.T) {
	paidcardEnsureFonts(t)
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbot2Setup(t, pool)
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	now := time.Now()
	tg := int64(930001)
	paidbotSeedUser(t, pool, 1, "夏夜", &tg, true, nil)
	paidbot2SeedRequest(t, pool, 101, 1, "疾风劲草", "chase", "approved")
	paidbot2SeedMissing(t, pool, "106379", 2, now.Add(-2*time.Hour))
	ctx := context.Background()
	handled, ok := b.SendSeekStatusCard(ctx, 1, 101, "求片请求已批准", "您的求片《疾风劲草》状态已更新为：已批准")
	if !handled || !ok {
		t.Fatalf("SendSeekStatusCard = handled=%v ok=%v, want true/true", handled, ok)
	}
	caps := capSrv.photoCaptions()
	if len(caps) != 1 || !strings.Contains(caps[0], "求片请求已批准") {
		t.Fatalf("求片卡 caption 不对：%v", caps)
	}
	if len(capSrv.messageTexts()) != 0 {
		t.Errorf("发图成功不应再发文字版：%v", capSrv.messageTexts())
	}
	var mk string
	capSrv.mu.Lock()
	for _, call := range capSrv.calls {
		if call.Method == "sendPhoto" {
			mk = call.Fields["reply_markup"]
		}
	}
	capSrv.mu.Unlock()
	if !strings.Contains(mk, "https://www.aetrix.love/game/requests?tab=mine") {
		t.Errorf("求片卡缺「查看我的求片」深链：%q", mk)
	}
}

func TestPaidBot2SeekCardCompleted(t *testing.T) {
	paidcardEnsureFonts(t)
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbot2Setup(t, pool)
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	tg := int64(930002)
	paidbotSeedUser(t, pool, 1, "夏夜", &tg, true, nil)
	paidbot2SeedRequest(t, pool, 101, 1, "疾风劲草", "seek", "completed")
	paidbot2SeedSeries(t, pool, "guid-series-1", 12)
	if _, err := pool.Exec(context.Background(),
		`UPDATE movie_requests SET emby_item_id = 'guid-series-1' WHERE id = 101`); err != nil {
		t.Fatalf("set emby_item_id: %v", err)
	}
	ctx := context.Background()
	handled, ok := b.SendSeekStatusCard(ctx, 1, 101, "求片已入库", "您求的《疾风劲草》已入库，可以直接观看了。")
	if !handled || !ok {
		t.Fatalf("SendSeekStatusCard = handled=%v ok=%v, want true/true", handled, ok)
	}
	caps := capSrv.photoCaptions()
	if len(caps) != 1 || !strings.Contains(caps[0], "求片已入库") {
		t.Fatalf("求片卡 caption 不对：%v", caps)
	}
	// 集数应进卡数据：断言渲染输入（经 loader）。
	d, err := b.loadSeekCardData(ctx, 101)
	if err != nil {
		t.Fatalf("loadSeekCardData: %v", err)
	}
	if d.EpisodeCount != 12 {
		t.Errorf("EpisodeCount = %d, want 12", d.EpisodeCount)
	}
	in := paidSeekCardInput(*d, time.Now())
	if !strings.Contains(in.ExpiryLine, "S01 共 12 集") {
		t.Errorf("已上架行缺集数：%q", in.ExpiryLine)
	}
}

func TestPaidBot2SeekCardUnbound(t *testing.T) {
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbot2Setup(t, pool)
	paidbotSeedUser(t, pool, 1, "夏夜", nil, true, nil)
	paidbot2SeedRequest(t, pool, 101, 1, "疾风劲草", "seek", "approved")
	handled, ok := b.SendSeekStatusCard(context.Background(), 1, 101, "求片请求已批准", "x")
	if handled || ok {
		t.Fatalf("未绑定用户应 handled=false，got %v/%v", handled, ok)
	}
	if len(capSrv.calls) != 0 {
		t.Errorf("未绑定不应发任何消息，calls=%v", capSrv.methods())
	}
}

// ---- 工单卡发送与 /ticket ----

func TestPaidBot2TicketCardReplied(t *testing.T) {
	paidcardEnsureFonts(t)
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbot2Setup(t, pool)
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	tg := int64(930011)
	paidbotSeedUser(t, pool, 1, "夏夜", &tg, true, nil)
	paidbot2SeedTicket(t, pool, 55, 1, "充值后余额没到账", "open")
	paidbot2SeedTicketMessage(t, pool, 55, 1, "充值了 10 美元，余额没变", false)
	paidbot2SeedTicketMessage(t, pool, 55, 2, "已到账，请查看", true)
	ctx := context.Background()
	handled, ok := b.SendTicketStatusCard(ctx, 1, 55)
	if !handled || !ok {
		t.Fatalf("SendTicketStatusCard = handled=%v ok=%v, want true/true", handled, ok)
	}
	caps := capSrv.photoCaptions()
	if len(caps) != 1 || !strings.Contains(caps[0], "客服已回复") || !strings.Contains(caps[0], "已到账，请查看") {
		t.Fatalf("工单卡 caption 不对：%v", caps)
	}
}

func TestPaidBot2TicketList(t *testing.T) {
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	paidbot2Setup(t, pool)
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	tg := int64(930012)
	paidbotSeedUser(t, pool, 1, "夏夜", &tg, true, nil)
	paidbot2SeedTicket(t, pool, 55, 1, "充值后余额没到账", "open")
	paidbot2SeedTicket(t, pool, 56, 1, "播放卡顿", "closed")
	r := b.HandleTicket(ctx, paidbotTGUser(tg), tg, "")
	if r.Silent || r.Text == "" {
		t.Fatalf("HandleTicket 应回列表文字，got %+v", r)
	}
	if strings.Contains(r.Text, "即将上线") {
		t.Fatalf("HandleTicket 仍是占位：%q", r.Text)
	}
	for _, want := range []string{"充值后余额没到账", "播放卡顿", "待回复", "已关闭"} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("工单列表缺 %q：%q", want, r.Text)
		}
	}
	kb, _ := r.Markup["inline_keyboard"].([]any)
	found := 0
	for _, rowAny := range kb {
		row, _ := rowAny.([]any)
		for _, btnAny := range row {
			btn, _ := btnAny.(map[string]any)
			if s, _ := btn["callback_data"].(string); strings.HasPrefix(s, "ticket:view:") {
				found++
			}
		}
	}
	if found != 2 {
		t.Errorf("工单列表应有 2 个详情按钮，实得 %d", found)
	}
}

func TestPaidBot2TicketListEmpty(t *testing.T) {
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	paidbot2Setup(t, pool)
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	tg := int64(930013)
	paidbotSeedUser(t, pool, 1, "夏夜", &tg, true, nil)
	r := b.HandleTicket(ctx, paidbotTGUser(tg), tg, "")
	if !strings.Contains(r.Text, "还没有工单") {
		t.Errorf("空工单列表文案不对：%q", r.Text)
	}
}

// ---- 工单回调：详情卡＋追问 ----

func paidbot2CallbackQuery(tgID int64, data string) map[string]any {
	return map[string]any{
		"data": data,
		"id":   "cq-test-1",
		"from": map[string]any{"id": tgID, "first_name": "Test"},
		"message": map[string]any{
			"chat":       map[string]any{"id": tgID},
			"message_id": int64(7),
		},
	}
}

func TestPaidBot2TicketViewAndFollowup(t *testing.T) {
	paidcardEnsureFonts(t)
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbot2Setup(t, pool)
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	tg := int64(930021)
	paidbotSeedUser(t, pool, 1, "夏夜", &tg, true, nil)
	paidbotSeedUser(t, pool, 2, "客服", nil, true, nil)
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO web_users (id, username, telegram_id, is_active, is_staff)
		 VALUES (3, '管理员', 930099, true, true)`); err != nil {
		t.Fatalf("seed staff: %v", err)
	}
	paidbot2SeedTicket(t, pool, 55, 1, "充值后余额没到账", "open")
	paidbot2SeedTicketMessage(t, pool, 55, 1, "充值了 10 美元，余额没变", false)
	ctx := context.Background()
	// 点详情：应发一张工单卡（待回复），并挂起追问态。
	b.handleTicketCallback(ctx, paidbot2CallbackQuery(tg, "ticket:view:55"))
	caps := capSrv.photoCaptions()
	if len(caps) != 1 || !strings.Contains(caps[0], "已收到，等客服回复") {
		t.Fatalf("详情卡不对：%v", caps)
	}
	// 发文字追问：应写进 ticket_messages、状态回 open、管理员收到 TG 私聊。
	if !b.consumeTicketFollowup(ctx, tg, "补充：订单号是 20261210001") {
		t.Fatalf("追问未被消费（pending 态未挂起）")
	}
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM ticket_messages WHERE ticket_id = 55 AND message = '补充：订单号是 20261210001'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("追问未落库：n=%d err=%v", n, err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM tickets WHERE id = 55`).Scan(&status); err != nil || status != "open" {
		t.Errorf("追问后状态 = %q, want open", status)
	}
	// 站内信 in_app 已退役：管理员通知收敛到绑定的 TG 私聊（后台异步派发，
	// 这里轮询等它落地）。
	staffNotified := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, txt := range capSrv.messageTexts() {
			if strings.Contains(txt, "工单有新追问") && strings.Contains(txt, "工单 #55") {
				staffNotified = true
			}
		}
		if staffNotified {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !staffNotified {
		t.Errorf("追问应 TG 私聊通知管理员，messageTexts=%v", capSrv.messageTexts())
	}
	// 追问确认应再发一张更新后的工单卡。
	if len(capSrv.photoCaptions()) != 2 {
		t.Errorf("追问后应再发 1 张工单卡，实得 %d 张", len(capSrv.photoCaptions()))
	}
	// 追问态是一次性的：第二条文字不再被消费。
	if b.consumeTicketFollowup(ctx, tg, "第二条") {
		t.Errorf("追问态应一次性消费")
	}
}

func TestPaidBot2TicketFollowupClosed(t *testing.T) {
	paidcardEnsureFonts(t)
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbot2Setup(t, pool)
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	tg := int64(930022)
	paidbotSeedUser(t, pool, 1, "夏夜", &tg, true, nil)
	paidbot2SeedTicket(t, pool, 55, 1, "充值后余额没到账", "closed")
	ctx := context.Background()
	// 已关闭的单点详情：发关闭卡，不挂追问态。
	b.handleTicketCallback(ctx, paidbot2CallbackQuery(tg, "ticket:view:55"))
	caps := capSrv.photoCaptions()
	if len(caps) != 1 || !strings.Contains(caps[0], "这单已关闭") {
		t.Fatalf("已关闭详情卡不对：%v", caps)
	}
	if b.consumeTicketFollowup(ctx, tg, "还能追问吗") {
		t.Errorf("已关闭工单不应挂追问态")
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ticket_messages WHERE ticket_id = 55`).Scan(&n); err != nil || n != 0 {
		t.Errorf("已关闭工单不应写入追问，n=%d", n)
	}
}

// ---- 家庭卡 ----

func TestPaidBot2FamilyCardOpen(t *testing.T) {
	paidcardEnsureFonts(t)
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbot2Setup(t, pool)
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	now := time.Now()
	tg := int64(930031)
	paidbotSeedUser(t, pool, 1, "夏夜", &tg, true, nil)
	paidbotSeedPlan(t, pool, 1, "Global 家庭版", `{"monthly_traffic_bytes": 1610612736000, "sub_account_limit": 2}`)
	paidbotSeedSub(t, pool, 1, 1, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	tgSub := int64(930032)
	paidbotSeedUser(t, pool, 2, "阿杰", &tgSub, true, &[]int64{1}[0])
	ctx := context.Background()
	gate := b.resolvePaidGate(ctx, tg)
	handled, ok := b.sendFamilyCard(ctx, gate)
	if !handled || !ok {
		t.Fatalf("sendFamilyCard = handled=%v ok=%v, want true/true", handled, ok)
	}
	caps := capSrv.photoCaptions()
	if len(caps) != 1 || !strings.Contains(caps[0], "家庭成员 1/2") {
		t.Fatalf("家庭卡 caption 不对：%v", caps)
	}
	var mk string
	capSrv.mu.Lock()
	for _, call := range capSrv.calls {
		if call.Method == "sendPhoto" {
			mk = call.Fields["reply_markup"]
		}
	}
	capSrv.mu.Unlock()
	if !strings.Contains(mk, "https://www.aetrix.love/game/account/team") {
		t.Errorf("家庭卡缺管理成员深链：%q", mk)
	}
}

func TestPaidBot2FamilyCardSubAccountDenied(t *testing.T) {
	paidcardEnsureFonts(t)
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbot2Setup(t, pool)
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	ctx := context.Background()
	now := time.Now()
	paidbotSeedUser(t, pool, 1, "夏夜", nil, true, nil)
	paidbotSeedPlan(t, pool, 1, "Global 家庭版", `{"sub_account_limit": 2}`)
	paidbotSeedSub(t, pool, 1, 1, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	tgSub := int64(930033)
	paidbotSeedUser(t, pool, 2, "阿杰", &tgSub, true, &[]int64{1}[0])
	gate := b.resolvePaidGate(ctx, tgSub)
	handled, _ := b.sendFamilyCard(ctx, gate)
	if handled {
		t.Errorf("子账号不应看到家庭卡")
	}
	// 子账号点家庭按钮应回「请让主账号管理」。
	b.handleFamilyCallback(ctx, paidbot2CallbackQuery(tgSub, "family:view"))
	texts := capSrv.messageTexts()
	found := false
	for _, s := range texts {
		if strings.Contains(s, "请让主账号管理") {
			found = true
		}
	}
	if !found {
		t.Errorf("子账号点家庭按钮应回「请让主账号管理」，texts=%v", texts)
	}
}

// ---- 钱包卡 ----

func paidbot2WalletBot(t *testing.T, userID, tgID int64, balance string) (*Bot, *paidCardCaptureServer) {
	t.Helper()
	paidcardEnsureFonts(t)
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbot2Setup(t, pool)
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	now := time.Now()
	paidbotSeedUser(t, pool, userID, "夏夜", &tgID, true, nil)
	paidbotSeedPlan(t, pool, 1, "Global 家庭版", `{"monthly_traffic_bytes": 1610612736000}`)
	paidbotSeedSub(t, pool, userID, userID, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	paidbotSeedWallet(t, pool, userID, balance)
	return b, capSrv
}

func TestPaidBot2WalletCardLow(t *testing.T) {
	b, capSrv := paidbot2WalletBot(t, 1, 930041, "0.10")
	gate := b.resolvePaidGate(context.Background(), 930041)
	handled, ok := b.sendWalletCard(context.Background(), gate)
	if !handled || !ok {
		t.Fatalf("sendWalletCard = handled=%v ok=%v, want true/true", handled, ok)
	}
	caps := capSrv.photoCaptions()
	if len(caps) != 1 || !strings.Contains(caps[0], "钱包余额 $0.10") || !strings.Contains(caps[0], "余额不足") {
		t.Fatalf("钱包余额不足卡不对：%v", caps)
	}
}

func TestPaidBot2WalletCardUnpaid(t *testing.T) {
	b, capSrv := paidbot2WalletBot(t, 1, 930042, "12.50")
	paidbot2SeedOrder(t, b.Pool, 35, 1, 1000, "pending", time.Now().Add(-2*time.Hour))
	gate := b.resolvePaidGate(context.Background(), 930042)
	handled, ok := b.sendWalletCard(context.Background(), gate)
	if !handled || !ok {
		t.Fatalf("sendWalletCard = handled=%v ok=%v, want true/true", handled, ok)
	}
	caps := capSrv.photoCaptions()
	if len(caps) != 1 || !strings.Contains(caps[0], "有 1 笔充值待支付") || !strings.Contains(caps[0], "$10.00") {
		t.Fatalf("钱包待支付卡不对：%v", caps)
	}
}

func TestPaidBot2WalletCardOK(t *testing.T) {
	b, capSrv := paidbot2WalletBot(t, 1, 930043, "12.50")
	gate := b.resolvePaidGate(context.Background(), 930043)
	handled, ok := b.sendWalletCard(context.Background(), gate)
	if !handled || !ok {
		t.Fatalf("sendWalletCard = handled=%v ok=%v, want true/true", handled, ok)
	}
	caps := capSrv.photoCaptions()
	if len(caps) != 1 || !strings.Contains(caps[0], "余额正常") {
		t.Fatalf("钱包余额正常卡不对：%v", caps)
	}
}

// ---- /vip 顺带发钱包卡（P2 契约：一次 /vip 发两张卡） ----

func TestPaidBot2VipSendsWalletCard(t *testing.T) {
	paidcardEnsureFonts(t)
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbot2Setup(t, pool)
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	now := time.Now()
	paidbotSeedPlan(t, pool, 1, "Global 家庭版", `{"monthly_traffic_bytes": 1610612736000}`)
	tg := int64(930051)
	paidbotSeedUser(t, pool, 1, "夏夜", &tg, true, nil)
	paidbotSeedSub(t, pool, 1, 1, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	paidbotSeedWallet(t, pool, 1, "12.50")
	ctx := context.Background()
	r := b.HandleVip(ctx, paidbotTGUser(tg), tg, "")
	if !r.Silent {
		t.Fatalf("/vip 应发图回 Silent，got %+v", r)
	}
	caps := capSrv.photoCaptions()
	if len(caps) != 2 {
		t.Fatalf("/vip 应发 2 张卡（订阅＋钱包），实得 %d 张：%v", len(caps), caps)
	}
	if !strings.Contains(caps[0], "会员生效中") {
		t.Errorf("第 1 张应是订阅卡：%q", caps[0])
	}
	if !strings.Contains(caps[1], "余额正常") {
		t.Errorf("第 2 张应是钱包卡：%q", caps[1])
	}
}

// 第二批状态图：求片到货的请求人不再进 proactive 文字队列——
// 他的到货通知改由求片状态卡（SendSeekStatusCard，图＋文字回落）
// 承担；附议人仍走原有文字提醒。否则请求人会同时收到文字＋卡。

func TestPaidBot2ProactiveSkipsRequester(t *testing.T) {
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	paidbot2Setup(t, pool)
	tg1 := int64(940001)
	tg2 := int64(940002)
	tg3 := int64(940003)
	paidbotSeedUser(t, pool, 1, "夏夜", &tg1, true, nil)
	paidbotSeedUser(t, pool, 2, "附议甲", &tg2, true, nil)
	paidbotSeedUser(t, pool, 3, "附议乙", &tg3, true, nil)
	p := &Proactive{Pool: pool, Cfg: b.Cfg, Log: b.Log}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	req := &MovieRequestRow{ID: 101, Status: "completed", MovieName: "疾风劲草"}
	uid := int64(1)
	req.UserID = &uid
	voters := []int64{2, 3}
	claimed, err := p.NoteStoreRequestCompleted(ctx, tx, req, &voters)
	if err != nil {
		t.Fatalf("NoteStoreRequestCompleted: %v", err)
	}
	if claimed != 2 {
		t.Errorf("应只给 2 位附议人入队，claimed=%d", claimed)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	var queued []int64
	rows, err := pool.Query(ctx,
		`SELECT user_id FROM tg_proactive_notices WHERE kind = 'store_arrival' AND subject_id = 101 ORDER BY user_id`)
	if err != nil {
		t.Fatalf("query notices: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		queued = append(queued, id)
	}
	if len(queued) != 2 || queued[0] != 2 || queued[1] != 3 {
		t.Errorf("入队用户 = %v, want [2 3]（请求人 1 不应入队）", queued)
	}
}
