package tgbot

// 回归：Sender.SendMessage 的 parse_mode 必须走全仓统一约定（pmField，
// 对齐 Python sender.send_message 的默认参数 "HTML" 与显式 None）：
//   - parseMode == nil（调用方没传）→ 缺省带 parse_mode="HTML"；
//   - parseMode == PMNone（显式 None）→ 不带 parse_mode 字段；
//   - 显式值 → 原样带。
//
// 事故：seeksvc 的求片管理员通知（mediaseek.go）文本含 <b>/<code> 标签、
// 调用时 parseMode 传 nil，旧实现 nil 即不带字段，Telegram 把标签当
// 普通文字原样显示（2026-12-06 用户截图：通知里 <b> 标签全露）。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与 l069 测试同口径。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// captureTGServer 记录每次请求体并回 ok。
type captureTGServer struct {
	mu     sync.Mutex
	bodies []map[string]any
}

func (c *captureTGServer) handler(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	c.mu.Lock()
	c.bodies = append(c.bodies, body)
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
}

func (c *captureTGServer) last(t *testing.T) map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.bodies) == 0 {
		t.Fatal("no request captured")
	}
	return c.bodies[len(c.bodies)-1]
}

// TestSendMessagePayloadParseModeConvention 是不需要真库的约定守卫
// （CI 无 MB_TEST_DATABASE_URL 时也跑）：sendMessagePayload 是
// SendMessageFull/Ex 的载荷构造点，与 SendMessage 共用 pmField 约定。
func TestSendMessagePayloadParseModeConvention(t *testing.T) {
	// nil → 缺省 HTML。
	body := sendMessagePayload(int64(1), "<b>x</b>", nil, nil, nil)
	if got, _ := body["parse_mode"].(string); got != "HTML" {
		t.Fatalf("nil pm: parse_mode = %q, want \"HTML\"", got)
	}
	// PMNone → 不带字段。
	body = sendMessagePayload(int64(1), "x", nil, PMNone, nil)
	if _, present := body["parse_mode"]; present {
		t.Fatalf("PMNone: parse_mode present (%v), want absent", body["parse_mode"])
	}
	// 显式值 → 原样带。
	mdv := "MarkdownV2"
	body = sendMessagePayload(int64(1), "x", nil, &mdv, nil)
	if got, _ := body["parse_mode"].(string); got != "MarkdownV2" {
		t.Fatalf("explicit pm: parse_mode = %q, want \"MarkdownV2\"", got)
	}
}

func TestSendMessageParseModeConvention(t *testing.T) {
	pool := l069TestPool(t)
	l069SetToken(t, pool)

	capSrv := &captureTGServer{}
	srv := httptest.NewServer(http.HandlerFunc(capSrv.handler))
	t.Cleanup(srv.Close)

	oldBase := APIBase
	APIBase = srv.URL
	t.Cleanup(func() { APIBase = oldBase })

	s := NewSender(bizcfg.New(pool))
	ctx := context.Background()

	// 1) nil → 缺省 HTML（求片通知的实际坏法）。
	ok, reason := s.SendMessage(ctx, 424242, "▎<b>新的求片请求</b>", nil, nil)
	if !ok {
		t.Fatalf("SendMessage nil parseMode failed: %s", reason)
	}
	body := capSrv.last(t)
	if got, _ := body["parse_mode"].(string); got != "HTML" {
		t.Fatalf("nil parseMode: parse_mode = %q, want \"HTML\" (body=%v)", got, body)
	}

	// 2) PMNone（显式 None）→ 不带字段。
	ok, reason = s.SendMessage(ctx, 424242, "plain text", nil, PMNone)
	if !ok {
		t.Fatalf("SendMessage PMNone failed: %s", reason)
	}
	body = capSrv.last(t)
	if _, present := body["parse_mode"]; present {
		t.Fatalf("PMNone: parse_mode present (%v), want absent (body=%v)", body["parse_mode"], body)
	}

	// 3) 显式值 → 原样带。
	mdv := "MarkdownV2"
	ok, reason = s.SendMessage(ctx, 424242, "*hi*", nil, &mdv)
	if !ok {
		t.Fatalf("SendMessage explicit parseMode failed: %s", reason)
	}
	body = capSrv.last(t)
	if got, _ := body["parse_mode"].(string); got != "MarkdownV2" {
		t.Fatalf("explicit parseMode: parse_mode = %q, want \"MarkdownV2\"", got)
	}
}
