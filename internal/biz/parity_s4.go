package biz

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/notify"
)

func notifySendOptions(channels []string, messageType string, data map[string]any) notify.SendOptions {
	return notify.SendOptions{Channels: channels, MessageType: messageType, Data: data}
}

// S4 对拍内省端点（BIZ_PARITY=1 时登记，与 py_s4_harness 的
// /__parity/s4/* 同形）：通知中枢发送面、tg_bot 分发/poller 有
// 界循环、三 tick、入库播报、公告与登录令牌——均为函数级动作
// （无生产 HTTP 入口或入口在 S5），driver 以同一 JSON 驱动双
// 侧，比对返回值 + 假 TG/seek.li/SMTP 捕获 + DB 终态。

type s4Body map[string]any

func decodeS4Body(r *http.Request) s4Body {
	defer r.Body.Close()
	var body s4Body
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return s4Body{}
	}
	return body
}

func s4Str(body s4Body, key string) string {
	if v, ok := body[key].(string); ok {
		return v
	}
	return ""
}

func s4Int(body s4Body, key string) int64 {
	if v, ok := body[key].(float64); ok {
		return int64(v)
	}
	return 0
}

func s4StrList(body s4Body, key string) []string {
	raw, ok := body[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func s4Now(body s4Body) time.Time {
	raw := s4Str(body, "now")
	if raw == "" {
		return time.Now()
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04:05", raw, time.Local); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t
	}
	return time.Now()
}

func writeS4(w http.ResponseWriter, fields map[string]any) {
	out := newPyObj()
	for k, v := range fields {
		out.Set(k, v)
	}
	writeJSON(w, 200, out)
}

func (s *Server) parityS4NotifySend(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body := decodeS4Body(r)
	var channels []string
	if _, present := body["channels"]; present {
		channels = s4StrList(body, "channels")
	}
	var data map[string]any
	if d, ok := body["data"].(map[string]any); ok {
		data = d
	}
	s.notify.ReloadChannels(ctx)
	results := s.notify.Send(ctx, s4Int(body, "user_id"),
		s4Str(body, "title"), s4Str(body, "content"), notifySendOptions(channels, s4Str(body, "message_type"), data))
	writeS4(w, map[string]any{"results": results})
}

func (s *Server) parityS4NotifySendRich(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body := decodeS4Body(r)
	title := s4Str(body, "title")
	if title == "" {
		title = "通知"
	}
	s.notify.ReloadChannels(ctx)
	ok, errStr := s.notify.SendRichToChat(ctx, s4Int(body, "chat_id"),
		s4Str(body, "text"), s4StrList(body, "photos"), title)
	writeS4(w, map[string]any{"ok": ok, "error": errOrNil(errStr)})
}

func (s *Server) parityS4EmailDeliver(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body := decodeS4Body(r)
	s.notify.ReloadChannels(ctx)
	ok, errStr := s.notify.DeliverEmail(ctx, s4Str(body, "to"),
		s4Str(body, "title"), s4Str(body, "content"))
	writeS4(w, map[string]any{"ok": ok, "error": errOrNil(errStr)})
}

func (s *Server) parityS4TGDispatch(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body := decodeS4Body(r)
	update, _ := body["update"].(map[string]any)
	if update == nil {
		update = map[string]any{}
	}
	s.bot.Dispatch(ctx, update)
	writeS4(w, map[string]any{"ok": true})
}

func (s *Server) parityS4PollerLoop(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	offset, errStr := s.bot.ParityPollLoop(ctx)
	writeS4(w, map[string]any{"offset": offset, "error": errOrNil(errStr)})
}

func (s *Server) parityS4Tick(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body := decodeS4Body(r)
	now := s4Now(body)
	var actions []string
	switch s4Str(body, "kind") {
	case "rankpush":
		actions = s.bot.RankpushTick(ctx, now)
	case "playrank":
		actions = s.bot.PlayrankTick(ctx, now)
	case "digest":
		actions = s.bot.DigestTick(ctx, now)
	}
	if actions == nil {
		actions = []string{}
	}
	writeS4(w, map[string]any{"actions": actions})
}

func (s *Server) parityS4DigestPreview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body := decodeS4Body(r)
	text := s.bot.PreviewDigestText(ctx, s4Now(body))
	writeS4(w, map[string]any{"text": text})
}

func (s *Server) parityS4NewMedia(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body := decodeS4Body(r)
	var started *time.Time
	if raw := s4Str(body, "started_at"); raw != "" {
		if t, err := time.ParseInLocation("2006-01-02T15:04:05", raw, time.Local); err == nil {
			started = &t
		}
	}
	s.notify.NotifyNewMediaSync(ctx, s4Int(body, "library_id"),
		s4Str(body, "library_name"), started)
	writeS4(w, map[string]any{"ok": true})
}

func (s *Server) parityS4Announce(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body := decodeS4Body(r)
	ok := s.bot.SendAnnouncementToTGGroup(ctx, s4Str(body, "title"), s4Str(body, "content"))
	writeS4(w, map[string]any{"sent": ok})
}

func (s *Server) parityS4LoginToken(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	body := decodeS4Body(r)
	token := s.bot.CreateLoginToken(s4Int(body, "user_id"), s4Int(body, "telegram_id"))
	created := token != ""
	var first any
	var second any
	if created {
		first = s.bot.ConsumeLoginToken(token)
		second = s.bot.ConsumeLoginToken(token)
	}
	writeS4(w, map[string]any{
		"created": created, "first": first, "second": second,
	})
}

func (s *Server) parityS4BotStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	writeS4(w, map[string]any{"status": s.bot.BotStatus(ctx)})
}

func errOrNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}
