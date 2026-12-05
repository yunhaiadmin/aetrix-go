package biz

// L-069 回归：Telegram Bot token 不得经绑定流程或管理端测试接口
// 泄露给普通用户/管理员——
// (d) verifyBind 网络失败时 hTgVerify 以 HTTP 400 detail 原文返回
//     tgBindErr，错误里不得含 token；
// (e) botUsername 的 getMe 失败 Warn 日志不得含 token；
// (f) capTestTelegram（管理端「测试 Bot」）返回的 message 不得含 token。
//
// 假 token 仅用于测试，绝非真实凭证：123456:FAKE-TOKEN-FOR-TEST。
// 真库测试走 MB_TEST_DATABASE_URL 门控（未设自动 skip）。

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

const l069FakeToken = "123456:FAKE-TOKEN-FOR-TEST"

const l069TestSchema = `
	DROP TABLE IF EXISTS tg_bind_codes;
	DROP TABLE IF EXISTS web_users;
	DROP TABLE IF EXISTS system_configs;
	CREATE TABLE system_configs (
		key text PRIMARY KEY, value text,
		description text, updated_at timestamp);
	CREATE TABLE web_users (
		id bigint PRIMARY KEY, telegram_id bigint);
	CREATE TABLE tg_bind_codes (
		id bigserial PRIMARY KEY, user_id bigint, code text,
		fail_count int, used_at timestamp,
		expires_at timestamp, created_at timestamp);`

func l069TestServer(t *testing.T, logBuf *bytes.Buffer) (*Server, *pgxpool.Pool) {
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
	if _, err := pool.Exec(ctx,
		`INSERT INTO system_configs (key, value) VALUES ('telegram_bot_token', $1)`,
		l069FakeToken); err != nil {
		t.Fatalf("seed token: %v", err)
	}
	var log *slog.Logger
	if logBuf != nil {
		log = slog.New(slog.NewJSONHandler(logBuf, nil))
	} else {
		log = slog.Default()
	}
	s := &Server{pool: pool, cfg: bizcfg.New(pool), log: log}
	return s, pool
}

func l069ClosedAPIBase(t *testing.T) {
	t.Helper()
	old := tgAPIBase
	tgAPIBase = "http://127.0.0.1:1"
	t.Cleanup(func() { tgAPIBase = old })
}

// (d) verifyBind 网络失败的错误 detail 不含 token。
func TestL069VerifyBindNetworkErrorRedactsToken(t *testing.T) {
	s, _ := l069TestServer(t, nil)
	l069ClosedAPIBase(t)

	user := &fullUser{webUser: webUser{ID: 1}}
	_, err := s.verifyBind(context.Background(), user)
	if err == nil {
		t.Fatal("verifyBind against closed port should fail")
	}
	if !errors.Is(err, errTgBind) {
		t.Fatalf("err = %v, want tg bind error", err)
	}
	// hTgVerify 原样返回的 detail 形态。
	detail := strings.TrimPrefix(err.Error(), "tg bind: ")
	if strings.Contains(detail, l069FakeToken) {
		t.Fatalf("verifyBind detail leaks token: %q", detail)
	}
	if !strings.Contains(detail, "<redacted>") {
		t.Fatalf("verifyBind detail lost the URL shape: %q", detail)
	}
	if !strings.Contains(detail, "Telegram 不可达") {
		t.Fatalf("verifyBind detail lost diagnosable context: %q", detail)
	}
}

// (e) botUsername 的 getMe 失败日志不含 token。
func TestL069BotUsernameGetMeFailureRedactsToken(t *testing.T) {
	var buf bytes.Buffer
	s, _ := l069TestServer(t, &buf)
	l069ClosedAPIBase(t)

	if got := s.botUsername(context.Background()); got != "" {
		t.Fatalf("botUsername = %q, want empty on network failure", got)
	}
	if strings.Contains(buf.String(), l069FakeToken) {
		t.Fatalf("botUsername log leaks token: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "<redacted>") {
		t.Fatalf("botUsername log lost the URL shape: %q", buf.String())
	}
}

// (f) capTestTelegram 网络失败返回的 message 不含 token。
func TestL069CapTestTelegramNetworkErrorRedactsToken(t *testing.T) {
	s, _ := l069TestServer(t, nil)
	t.Setenv("TG_API_BASE", "http://127.0.0.1:1")

	res := s.capTestTelegram(context.Background(), newPyObj())
	msg, _ := res.Vals["message"].(string)
	if strings.Contains(msg, l069FakeToken) {
		t.Fatalf("capTestTelegram message leaks token: %q", msg)
	}
	if !strings.Contains(msg, "<redacted>") {
		t.Fatalf("capTestTelegram message lost the URL shape: %q", msg)
	}
	if !strings.Contains(msg, "Telegram 不可达") {
		t.Fatalf("capTestTelegram message lost diagnosable context: %q", msg)
	}
}
