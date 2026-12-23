package biz

// 公费服专属 bot P1 Slice C 回归：到期提醒挂图（§5.1 P1-3、§6.8、§8.1）。
//
// 先红后绿：本文件先于实现写出，旧代码上跑红（runExpiryReminders
// 不带图：capture 上 0 张 sendPhoto）。
// DB 测试走 MB_TEST_DATABASE_URL 门控；TG 出站（tgbot Sender 与
// notify TelegramChannel）一律走本地桩，不碰真 Telegram、不碰生产。
// 每用例重建最小 schema。站内信 in_app 通道已于 2026-12-19 退役：
// 到期提醒只走 Telegram（状态卡或 notify 文字），不再写 station_messages。

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
	"github.com/yunhaiadmin/aetrix-go/internal/tgbot"
)

const paidRemindBizSchema = `
	DROP TABLE IF EXISTS subscription_reminders;
	DROP TABLE IF EXISTS user_subscriptions;
	DROP TABLE IF EXISTS subscription_plans;
	DROP TABLE IF EXISTS user_traffic_exchange_logs;
	DROP TABLE IF EXISTS user_traffic_usage_daily;
	DROP TABLE IF EXISTS user_wallet_balances;
	DROP TABLE IF EXISTS wallet_topup_orders;
	DROP TABLE IF EXISTS server_realms;
	DROP TABLE IF EXISTS notification_history;
	DROP TABLE IF EXISTS system_configs;
	DROP TABLE IF EXISTS web_users;
	CREATE TABLE web_users (
		id bigint PRIMARY KEY, username varchar(50) NOT NULL,
		is_active boolean NOT NULL DEFAULT true,
		is_staff boolean NOT NULL DEFAULT false,
		admin_role varchar(20), token_version bigint NOT NULL DEFAULT 0,
		telegram_id bigint, tg_notify_expiry boolean,
		parent_user_id bigint, show_on_leaderboard boolean,
		created_at timestamp, updated_at timestamp);
	CREATE TABLE system_configs (key text PRIMARY KEY, value text);
	CREATE TABLE subscription_plans (id bigint PRIMARY KEY, name text, entitlements text);
	CREATE TABLE user_subscriptions (
		id bigint PRIMARY KEY, user_id bigint NOT NULL, plan_id bigint,
		realm_id bigint, start_date timestamp, end_date timestamp,
		status text, auto_renew boolean, created_at timestamp, updated_at timestamp);
	CREATE TABLE subscription_reminders (
		subscription_id bigint NOT NULL, user_id bigint NOT NULL,
		realm_id bigint, kind text NOT NULL, sent_at timestamp,
		UNIQUE (subscription_id, kind));
	CREATE TABLE server_realms (id bigint PRIMARY KEY, name text);
	CREATE TABLE notification_history (
		id bigserial PRIMARY KEY, notification_type text, target text,
		title text, content text, status text, error_message text,
		created_at timestamp, sent_at timestamp);
	CREATE TABLE user_traffic_usage_daily (
		user_id bigint NOT NULL, day date NOT NULL,
		relay_bytes bigint NOT NULL DEFAULT 0,
		local_bytes bigint NOT NULL DEFAULT 0,
		PRIMARY KEY (user_id, day));
	CREATE TABLE user_traffic_exchange_logs (
		id bigserial PRIMARY KEY, user_id bigint NOT NULL,
		period_start date NOT NULL, bytes_credited bigint NOT NULL DEFAULT 0);
	CREATE TABLE user_wallet_balances (
		user_id bigint PRIMARY KEY, balance numeric NOT NULL DEFAULT 0,
		updated_at timestamp);
	-- 第二批：到期提醒成功后，钱包异常时追加一张钱包卡
	-- （sendWalletCardIfAbnormal）；本表置空使提醒测试的钱包状态
	-- 确定（余额 $12.50 正常、无待支付单 → 不追加），不受共享库残留影响。
	CREATE TABLE wallet_topup_orders (
		id bigint PRIMARY KEY, order_no text, user_id bigint NOT NULL,
		amount_usd_fen bigint NOT NULL DEFAULT 0, amount_cny_fen bigint,
		credit_usd_fen bigint, status text, payment_method text,
		created_at timestamp);`

// paidRemindCapture 是 TG 出站桩：记每次 sendPhoto/sendMessage
// 的方法名、caption/text、是否带图、reply_markup；failMethods
// 命中的方法回 ok:false。
type paidRemindCapture struct {
	mu          sync.Mutex
	calls       []paidRemindCall
	failMethods map[string]bool
}

type paidRemindCall struct {
	Method      string
	Caption     string
	Text        string
	HasPhoto    bool
	PhotoBytes  []byte
	ReplyMarkup string
}

func (c *paidRemindCapture) handler(w http.ResponseWriter, r *http.Request) {
	call := paidRemindCall{Method: path.Base(r.URL.Path)}
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		mr, err := r.MultipartReader()
		if err == nil {
			for {
				part, err := mr.NextPart()
				if err != nil {
					break
				}
				name := part.FormName()
				var buf bytes.Buffer
				_, _ = buf.ReadFrom(part)
				switch name {
				case "photo":
					call.HasPhoto = true
					call.PhotoBytes = buf.Bytes()
				case "caption":
					call.Caption = buf.String()
				case "reply_markup":
					call.ReplyMarkup = buf.String()
				}
			}
		}
	} else {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if v, ok := body["text"].(string); ok {
			call.Text = v
		}
		if v, ok := body["caption"].(string); ok {
			call.Caption = v
		}
	}
	c.mu.Lock()
	c.calls = append(c.calls, call)
	fail := c.failMethods != nil && c.failMethods[call.Method]
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if fail {
		_, _ = w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`))
		return
	}
	_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
}

func (c *paidRemindCapture) methods() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, call := range c.calls {
		out = append(out, call.Method)
	}
	return out
}

func (c *paidRemindCapture) photoCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, call := range c.calls {
		if call.Method == "sendPhoto" {
			n++
		}
	}
	return n
}

func (c *paidRemindCapture) messageTexts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, call := range c.calls {
		if call.Method == "sendMessage" {
			out = append(out, call.Text)
		}
	}
	return out
}

// paidRemindServer 搭最小 Server：pool + cfg + notify（TGBase 指桩）
// + bot（Sender 走 tgbot.APIBase 全局桩）。
func paidRemindServer(t *testing.T, pool *pgxpool.Pool, cap *paidRemindCapture) *Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(cap.handler))
	t.Cleanup(srv.Close)
	oldBase := tgbot.APIBase
	tgbot.APIBase = srv.URL
	t.Cleanup(func() { tgbot.APIBase = oldBase })
	cfg := bizcfg.New(pool)
	nsvc := notify.NewService(pool, cfg, slog.Default())
	nsvc.TGBase = srv.URL
	s := &Server{
		pool:   pool,
		log:    slog.Default(),
		cfg:    cfg,
		notify: nsvc,
		bot:    &tgbot.Bot{Pool: pool, Cfg: cfg, Sender: tgbot.NewSender(cfg)},
	}
	return s
}

func paidRemindPool(t *testing.T) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, paidRemindBizSchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

func paidRemindSetCfg(t *testing.T, pool *pgxpool.Pool, key, value string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO system_configs (key, value) VALUES ($1, $2)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		key, value); err != nil {
		t.Fatalf("set cfg %s: %v", key, err)
	}
}

func paidRemindSeedUser(t *testing.T, pool *pgxpool.Pool, id, tgID int64, username string, notifyExpiry *bool) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO web_users (id, username, telegram_id, tg_notify_expiry)
		 VALUES ($1, $2, $3, $4)`, id, username, tgID, notifyExpiry); err != nil {
		t.Fatalf("seed user %d: %v", id, err)
	}
}

// paidRemindSeedSub 造一个 active 订阅（plan 1：Global 家庭版）。
func paidRemindSeedSub(t *testing.T, pool *pgxpool.Pool, subID, userID int64, end time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`INSERT INTO subscription_plans (id, name, entitlements)
		 VALUES (1, 'Global 家庭版', '{"monthly_traffic_bytes": 1610612736000}')
		 ON CONFLICT (id) DO NOTHING`); err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	now := time.Now()
	if _, err := pool.Exec(ctx,
		`INSERT INTO user_subscriptions
		 (id, user_id, plan_id, start_date, end_date, status)
		 VALUES ($1, $2, 1, $3, $4, 'active')`,
		subID, userID, now.AddDate(0, -1, 0), end); err != nil {
		t.Fatalf("seed sub %d: %v", subID, err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO user_wallet_balances (user_id, balance) VALUES ($1, '12.50')
		 ON CONFLICT (user_id) DO NOTHING`, userID); err != nil {
		t.Fatalf("seed wallet: %v", err)
	}
}

func paidRemindCount(t *testing.T, pool *pgxpool.Pool, q string) int64 {
	t.Helper()
	var n int64
	if err := pool.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", q, err)
	}
	return n
}

// ---- 7/3/1/expired 四种提醒各带图、每种只发一次 ----

func TestPaidRemindRunSendsPhotosForAllKinds(t *testing.T) {
	pool := paidRemindPool(t)
	ctx := context.Background()
	cap := &paidRemindCapture{}
	s := paidRemindServer(t, pool, cap)
	paidRemindSetCfg(t, pool, "telegram_bot_token", "TESTTOKEN_SENTINEL_123")
	paidRemindSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	// 种子按引擎口径算：shanghaiNowNaive 比 time.Now() 快 8 小时
	// （上海墙钟重标为 UTC），daysLeft = floor((end-now)/86400)，
	// 故 +7d→6 天（7d 种）、+3d→2 天（3d 种）、+2d→1 天（1d 种）。
	now := time.Now()
	ends := []time.Time{
		now.AddDate(0, 0, 7),  // 7d
		now.AddDate(0, 0, 3),  // 3d
		now.AddDate(0, 0, 2),  // 1d
		now.AddDate(0, 0, -1), // expired
	}
	for i, end := range ends {
		uid := int64(i + 1)
		paidRemindSeedUser(t, pool, uid, 930100+uid, "夏夜", nil)
		paidRemindSeedSub(t, pool, uid, uid, end)
	}
	out, reminded, expiredNotified := s.runExpiryReminders(ctx, false)
	if reminded != 3 || expiredNotified != 1 {
		t.Fatalf("runExpiryReminders = reminded=%d expired=%d, want 3/1 (out=%v)", reminded, expiredNotified, out)
	}
	if got := paidRemindCount(t, pool, `SELECT count(*) FROM subscription_reminders`); got != 4 {
		t.Errorf("subscription_reminders = %d, want 4", got)
	}
	if got := cap.photoCount(); got != 4 {
		t.Errorf("sendPhoto = %d, want 4；methods=%v", got, cap.methods())
	}
	if texts := cap.messageTexts(); len(texts) != 0 {
		t.Errorf("发图成功不应再经 TG 发文字版：%v", texts)
	}
	// 每张图 caption 含提醒文案＋续费入口，按钮含 /wallet。
	cap.mu.Lock()
	for _, call := range cap.calls {
		if call.Method != "sendPhoto" {
			continue
		}
		if !strings.Contains(call.Caption, "续费入口：https://www.aetrix.love/wallet") {
			t.Errorf("图 caption 缺续费入口：%q", call.Caption)
		}
		if !strings.Contains(call.ReplyMarkup, "https://www.aetrix.love/wallet") || !strings.Contains(call.ReplyMarkup, "续费") {
			t.Errorf("图缺续费按钮（/wallet）：%q", call.ReplyMarkup)
		}
		img, err := png.Decode(bytes.NewReader(call.PhotoBytes))
		if err != nil {
			t.Errorf("图字节不是合法 PNG：%v", err)
			continue
		}
		if img.Bounds().Dx() != 1024 || img.Bounds().Dy() != 646 {
			t.Errorf("图尺寸 = %dx%d, want 1024x646", img.Bounds().Dx(), img.Bounds().Dy())
		}
		if bytes.Contains(call.PhotoBytes, []byte("TESTTOKEN_SENTINEL_123")) {
			t.Errorf("图字节含 token")
		}
	}
	cap.mu.Unlock()
	// 去重：第二轮一分不发。
	before := len(cap.methods())
	out2, reminded2, expired2 := s.runExpiryReminders(ctx, false)
	if reminded2 != 0 || expired2 != 0 {
		t.Errorf("第二轮 reminded=%d expired=%d, want 0/0 (out=%v)", reminded2, expired2, out2)
	}
	if got := len(cap.methods()); got != before {
		t.Errorf("第二轮新增 TG 调用 %d 次，methods=%v（同种提醒只发一次）", got-before, cap.methods())
	}
	if got := paidRemindCount(t, pool, `SELECT count(*) FROM subscription_reminders`); got != 4 {
		t.Errorf("第二轮后 subscription_reminders = %d, want 4", got)
	}
}

// ---- 发图失败回落文字版，提醒仍发出（去重记录保留） ----

func TestPaidRemindRunPhotoFailureFallsBack(t *testing.T) {
	pool := paidRemindPool(t)
	ctx := context.Background()
	cap := &paidRemindCapture{failMethods: map[string]bool{"sendPhoto": true}}
	s := paidRemindServer(t, pool, cap)
	paidRemindSetCfg(t, pool, "telegram_bot_token", "TESTTOKEN_SENTINEL_123")
	paidRemindSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	paidRemindSeedUser(t, pool, 1, 930201, "夏夜", nil)
	paidRemindSeedSub(t, pool, 1, 1, time.Now().AddDate(0, 0, 3))
	_, reminded, _ := s.runExpiryReminders(ctx, false)
	if reminded != 1 {
		t.Fatalf("发图失败回落后 reminded = %d, want 1", reminded)
	}
	if got := paidRemindCount(t, pool, `SELECT count(*) FROM subscription_reminders`); got != 1 {
		t.Errorf("回落后 subscription_reminders = %d, want 1（提醒算发出、不撤回）", got)
	}
	texts := cap.messageTexts()
	if len(texts) != 1 {
		t.Fatalf("发图失败应恰好 1 条 TG 文字回落，methods=%v", cap.methods())
	}
	if !strings.Contains(texts[0], "图片版暂时出不来，文字版如下") {
		t.Errorf("文字回落缺降级提示行：%q", texts[0])
	}
	if !strings.Contains(texts[0], "会员还有 2 天到期") {
		t.Errorf("文字回落缺提醒文案：%q", texts[0])
	}
}

// ---- 全渠道失败 → 撤回正式记录＋留退避标记，退避过后可重试 ----

func TestPaidRemindRunAllFailRetractsAndRetries(t *testing.T) {
	pool := paidRemindPool(t)
	ctx := context.Background()
	cap := &paidRemindCapture{failMethods: map[string]bool{"sendPhoto": true, "sendMessage": true}}
	s := paidRemindServer(t, pool, cap)
	paidRemindSetCfg(t, pool, "telegram_bot_token", "TESTTOKEN_SENTINEL_123")
	paidRemindSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	paidRemindSeedUser(t, pool, 1, 930301, "夏夜", nil)
	paidRemindSeedSub(t, pool, 1, 1, time.Now().AddDate(0, 0, 3))
	out, reminded, _ := s.runExpiryReminders(ctx, false)
	if reminded != 0 {
		t.Errorf("全渠道失败 reminded = %d, want 0 (out=%v)", reminded, out)
	}
	if got := paidRemindCount(t, pool,
		`SELECT count(*) FROM subscription_reminders WHERE kind NOT LIKE '%\_failed'`); got != 0 {
		t.Errorf("全渠道失败后正式提醒记录 = %d, want 0（已撤回）", got)
	}
	// 退避窗内修好 Telegram 也不立即重试（防拉黑用户每小时打扰）。
	cap.failMethods = nil
	_, reminded, _ = s.runExpiryReminders(ctx, false)
	if reminded != 0 {
		t.Fatalf("退避窗内 reminded = %d, want 0", reminded)
	}
	// 退避标记老化过 24h 后重试并发出。
	if _, err := pool.Exec(ctx,
		`UPDATE subscription_reminders SET sent_at = sent_at - interval '25 hours'
		 WHERE kind LIKE '%\_failed'`); err != nil {
		t.Fatalf("age marker: %v", err)
	}
	_, reminded, _ = s.runExpiryReminders(ctx, false)
	if reminded != 1 {
		t.Fatalf("重试轮 reminded = %d, want 1", reminded)
	}
	if got := paidRemindCount(t, pool, `SELECT count(*) FROM subscription_reminders`); got != 1 {
		t.Errorf("重试轮 subscription_reminders = %d, want 1（标记已清）", got)
	}
	if got := cap.photoCount(); got != 2 {
		t.Errorf("sendPhoto 尝试 = %d, want 2（失败轮 1 次＋重试轮 1 次）", got)
	}
}

// ---- 卡开关关 → 纯文字（走原有 notify TG 路径，不带图） ----

func TestPaidRemindRunCardDisabledSendsPlainText(t *testing.T) {
	pool := paidRemindPool(t)
	ctx := context.Background()
	cap := &paidRemindCapture{}
	s := paidRemindServer(t, pool, cap)
	paidRemindSetCfg(t, pool, "telegram_bot_token", "TESTTOKEN_SENTINEL_123")
	paidRemindSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	paidRemindSetCfg(t, pool, "paid_bot_card_enabled", "false")
	paidRemindSeedUser(t, pool, 1, 930401, "夏夜", nil)
	paidRemindSeedSub(t, pool, 1, 1, time.Now().AddDate(0, 0, 3))
	_, reminded, _ := s.runExpiryReminders(ctx, false)
	if reminded != 1 {
		t.Fatalf("卡开关关时 reminded = %d, want 1", reminded)
	}
	if got := cap.photoCount(); got != 0 {
		t.Errorf("卡开关关时 sendPhoto = %d, want 0", got)
	}
	texts := cap.messageTexts()
	if len(texts) != 1 {
		t.Fatalf("卡开关关时应恰好 1 条 TG 文字，methods=%v", cap.methods())
	}
	// notify 文字路径：Markdown「*标题*\n\n正文」。
	if !strings.HasPrefix(texts[0], "*⏳ 会员还有 2 天到期*") {
		t.Errorf("卡开关关时应走原有 notify 文字路径，got %q", texts[0])
	}
}

// ---- tg_notify_expiry 关 → 无可用渠道，跳过（不再写站内信） ----

func TestPaidRemindRunExpiryOptOutSkips(t *testing.T) {
	pool := paidRemindPool(t)
	ctx := context.Background()
	cap := &paidRemindCapture{}
	s := paidRemindServer(t, pool, cap)
	paidRemindSetCfg(t, pool, "telegram_bot_token", "TESTTOKEN_SENTINEL_123")
	paidRemindSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	off := false
	paidRemindSeedUser(t, pool, 1, 930501, "夏夜", &off)
	paidRemindSeedSub(t, pool, 1, 1, time.Now().AddDate(0, 0, 3))
	_, reminded, _ := s.runExpiryReminders(ctx, false)
	if reminded != 0 {
		t.Fatalf("tg_notify_expiry 关时 reminded = %d, want 0（站内信通道已退役，无可用渠道）", reminded)
	}
	if got := len(cap.methods()); got != 0 {
		t.Errorf("tg_notify_expiry 关时 TG 调用 = %d, want 0；methods=%v", got, cap.methods())
	}
	if got := paidRemindCount(t, pool, `SELECT count(*) FROM subscription_reminders`); got != 0 {
		t.Errorf("跳过不应占去重记录：subscription_reminders = %d, want 0", got)
	}
}

// ---- 总开关关 → 不带图，走原有 notify 文字路径 ----

func TestPaidRemindRunBotDisabledFallsBackToNotifyText(t *testing.T) {
	pool := paidRemindPool(t)
	ctx := context.Background()
	cap := &paidRemindCapture{}
	s := paidRemindServer(t, pool, cap)
	paidRemindSetCfg(t, pool, "telegram_bot_token", "TESTTOKEN_SENTINEL_123")
	paidRemindSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	paidRemindSetCfg(t, pool, "paid_bot_enabled", "false")
	paidRemindSeedUser(t, pool, 1, 930601, "夏夜", nil)
	paidRemindSeedSub(t, pool, 1, 1, time.Now().AddDate(0, 0, 3))
	_, reminded, _ := s.runExpiryReminders(ctx, false)
	if reminded != 1 {
		t.Fatalf("总开关关时 reminded = %d, want 1", reminded)
	}
	if got := cap.photoCount(); got != 0 {
		t.Errorf("总开关关时 sendPhoto = %d, want 0（新提醒不带图）", got)
	}
	texts := cap.messageTexts()
	if len(texts) != 1 || !strings.HasPrefix(texts[0], "*⏳ 会员还有 2 天到期*") {
		t.Errorf("总开关关时应走原有 notify 文字路径，methods=%v texts=%v", cap.methods(), texts)
	}
}

// ---- 全渠道失败（bot 被拉黑 403）→ 24h 退避，不许每小时重试 ----
// 现场 2026-12-23：1 名已绑 TG 用户拉黑 bot，expired 提醒每小时
// 失败重试（图+文两次 API 调用）、失败计数从不进日志，无限循环。

func TestPaidRemindRunAllFailBacksOff24h(t *testing.T) {
	pool := paidRemindPool(t)
	ctx := context.Background()
	cap := &paidRemindCapture{failMethods: map[string]bool{"sendPhoto": true, "sendMessage": true}}
	s := paidRemindServer(t, pool, cap)
	paidRemindSetCfg(t, pool, "telegram_bot_token", "TESTTOKEN_SENTINEL_123")
	paidRemindSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	paidRemindSeedUser(t, pool, 1, 930701, "夏夜", nil)
	paidRemindSeedSub(t, pool, 1, 1, time.Now().AddDate(0, 0, -1)) // expired
	out, _, expiredNotified := s.runExpiryReminders(ctx, false)
	if expiredNotified != 0 {
		t.Fatalf("全渠道失败 expiredNotified = %d, want 0", expiredNotified)
	}
	if v, _ := out.Get("failed"); v != int64(1) {
		t.Errorf("summary failed = %v, want 1", v)
	}
	// 失败不占正式去重记录，但要留退避标记。
	if got := paidRemindCount(t, pool,
		`SELECT count(*) FROM subscription_reminders WHERE kind = 'expired'`); got != 0 {
		t.Errorf("失败后 expired 记录 = %d, want 0", got)
	}
	if got := paidRemindCount(t, pool,
		`SELECT count(*) FROM subscription_reminders WHERE kind = 'expired_failed'`); got != 1 {
		t.Errorf("失败后 expired_failed 退避标记 = %d, want 1", got)
	}
	// 退避窗内再跑：零 TG 调用，计入 skipped_backoff。
	before := len(cap.methods())
	out2, _, _ := s.runExpiryReminders(ctx, false)
	if got := len(cap.methods()); got != before {
		t.Errorf("退避窗内新增 TG 调用 %d 次，methods=%v（不许每小时重试）",
			got-before, cap.methods())
	}
	if v, _ := out2.Get("skipped_backoff"); v != int64(1) {
		t.Errorf("summary skipped_backoff = %v, want 1", v)
	}
	// 退避标记老化过 24h 且 TG 恢复：重试并发出，标记清掉。
	if _, err := pool.Exec(ctx,
		`UPDATE subscription_reminders SET sent_at = sent_at - interval '25 hours'
		 WHERE kind = 'expired_failed'`); err != nil {
		t.Fatalf("age marker: %v", err)
	}
	cap.failMethods = nil
	_, _, expiredNotified = s.runExpiryReminders(ctx, false)
	if expiredNotified != 1 {
		t.Fatalf("退避过期后 expiredNotified = %d, want 1", expiredNotified)
	}
	if got := paidRemindCount(t, pool,
		`SELECT count(*) FROM subscription_reminders WHERE kind = 'expired'`); got != 1 {
		t.Errorf("重试成功后 expired 记录 = %d, want 1", got)
	}
	if got := paidRemindCount(t, pool,
		`SELECT count(*) FROM subscription_reminders WHERE kind LIKE '%\_failed'`); got != 0 {
		t.Errorf("重试成功后退避标记残留 = %d, want 0", got)
	}
}

// ---- 未绑 TG → 跳过必须带原因计数（不许静默漏发） ----
// 现场 2026-12-23：3 名未绑 TG 用户 1d/expired 被静默跳过，
// summary 只有笼统 skipped，事后无法区分按设计不发与真漏发。

func TestPaidRemindRunUnboundCountsSkipReason(t *testing.T) {
	pool := paidRemindPool(t)
	ctx := context.Background()
	cap := &paidRemindCapture{}
	s := paidRemindServer(t, pool, cap)
	paidRemindSetCfg(t, pool, "telegram_bot_token", "TESTTOKEN_SENTINEL_123")
	paidRemindSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	// telegram_id = 0 在种子里写 0；改成 NULL 模拟未绑定。
	paidRemindSeedUser(t, pool, 1, 0, "夏夜", nil)
	if _, err := pool.Exec(ctx,
		`UPDATE web_users SET telegram_id = NULL WHERE id = 1`); err != nil {
		t.Fatalf("unbind: %v", err)
	}
	paidRemindSeedSub(t, pool, 1, 1, time.Now().AddDate(0, 0, -1)) // expired
	out, _, expiredNotified := s.runExpiryReminders(ctx, false)
	if expiredNotified != 0 {
		t.Fatalf("未绑 TG expiredNotified = %d, want 0", expiredNotified)
	}
	if v, _ := out.Get("skipped_no_channel"); v != int64(1) {
		t.Errorf("summary skipped_no_channel = %v, want 1（跳过须带原因）", v)
	}
	if got := len(cap.methods()); got != 0 {
		t.Errorf("未绑 TG 时 TG 调用 = %d, want 0", got)
	}
}
