package biz

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 找回密码日志口径三项回归（查因：90 天 59 次申请 0 成功不是邮件链路坏了，
// 是日志与事件口径在谎报/丢信号）：
//   1. deliverEmail 发信失败记日志（渠道＋脱敏原因）；渠道未配置也记一条。
//   2. 「重置邮件已申请」成功事件只在 sendResetEmail 成功后记；发信失败无成功事件。
//   3. IP 限流（5/小时）被拒记一条脱敏事件（不记标识符原文）。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip，与仓内其他 DB 测试同口径）。

const pwdresetLogScopeSchema = `
	DROP TABLE IF EXISTS login_logs;
	DROP TABLE IF EXISTS password_reset_tokens;
	DROP TABLE IF EXISTS web_users;
	DROP TABLE IF EXISTS system_configs;
	CREATE TABLE system_configs (key text PRIMARY KEY, value text);
	CREATE TABLE web_users (
		id bigserial PRIMARY KEY, username text, is_active boolean, is_staff boolean,
		admin_role text, token_version bigint, telegram_id bigint, tg_notify_seek boolean,
		email text, password_hash text, public_id text, parent_user_id bigint,
		emby_username text, register_channel text, created_at timestamp, last_login_at timestamp);
	CREATE TABLE password_reset_tokens (
		id bigserial PRIMARY KEY, user_id bigint NOT NULL, token_hash text NOT NULL,
		created_at timestamp, expires_at timestamp, used_at timestamp, request_ip text);
	CREATE TABLE login_logs (
		id bigserial PRIMARY KEY, user_id bigint, username text, ip text, user_agent text,
		success boolean, reason text, detail text, region text, created_at timestamp);`

func pwdresetTestServer(t *testing.T, pool *pgxpool.Pool, log *slog.Logger) *Server {
	t.Helper()
	if log == nil {
		log = slog.Default()
	}
	return &Server{pool: pool, log: log, cfg: bizcfg.New(pool), limiter: webauth.NewSlidingLimiter()}
}

func pwdresetTestRequest(t *testing.T, identifier, remoteAddr string) *http.Request {
	t.Helper()
	body := `{"identifier":` + strconv.Quote(identifier) + `}`
	r := httptest.NewRequest(http.MethodPost, "/api/auth/password-reset/request", strings.NewReader(body))
	r.RemoteAddr = remoteAddr
	r.Header.Set("Content-Type", "application/json")
	return r
}

// closedLoopbackPort 返回一个已关闭的本地端口：向它拨号必定 connection refused。
func closedLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func pwdresetSMTPConfig(port int) string {
	return fmt.Sprintf(`
		INSERT INTO system_configs (key, value) VALUES
		('site_url','https://www.aetrix.love'),
		('email_enabled','true'),('email_provider','smtp'),
		('email_smtp_host','127.0.0.1'),('email_smtp_port','%d'),
		('email_smtp_user','test@example.com');`, port)
}

func TestDeliverEmailFailureLogsChannelAndReason(t *testing.T) {
	pool := auditNullScanPool(t, pwdresetLogScopeSchema+pwdresetSMTPConfig(closedLoopbackPort(t)))
	var buf bytes.Buffer
	s := pwdresetTestServer(t, pool, slog.New(slog.NewTextHandler(&buf, nil)))
	if ok := s.deliverEmail(context.Background(), "user@example.com", "t", "c"); ok {
		t.Fatalf("deliverEmail = true, want false（无监听端口，拨号应失败）")
	}
	out := buf.String()
	if !strings.Contains(out, "deliverEmail failed") {
		t.Errorf("未记失败日志（旧代码 ok, _ 丢弃即在此复现）：%q", out)
	}
	if !strings.Contains(out, "channel=smtp") {
		t.Errorf("日志缺渠道：%q", out)
	}
	if !strings.Contains(out, "connection refused") {
		t.Errorf("日志缺失败原因：%q", out)
	}
	if strings.Contains(out, "user@example.com") {
		t.Errorf("日志泄露收件邮箱全文：%q", out)
	}
}

func TestDeliverEmailNoChannelLogs(t *testing.T) {
	pool := auditNullScanPool(t, pwdresetLogScopeSchema+`
		INSERT INTO system_configs (key, value) VALUES ('email_enabled','false');`)
	var buf bytes.Buffer
	s := pwdresetTestServer(t, pool, slog.New(slog.NewTextHandler(&buf, nil)))
	if ok := s.deliverEmail(context.Background(), "user@example.com", "t", "c"); ok {
		t.Fatalf("deliverEmail = true, want false（未启用邮件渠道）")
	}
	if !strings.Contains(buf.String(), "channel=none") {
		t.Errorf("渠道未配置时未记日志：%q", buf.String())
	}
}

func TestPasswordResetRequestNoSuccessEventWhenSendFails(t *testing.T) {
	port := closedLoopbackPort(t)
	pool := auditNullScanPool(t, pwdresetLogScopeSchema+pwdresetSMTPConfig(port)+`
		INSERT INTO web_users (username, email, is_active, is_staff, token_version, tg_notify_seek, admin_role, created_at)
		VALUES ('alice','alice@example.com', true, false, 0, false, '', now());`)
	s := pwdresetTestServer(t, pool, nil)
	rec := httptest.NewRecorder()
	s.hPasswordResetRequest(rec, pwdresetTestRequest(t, "alice", "203.0.113.7:1234"), nil)
	if rec.Code != 500 {
		t.Fatalf("code = %d, want 500（发信失败应 500）", rec.Code)
	}
	ctx := context.Background()
	var tokens int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM password_reset_tokens`).Scan(&tokens); err != nil {
		t.Fatalf("count tokens: %v", err)
	}
	if tokens != 1 {
		t.Fatalf("password_reset_tokens 行数 = %d, want 1（应走到发信那步才失败）", tokens)
	}
	var n int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM login_logs
		 WHERE reason='password_reset_request' AND success AND detail='重置邮件已申请'`).Scan(&n); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if n != 0 {
		t.Errorf("发信失败仍记了成功事件（旧代码先记事件即在此复现）: n=%d", n)
	}
}

func TestPasswordResetRequestIPLimitRecordsEvent(t *testing.T) {
	pool := auditNullScanPool(t, pwdresetLogScopeSchema)
	s := pwdresetTestServer(t, pool, nil)
	ip := "203.0.113.9:1234"
	var code int
	for i := 0; i < 6; i++ {
		rec := httptest.NewRecorder()
		s.hPasswordResetRequest(rec, pwdresetTestRequest(t, "whoever@example.com", ip), nil)
		code = rec.Code
	}
	if code != 429 {
		t.Fatalf("第 6 次 code = %d, want 429（IP 5/小时）", code)
	}
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM login_logs
		 WHERE reason='password_reset_request' AND success=false AND detail='IP 维度限流，未发送'`).Scan(&n); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if n != 1 {
		t.Errorf("IP 限流事件行数 = %d, want 1（旧代码不记事件即在此复现）", n)
	}
	var leaked int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM login_logs WHERE detail='IP 维度限流，未发送' AND username <> ''`).Scan(&leaked); err != nil {
		t.Fatalf("count leaked: %v", err)
	}
	if leaked != 0 {
		t.Errorf("IP 限流事件记了标识符原文 %d 行", leaked)
	}
}
