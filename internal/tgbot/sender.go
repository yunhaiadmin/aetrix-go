// Package tgbot 是 cedar backend/tg_bot 的 Go 形态（第 6 步 S1 先落
// sender 的 send_message 与 proactive 主动播报；rankpush /
// updatedigest 等推送本体随 S4 收编）。
package tgbot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// APIBase 是 Telegram Bot API 根（测试/对拍可覆盖到本地桩）。
var APIBase = "https://api.telegram.org"

// HTTPClient 发送用 HTTP 客户端（超时 15 秒，对齐 sender._call）。
var HTTPClient = &http.Client{Timeout: 15 * time.Second}

// Sender 是 tg_bot.sender 的 send_message 形态：token 走 bizcfg
// 单一带缓存 reader（对齐 integrations.telegram.token →
// store.get_value）。
type Sender struct {
	cfg *bizcfg.Reader
}

// NewSender 构造 Sender。
func NewSender(cfg *bizcfg.Reader) *Sender { return &Sender{cfg: cfg} }

func (s *Sender) token(ctx context.Context) string {
	if s.cfg == nil {
		return ""
	}
	return strings.TrimSpace(s.cfg.GetString(ctx, "telegram_bot_token", ""))
}

// telegramErrorDescription 从 HTTP 报错体里取 Telegram 的 description。
func telegramErrorDescription(body []byte) string {
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return ""
	}
	if desc, ok := data["description"].(string); ok && desc != "" {
		return desc
	}
	return ""
}

// Call 调 Telegram Bot API（对齐 sender._call）：回 (ok, errText)。
// errText 先脱敏（L-069）：网络错误原样含 token URL，而调用方把 errText
// 原样记日志（announce/digest/playrank/router/scopes 等）。
func (s *Sender) Call(ctx context.Context, method string, payload map[string]any) (bool, string) {
	token := s.token(ctx)
	if token == "" {
		return false, "token 未配置"
	}
	url := fmt.Sprintf("%s/bot%s/%s", APIBase, token, method)
	body, err := json.Marshal(payload)
	if err != nil {
		return false, httpx.RedactBotToken(fmt.Sprintf("网络请求失败: %v", err))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false, httpx.RedactBotToken(fmt.Sprintf("网络请求失败: %v", err))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := HTTPClient.Do(req)
	if err != nil {
		if os.IsTimeout(err) {
			return false, "请求超时"
		}
		return false, httpx.RedactBotToken(fmt.Sprintf("网络请求失败: %v", err))
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		base := fmt.Sprintf("HTTP 状态码错误: %d", resp.StatusCode)
		if desc := telegramErrorDescription(respBody); desc != "" {
			return false, fmt.Sprintf("%s（%s）", base, desc)
		}
		return false, base
	}
	var data map[string]any
	if err := json.Unmarshal(respBody, &data); err != nil {
		return false, "响应解析失败"
	}
	if ok, _ := data["ok"].(bool); !ok {
		desc, _ := data["description"].(string)
		if desc == "" {
			desc = "未知错误"
		}
		return false, fmt.Sprintf("Telegram API 错误: %s", desc)
	}
	return true, ""
}

// SendMessage 对齐 sender.send_message：parse_mode 走全仓统一约定
// （pmField）：nil 回缺省 "HTML"、PMNone 不带字段、显式值原样带；
// reply_markup 为 nil 时不带该字段。
func (s *Sender) SendMessage(ctx context.Context, chatID int64, text string, replyMarkup any, parseMode *string) (bool, string) {
	payload := map[string]any{
		"chat_id": chatID,
		"text":    text,
	}
	pmField(payload, parseMode)
	if replyMarkup != nil {
		payload["reply_markup"] = replyMarkup
	}
	return s.Call(ctx, "sendMessage", payload)
}
