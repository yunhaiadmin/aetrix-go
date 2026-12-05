package tgbot

// L-069 回归：Telegram Bot token 不得进入错误字符串的任何去向——
// PollOnce 返回的 error（进 PollForever 日志与 recordPollError）、
// recordPollError 写入 tg_bot_poller_last_error 的值、BotStatus 经
// /api/admin/tg-bot/status 返回的 last_error、Sender.Call/doCall
// 返回的 errText（多处日志原样记录）。
//
// 假 token 仅用于测试，绝非真实凭证：123456:FAKE-TOKEN-FOR-TEST。
// 真库测试走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

const l069FakeToken = "123456:FAKE-TOKEN-FOR-TEST"

const l069TestSchema = `
	DROP TABLE IF EXISTS web_users;
	DROP TABLE IF EXISTS system_configs;
	CREATE TABLE system_configs (
		key text PRIMARY KEY, value text,
		description text, updated_at timestamp);
	CREATE TABLE web_users (
		id bigserial PRIMARY KEY, telegram_id bigint);`

func l069TestPool(t *testing.T) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, l069TestSchema); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

func l069SetToken(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx,
		`INSERT INTO system_configs (key, value) VALUES ('telegram_bot_token', $1)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		l069FakeToken); err != nil {
		t.Fatalf("seed token: %v", err)
	}
}

// (a) PollOnce 网络失败返回的 error 不含 token。
func TestL069PollOnceNetworkErrorRedactsToken(t *testing.T) {
	oldBase := APIBase
	APIBase = "http://127.0.0.1:1"
	t.Cleanup(func() { APIBase = oldBase })

	b := &Bot{}
	_, err := b.PollOnce(context.Background(), l069FakeToken, 0, 30)
	if err == nil {
		t.Fatal("PollOnce against closed port should fail")
	}
	if strings.Contains(err.Error(), l069FakeToken) {
		t.Fatalf("PollOnce error leaks token: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "<redacted>") {
		t.Fatalf("PollOnce error lost the URL shape: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "getUpdates") {
		t.Fatalf("PollOnce error lost diagnosable context: %q", err.Error())
	}
}

// (b) recordPollError 写入的 last_error 不含 token。
func TestL069RecordPollErrorRedactsToken(t *testing.T) {
	pool := l069TestPool(t)
	ctx := context.Background()
	b := &Bot{Pool: pool, Cfg: bizcfg.New(pool)}

	rawErr := errors.New(`Get "https://api.telegram.org/bot` + l069FakeToken +
		`/getUpdates?offset=0&timeout=30": read: connection reset by peer`)
	b.recordPollError(ctx, rawErr)

	var stored string
	if err := pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = 'tg_bot_poller_last_error'`,
	).Scan(&stored); err != nil {
		t.Fatalf("read last_error: %v", err)
	}
	if strings.Contains(stored, l069FakeToken) {
		t.Fatalf("last_error leaks token: %q", stored)
	}
	if !strings.Contains(stored, "<redacted>") {
		t.Fatalf("last_error lost the URL shape: %q", stored)
	}
}

// (c) BotStatus 的 last_error 不含 token。
func TestL069BotStatusLastErrorRedactsToken(t *testing.T) {
	pool := l069TestPool(t)
	ctx := context.Background()
	b := &Bot{Pool: pool, Cfg: bizcfg.New(pool)}

	rawErr := errors.New(`Get "https://api.telegram.org/bot` + l069FakeToken +
		`/getUpdates?offset=0&timeout=30": read: connection reset by peer`)
	b.recordPollError(ctx, rawErr)

	status := b.BotStatus(ctx)
	lastErr, _ := status["last_error"].(string)
	if strings.Contains(lastErr, l069FakeToken) {
		t.Fatalf("BotStatus last_error leaks token: %q", lastErr)
	}
	if !strings.Contains(lastErr, "<redacted>") {
		t.Fatalf("BotStatus last_error lost the URL shape: %q", lastErr)
	}
}

// (附) Sender.Call 网络失败返回的 errText 不含 token（errText 被
// announce/digest/playrank/router/scopes 等多处日志原样记录）。
func TestL069SenderCallNetworkErrorRedactsToken(t *testing.T) {
	pool := l069TestPool(t)
	l069SetToken(t, pool)
	oldBase := APIBase
	APIBase = "http://127.0.0.1:1"
	t.Cleanup(func() { APIBase = oldBase })

	s := NewSender(bizcfg.New(pool))
	ok, errText := s.Call(context.Background(), "sendMessage",
		map[string]any{"chat_id": 1, "text": "x"})
	if ok {
		t.Fatal("Call against closed port should fail")
	}
	if strings.Contains(errText, l069FakeToken) {
		t.Fatalf("Call errText leaks token: %q", errText)
	}
	if !strings.Contains(errText, "<redacted>") {
		t.Fatalf("Call errText lost the URL shape: %q", errText)
	}
}
