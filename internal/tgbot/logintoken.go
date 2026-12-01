// logintoken.go 对齐 tg_bot/login_token.py：一键免密登录一次性
// token（Redis 优先＋内存兜底、每小时 10 次限流、GETDEL 原子
// 消费、审计只记前 6 位）与登录 URL 构建（Python login_token
// 形态 {site_url}/tg-login?token=）。
//
// Redis 客户端为本包最小 RESP 实现（与 biz 包 tg.go 的既有做法
// 同形态，各包一份副本的收敛债登记 §16）：REDIS_URL 未配置时
// 恒走内存兜底（对齐 Python redis_client 为 None 的形态）。
package tgbot

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LoginTokenTTL / LoginTokenRatePerHour 对齐 login_token 常量。
const (
	LoginTokenTTL         = 600
	LoginTokenRatePerHour = 10
)

// ---- 最小 RESP 客户端 ----

type loginRedis struct {
	addr string
	pass string
	db   int
}

func loginRedisFromEnv() *loginRedis {
	raw := strings.TrimSpace(os.Getenv("REDIS_URL"))
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		port = "6379"
	}
	c := &loginRedis{addr: net.JoinHostPort(host, port)}
	if u.User != nil {
		if pw, ok := u.User.Password(); ok {
			c.pass = pw
		}
	}
	if p := strings.Trim(u.Path, "/"); p != "" {
		if n, err := strconv.Atoi(p); err == nil {
			c.db = n
		}
	}
	return c
}

var errLoginRedisNil = errors.New("redis: nil reply")

func (c *loginRedis) do(args ...string) (any, error) {
	conn, err := net.DialTimeout("tcp", c.addr, time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if c.pass != "" {
		if _, err := c.roundTrip(conn, "AUTH", c.pass); err != nil {
			return nil, err
		}
	}
	if c.db != 0 {
		if _, err := c.roundTrip(conn, "SELECT", strconv.Itoa(c.db)); err != nil {
			return nil, err
		}
	}
	return c.roundTrip(conn, args...)
}

func (c *loginRedis) roundTrip(conn net.Conn, args ...string) (any, error) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&sb, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := io.WriteString(conn, sb.String()); err != nil {
		return nil, err
	}
	return readLoginRESP(bufio.NewReader(conn))
}

func readLoginRESP(r *bufio.Reader) (any, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil, errors.New("redis: empty reply")
	}
	switch line[0] {
	case '+':
		return line[1:], nil
	case '-':
		return nil, errors.New("redis: " + line[1:])
	case ':':
		return strconv.ParseInt(line[1:], 10, 64)
	case '$':
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, errLoginRedisNil
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		return string(buf[:n]), nil
	case '*':
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, errLoginRedisNil
		}
		out := make([]any, 0, n)
		for i := 0; i < n; i++ {
			v, err := readLoginRESP(r)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	return nil, errors.New("redis: unexpected reply")
}

// ---- 内存兜底状态 ----

type memLoginToken struct {
	payload   map[string]any
	expiresAt float64
}

var (
	loginMemMu     sync.Mutex
	loginMemTokens = map[string]memLoginToken{}
	loginMemRate   = map[int64][]float64{}
)

func nowUnixFloat() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// allowLoginCreate 对齐 login_token._allow_create。
func (b *Bot) allowLoginCreate(userID int64) bool {
	if client := loginRedisFromEnv(); client != nil {
		key := fmt.Sprintf("tg_login_token_rate:%d", userID)
		count, err := client.do("INCR", key)
		if err == nil {
			if n, ok := count.(int64); ok {
				if n == 1 {
					_, _ = client.do("EXPIRE", key, "3600")
				}
				return n <= LoginTokenRatePerHour
			}
		} else {
			b.log().Warn("tg_login_token Redis 计数失败，回退内存限流", "error", err)
		}
	}
	now := nowUnixFloat()
	loginMemMu.Lock()
	defer loginMemMu.Unlock()
	window := loginMemRate[userID]
	kept := window[:0]
	for _, ts := range window {
		if now-ts < 3600 {
			kept = append(kept, ts)
		}
	}
	window = kept
	if len(window) >= LoginTokenRatePerHour {
		loginMemRate[userID] = window
		return false
	}
	loginMemRate[userID] = append(window, now)
	return true
}

// CreateLoginToken 对齐 login_token.create_login_token：失败回空串。
func (b *Bot) CreateLoginToken(userID int64, telegramID int64) string {
	defer func() { _ = recover() }()
	if !b.allowLoginCreate(userID) {
		b.log().Info("tg_login_token 限流触发", "user_id", userID)
		return ""
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		b.log().Error("tg_login_token 创建失败", "error", err)
		return ""
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	payload := map[string]any{
		"user_id":     userID,
		"telegram_id": telegramID,
		"created_at":  nowUnixFloat(),
	}
	payloadJSON, _ := marshalJSON(payload)
	stored := false
	if client := loginRedisFromEnv(); client != nil {
		if _, err := client.do("SETEX", "tg_login_token:"+token,
			strconv.Itoa(LoginTokenTTL), string(payloadJSON)); err == nil {
			stored = true
		} else {
			b.log().Warn("tg_login_token Redis 写入失败，回退内存存储", "error", err)
		}
	}
	if !stored {
		loginMemMu.Lock()
		loginMemTokens[token] = memLoginToken{
			payload: payload, expiresAt: nowUnixFloat() + LoginTokenTTL,
		}
		loginMemMu.Unlock()
		if loginRedisFromEnv() == nil {
			b.log().Warn("Redis 不可用，tg_login_token 使用内存存储")
		}
	}
	prefix := token
	if len(prefix) > 6 {
		prefix = prefix[:6]
	}
	b.log().Info("tg_login_token 创建",
		"user_id", userID, "telegram_id", telegramID, "token", prefix)
	return token
}

// ConsumeLoginToken 对齐 login_token.consume_login_token（取删）。
func (b *Bot) ConsumeLoginToken(token string) map[string]any {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil
	}
	if client := loginRedisFromEnv(); client != nil {
		raw, err := client.do("GETDEL", "tg_login_token:"+token)
		if err != nil && errors.Is(err, errLoginRedisNil) {
			return nil
		}
		if err != nil {
			// GETDEL 不被服务端支持等情形回落 GET+DEL（对齐
			// Python hasattr(getdel) 分支的等价面）。
			rawGet, gerr := client.do("GET", "tg_login_token:"+token)
			if gerr == nil {
				if s, ok := rawGet.(string); ok {
					_, _ = client.do("DEL", "tg_login_token:"+token)
					raw = s
					err = nil
				}
			}
		}
		if err == nil {
			if s, ok := raw.(string); ok {
				var payload map[string]any
				if jerr := json.Unmarshal([]byte(s), &payload); jerr == nil {
					return payload
				}
				return nil
			}
			if raw == nil {
				return nil
			}
		} else {
			b.log().Warn("tg_login_token Redis 读取失败，回退内存", "error", err)
		}
	}
	loginMemMu.Lock()
	item, ok := loginMemTokens[token]
	if ok {
		delete(loginMemTokens, token)
	}
	loginMemMu.Unlock()
	if !ok {
		return nil
	}
	if nowUnixFloat() > item.expiresAt {
		return nil
	}
	return item.payload
}

// BuildLoginURL 对齐 login_token.build_login_url：
// {site_url 或 site_base_url}/tg-login?token=…；缺址/限流回空串。
func (b *Bot) BuildLoginURL(ctx context.Context, user *BotUser) string {
	base := b.GetCfg(ctx, "site_url", "")
	if base == "" {
		base = b.GetCfg(ctx, "site_base_url", "")
	}
	base = strings.TrimRight(base, "/")
	if base == "" {
		b.log().Warn("tg_login_url 未生成：站点地址 site_url 未配置，机器人免密登录入口将不展示",
			"user_id", user.ID)
		return ""
	}
	var tgID int64
	if user.TelegramID != nil {
		tgID = *user.TelegramID
	}
	token := b.CreateLoginToken(user.ID, tgID)
	if token == "" {
		return ""
	}
	return fmt.Sprintf("%s/tg-login?token=%s", base, token)
}
