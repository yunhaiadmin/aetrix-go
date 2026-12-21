package biz

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件是 tg_bot/login_token.py（一次性 TG 登录令牌，Redis
// 优先 + 内存兜底）、tg_bind.py 服务层与 api/tg_bind.py 端点
// （A7）。Redis 走最小 RESP 客户端：REDIS_ENABLED != true 时
// 恒走内存（与 Python redis_client 为 None 同口径）；命令失败
// 时逐操作回退内存（熔断器差异见规格 §14）。

// ---- 最小 RESP 客户端 ----

type redisClient struct {
	addr string
	pass string
	db   int
}

func redisFromEnv() *redisClient {
	if strings.ToLower(strings.TrimSpace(os.Getenv("REDIS_ENABLED"))) != "true" {
		return nil
	}
	raw := strings.TrimSpace(os.Getenv("REDIS_URL"))
	if raw == "" {
		raw = "redis://localhost:6379/0"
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
	c := &redisClient{addr: net.JoinHostPort(host, port)}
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

var errRedisNil = errors.New("redis: nil reply")

func (c *redisClient) do(args ...string) (any, error) {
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

func (c *redisClient) roundTrip(conn net.Conn, args ...string) (any, error) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&sb, "$%d\r\n%s\r\n", len(a), a)
	}
	if _, err := io.WriteString(conn, sb.String()); err != nil {
		return nil, err
	}
	return readRESP(bufio.NewReader(conn))
}

func readRESP(r *bufio.Reader) (any, error) {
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
		n, err := strconv.ParseInt(line[1:], 10, 64)
		if err != nil {
			return nil, err
		}
		return n, nil
	case '$':
		n, err := strconv.Atoi(line[1:])
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, errRedisNil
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
			return nil, errRedisNil
		}
		out := make([]any, 0, n)
		for i := 0; i < n; i++ {
			v, err := readRESP(r)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	}
	return nil, fmt.Errorf("redis: unexpected reply %q", line[:1])
}

// ---- login_token ----

const (
	loginTokenTTL      = 600
	loginTokenRateHour = 10
)

var (
	memTokensMu sync.Mutex
	memTokens   = map[string]memTokenEntry{}
	memRate     = map[int64][]time.Time{}
)

type memTokenEntry struct {
	payload map[string]any
	expires time.Time
}

// 内存兜底缓存的容量上限（审计 M-2）：过期条目先清，仍满则淘汰最
// 早过期的条目/最久无新请求的限流键。
const (
	memTokensMaxEntries = 10000
	memRateMaxKeys      = 10000
)

// pruneMemTokensLocked 清理过期一次性 token 并封顶；调用方持 memTokensMu。
func pruneMemTokensLocked(now time.Time) {
	for tok, e := range memTokens {
		if now.After(e.expires) {
			delete(memTokens, tok)
		}
	}
	for len(memTokens) >= memTokensMaxEntries {
		var oldestTok string
		var oldest time.Time
		first := true
		for tok, e := range memTokens {
			if first || e.expires.Before(oldest) {
				oldestTok, oldest, first = tok, e.expires, false
			}
		}
		if oldestTok == "" {
			break
		}
		delete(memTokens, oldestTok)
	}
}

// pruneMemRateLocked 清理一小时前陈旧的限流时间戳/用户键并封顶；
// 调用方持 memTokensMu。
func pruneMemRateLocked(now time.Time) {
	for uid, stamps := range memRate {
		kept := stamps[:0]
		for _, ts := range stamps {
			if now.Sub(ts) < time.Hour {
				kept = append(kept, ts)
			}
		}
		if len(kept) == 0 {
			delete(memRate, uid)
		} else {
			memRate[uid] = kept
		}
	}
	for len(memRate) >= memRateMaxKeys {
		var oldestUID int64
		var oldest time.Time
		first := true
		for uid, stamps := range memRate {
			var last time.Time
			if len(stamps) > 0 {
				last = stamps[len(stamps)-1]
			}
			if first || last.Before(oldest) {
				oldestUID, oldest, first = uid, last, false
			}
		}
		if first {
			break
		}
		delete(memRate, oldestUID)
	}
}

func (s *Server) loginTokenAllowCreate(userID int64) bool {
	if client := redisFromEnv(); client != nil {
		key := fmt.Sprintf("tg_login_token_rate:%d", userID)
		if v, err := client.do("INCR", key); err == nil {
			count, _ := v.(int64)
			if count == 1 {
				_, _ = client.do("EXPIRE", key, "3600")
			}
			return count <= loginTokenRateHour
		} else {
			s.log.Warn("biz: tg_login_token redis count failed, memory fallback", "err", err)
		}
	}
	now := time.Now()
	memTokensMu.Lock()
	defer memTokensMu.Unlock()
	pruneMemRateLocked(now)
	window := memRate[userID][:0]
	kept := window[:0]
	for _, ts := range memRate[userID] {
		if now.Sub(ts) < time.Hour {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= loginTokenRateHour {
		memRate[userID] = kept
		return false
	}
	memRate[userID] = append(kept, now)
	return true
}

// createLoginToken 对齐 create_login_token（失败回 ""）。
func (s *Server) createLoginToken(userID, telegramID int64) string {
	if !s.loginTokenAllowCreate(userID) {
		s.log.Info("biz: tg_login_token rate limited", "user_id", userID)
		return ""
	}
	token, err := tokenURLSafe(32)
	if err != nil {
		return ""
	}
	payload := map[string]any{
		"user_id":     userID,
		"telegram_id": telegramID,
		"created_at":  float64(time.Now().UnixNano()) / 1e9,
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	if client := redisFromEnv(); client != nil {
		if _, err := client.do("SETEX", "tg_login_token:"+token,
			strconv.Itoa(loginTokenTTL), string(payloadJSON)); err == nil {
			return token
		} else {
			s.log.Warn("biz: tg_login_token redis write failed, memory fallback", "err", err)
		}
	}
	memTokensMu.Lock()
	pruneMemTokensLocked(time.Now())
	memTokens[token] = memTokenEntry{payload: payload, expires: time.Now().Add(loginTokenTTL * time.Second)}
	memTokensMu.Unlock()
	return token
}

// consumeLoginToken 对齐 consume_login_token：Redis 可用时
// GETDEL 原子消费（键不存在回 nil 不查内存）；Redis 不可用/
// 命令失败才回退内存。
func (s *Server) consumeLoginToken(ctx context.Context, token string) map[string]any {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil
	}
	if client := redisFromEnv(); client != nil {
		v, err := client.do("GETDEL", "tg_login_token:"+token)
		if err == nil {
			raw, _ := v.(string)
			if raw == "" {
				return nil
			}
			parsed, jerr := ParsePyJSON([]byte(raw))
			if jerr != nil {
				return nil
			}
			obj, ok := parsed.(*PyObj)
			if !ok {
				return nil
			}
			return obj.Vals
		}
		s.log.Warn("biz: tg_login_token redis read failed, memory fallback", "err", err)
	}
	memTokensMu.Lock()
	item, ok := memTokens[token]
	if ok {
		delete(memTokens, token)
	}
	memTokensMu.Unlock()
	if !ok {
		return nil
	}
	if time.Now().After(item.expires) {
		return nil
	}
	out := map[string]any{}
	for k, v := range item.payload {
		switch n := v.(type) {
		case int64:
			out[k] = PyNum{Raw: itoa64(n)}
		case float64:
			out[k] = PyNum{Raw: strconv.FormatFloat(n, 'g', -1, 64)}
		default:
			out[k] = v
		}
	}
	return out
}

// ---- tg_bind 服务 ----

// tgAPIBase 是 Telegram Bot API 根（测试可覆盖到本地桩；与
// tgbot.APIBase、admincap 的 TG_API_BASE 同源口径）。
var tgAPIBase = "https://api.telegram.org"

func (s *Server) tgCfg(ctx context.Context, key, def string) string {
	return s.configWithEnv(ctx, s.pool, key, def)
}

func (s *Server) tgBotToken(ctx context.Context) string {
	return strings.TrimSpace(s.cfg.GetString(ctx, "telegram_bot_token", ""))
}

func (s *Server) tgSetCfg(ctx context.Context, key, value string) {
	now := nowNaive()
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO system_configs (key, value, updated_at) VALUES ($1, $2, $3)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value,
			updated_at = EXCLUDED.updated_at`, key, value, now); err != nil {
		s.log.Warn("biz: tg cfg write failed", "key", key, "err", err)
		return
	}
	s.cfg.Invalidate(key)
}

// botUsername 对齐 get_bot_username。
func (s *Server) botUsername(ctx context.Context) string {
	if cached := s.tgCfg(ctx, "telegram_bot_username", ""); cached != "" {
		return cached
	}
	token := s.tgBotToken(ctx)
	if token == "" {
		return ""
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(tgAPIBase + "/bot" + token + "/getMe")
	if err != nil {
		s.log.Warn("biz: telegram getMe failed", "err", httpx.RedactBotTokenErr(err))
		return ""
	}
	defer resp.Body.Close()
	var data struct {
		OK     bool `json:"ok"`
		Result struct {
			Username string `json:"username"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return ""
	}
	if data.OK && data.Result.Username != "" {
		s.tgSetCfg(ctx, "telegram_bot_username", data.Result.Username)
		return data.Result.Username
	}
	return ""
}

func randBelow(n int64) int64 {
	v, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		return 0
	}
	return v.Int64()
}

// generateBindCode 对齐 generate_bind_code（端点 commit 覆盖，
// Go 逐语句落库终态等价）。
func (s *Server) generateBindCode(ctx context.Context, user *fullUser) (*PyObj, error) {
	now := nowNaive()
	if _, err := s.pool.Exec(ctx,
		`UPDATE tg_bind_codes SET used_at = $2 WHERE user_id = $1 AND used_at IS NULL`,
		user.ID, now); err != nil {
		return nil, err
	}
	code := fmt.Sprintf("%d", 100000+randBelow(900000))
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO tg_bind_codes (user_id, code, expires_at, created_at, fail_count)
		 VALUES ($1, $2, $3, $4, 0)`,
		user.ID, code, now.Add(600*time.Second), now); err != nil {
		return nil, err
	}
	out := newPyObj()
	out.Set("code", code)
	out.Set("expires_in", int64(600))
	out.Set("bot_username", s.botUsername(ctx))
	return out, nil
}

// pollerActive 对齐 poller.is_active（store.read_value 直查）。
func (s *Server) pollerActive(ctx context.Context) bool {
	raw := ""
	if v, err := s.configValueDirect(ctx, s.pool, "tg_bot_poller_heartbeat"); err == nil && v != nil {
		raw = *v
	}
	if raw == "" {
		return false
	}
	last, err := parseISODateTime(raw)
	if err != nil {
		return false
	}
	return nowNaive().Sub(last).Seconds() < 360
}

// parseISODateTime 对齐 datetime.fromisoformat 的常用形态。
func parseISODateTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid iso datetime %q", raw)
}

var errTgBind = errors.New("tg bind")

// tgBindErr 构造绑定错误（端点以 HTTP 400 detail 原文返回给正在绑定的
// 登录用户）。文案先脱敏（L-069）：getUpdates/getMe 的网络错误原样含
// token URL，%T 形态保留、token 段清掉。
func tgBindErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errTgBind, httpx.RedactBotToken(fmt.Sprintf(format, args...)))
}

// verifyBind 对齐 verify_bind：返回结果对象；ValueError 形态
// 以 errTgBind 包装回（端点转 400 detail 原文）。
func (s *Server) verifyBind(ctx context.Context, user *fullUser) (*PyObj, error) {
	if user.TelegramID == nil {
		var failCount *int64
		var usedAt *time.Time
		err := s.pool.QueryRow(ctx,
			`SELECT fail_count, used_at FROM tg_bind_codes
			 WHERE user_id = $1 ORDER BY id DESC LIMIT 1`, user.ID).
			Scan(&failCount, &usedAt)
		if err == nil && usedAt == nil && failCount != nil && *failCount >= 20 {
			out := newPyObj()
			out.Set("success", false)
			out.Set("code_expired", true)
			out.Set("message", "检测到大量异常绑定尝试，你的绑定码已失效，请重新生成绑定码后再发送给 Bot")
			return out, nil
		}
	}
	if s.pollerActive(ctx) {
		out := newPyObj()
		if user.TelegramID != nil {
			out.Set("success", true)
			out.Set("telegram_id", PyNum{Raw: itoa64(*user.TelegramID)})
			return out, nil
		}
		out.Set("success", false)
		out.Set("message", "还没收到你发送的绑定码，请先私聊 Bot 发送 6 位数字码，几秒后再点验证")
		return out, nil
	}
	token := s.tgBotToken(ctx)
	if token == "" {
		return nil, tgBindErr("站点尚未配置 Telegram Bot，请联系管理员")
	}
	offset := int64(0)
	if raw := s.tgCfg(ctx, "tg_bind_updates_offset", "0"); raw != "" {
		if n, ok := pyIntStrict(strings.TrimSpace(raw)); ok {
			offset = n
		}
	}
	client := &http.Client{Timeout: 10 * time.Second}
	reqURL := fmt.Sprintf("%s/bot%s/getUpdates?offset=%d&timeout=0&limit=100",
		tgAPIBase, token, offset)
	resp, err := client.Get(reqURL)
	if err != nil {
		return nil, tgBindErr("Telegram 不可达：%T: %v", err, err)
	}
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, tgBindErr("Telegram 不可达：%T: %v", err, err)
	}
	bodyVal, jerr := ParsePyJSON(bodyBytes)
	if jerr != nil {
		return nil, tgBindErr("Telegram 不可达：%T: %v", jerr, jerr)
	}
	body, _ := bodyVal.(*PyObj)
	okVal := false
	var result []any
	if body != nil {
		okVal = !falsyJSONValue(body.Vals["ok"])
		if arr, ok := body.Vals["result"].([]any); ok {
			result = arr
		}
	}
	if !okVal {
		desc := "unknown"
		if body != nil {
			if d, _ := body.Vals["description"].(string); d != "" {
				desc = d
			}
		}
		return nil, tgBindErr("Telegram API 错误：%s", desc)
	}
	now := nowNaive()
	maxUpdateID := offset - 1
	var matchedRowID *int64
	var matchedFrom int64
	for _, updRaw := range result {
		upd, _ := updRaw.(*PyObj)
		if upd == nil {
			continue
		}
		if uidRaw := upd.Vals["update_id"]; uidRaw != nil {
			if n, ok := pyIntLoose(uidRaw); ok && n > maxUpdateID {
				maxUpdateID = n
			}
		}
		msg, _ := upd.Vals["message"].(*PyObj)
		if msg == nil {
			continue
		}
		text := ""
		switch t := msg.Vals["text"].(type) {
		case string:
			text = t
		case PyNum:
			text = t.Raw
		}
		text = strings.TrimSpace(text)
		from, _ := msg.Vals["from"].(*PyObj)
		if from == nil || text == "" {
			continue
		}
		fromID, isInt := pyIntLoose(from.Vals["id"])
		if !isInt {
			continue
		}
		var rowID int64
		err := s.pool.QueryRow(ctx,
			`SELECT id FROM tg_bind_codes
			 WHERE user_id = $1 AND code = $2 AND used_at IS NULL AND expires_at > $3
			 LIMIT 1`, user.ID, text, now).Scan(&rowID)
		if err == nil {
			matchedRowID = &rowID
			matchedFrom = fromID
			break
		}
	}
	s.tgSetCfg(ctx, "tg_bind_updates_offset", itoa64(maxUpdateID+1))
	if matchedRowID == nil {
		out := newPyObj()
		out.Set("success", false)
		out.Set("message", "未找到你发送的绑定码，请先给 Bot 发送 6 位数字码，再点验证")
		return out, nil
	}
	var occupiedID int64
	err = s.pool.QueryRow(ctx,
		`SELECT id FROM web_users WHERE telegram_id = $1 AND id != $2`,
		matchedFrom, user.ID).Scan(&occupiedID)
	if err == nil {
		return nil, tgBindErr("该 Telegram 账号已被其他用户绑定")
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE web_users SET telegram_id = $2, updated_at = $3 WHERE id = $1`,
		user.ID, matchedFrom, now); err != nil {
		return nil, err
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE tg_bind_codes SET used_at = $2 WHERE id = $1`,
		*matchedRowID, now); err != nil {
		return nil, err
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("telegram_id", PyNum{Raw: itoa64(matchedFrom)})
	return out, nil
}

// ---- A7 端点 ----

func (s *Server) tgBindRateGuard(w http.ResponseWriter, userID int64) bool {
	if allowed, _ := s.limiter.Check("tg-bind:"+itoa64(userID), 5, 60); !allowed {
		writeDetail(w, 429, "操作过于频繁，请稍后再试")
		return true
	}
	return false
}

func (s *Server) hTgBindCode(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if s.tgBindRateGuard(w, user.ID) {
		return
	}
	data, err := s.generateBindCode(ctx, user)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	for _, k := range data.Keys {
		out.Set(k, data.Vals[k])
	}
	writeJSON(w, 200, out)
}

// ---- 账号安全批 1：Telegram 绑定网页验证 ----

// hTgBindSendCode 是 POST /api/user/telegram/bind/send-code：
// 向恢复邮箱发 6 位验证码（purpose=telegram_bind，10 分钟）。
// 响应只含 success/expires_in，绝不带邮箱地址或掩码（友站
// toast 只写「验证码已发送到邮箱」，代码里没有任何地址变量）。
func (s *Server) hTgBindSendCode(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if user.Email == "" {
		writeDetail(w, 400, "请先绑定邮箱，再添加 Telegram。")
		return
	}
	ip := s.clientIPFull(r)
	if allowed, _ := s.limiter.Check("tg-bind-code:ip:"+ip, 10, 3600); !allowed {
		writeDetail(w, 429, "尝试过于频繁，请稍后再试")
		return
	}
	if allowed, _ := s.limiter.Check("tg-bind-code:user:"+itoa64(user.ID), 3, 3600); !allowed {
		writeDetail(w, 429, "验证码发得太频繁了，请过一会儿再试")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	code, err := s.issueEmailCodeTx(ctx, tx, user, "telegram_bind", &user.Email, ip)
	if err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !s.sendEmailCode(ctx, user, user.Email, code, "telegram_bind") {
		writeCodedError(w, http.StatusInternalServerError, "tg_bind_send_code_send_email_code_failed", "验证码邮件发送失败，请稍后再试")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("expires_in", int64(600))
	writeJSON(w, 200, out)
}

// hTgBindVerifyWeb 是 POST /api/user/telegram/bind/verify-web
// （前端契约）：请求 {password, totp_code?, email_code,
// reauth_token?}。校验顺序与友站一致——先验登录凭证
// （密码；有 TOTP 时须附动态码；持有效 reauth token 时免密
// 码与动态码——token 是服务端验签后发的短期单次凭证，绑定
// 用户＋会话、哈希存储），再验恢复邮箱验证码；通过后直接
// 返回 6 位绑定码（本站 Bot 不解析 t.me 深链，只认用户发给
// Bot 的 /bind 绑定码）。
//
// passkey_verified 布尔字段已废弃：它是前端断言、后端不持有
// 本次 Passkey 断言的服务端凭证，传了也不认，直接 400。
func (s *Server) hTgBindVerifyWeb(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	if _, present := body.Vals["passkey_verified"]; present {
		writeDetail(w, 400, "Passkey 验证已失效，请重新验证")
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		optStrField("password", -1),
		optStrField("totp_code", -1),
		optStrField("email_code", -1),
		optStrField("reauth_token", -1),
	})
	if !ok {
		return
	}
	if s.tgBindRateGuard(w, user.ID) {
		return
	}
	logIP := s.authlogClientIP(r)
	ua := requestUserAgent(r)
	fail := func(detail string) {
		s.recordEvent(ctx, loginEvent{
			UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
			Success: false, Reason: "telegram_bind_failed", Detail: detail,
		})
	}

	// 1. 登录凭证：先验密码、再验动态码（友站顺序）；持有效
	// reauth token 时免密码与动态码（token 在此步即核销）。
	reauthToken, _ := vals["reauth_token"].(string)
	reauthOK := false
	if strings.TrimSpace(reauthToken) != "" {
		ok, err := s.consumeReauthToken(ctx, user.ID, s.currentAccessFid(r), strings.TrimSpace(reauthToken))
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if !ok {
			fail("Passkey 重验证凭证无效")
			writeDetail(w, 400, "Passkey 验证已失效，请重新验证")
			return
		}
		reauthOK = true
	}
	if !reauthOK {
		password, _ := vals["password"].(string)
		if strings.TrimSpace(password) == "" {
			writeDetail(w, 400, "请输入当前密码或使用 Passkey 验证")
			return
		}
		if !webauth.VerifyPassword(password, user.PasswordHash) {
			fail("当前密码不正确")
			writeDetail(w, 400, "当前密码不正确")
			return
		}
		totpEnabled, err := s.totpEnabledFor(ctx, user.ID)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if totpEnabled {
			code, _ := vals["totp_code"].(string)
			if strings.TrimSpace(code) == "" {
				writeDetail(w, 400, "请输入 6 位动态验证码")
				return
			}
			okTotp, err := s.totpVerifyLogin(ctx, user.ID, code)
			if err != nil {
				s.acctSecDetail(w, err)
				return
			}
			if !okTotp {
				fail("动态验证码不正确")
				writeDetail(w, 400, "动态验证码不正确，请重试")
				return
			}
		}
	}

	// 2. 恢复邮箱：未验通过一律报同一文案（友站口径）。
	if user.Email == "" {
		writeDetail(w, 400, "请先绑定邮箱，再添加 Telegram。")
		return
	}
	emailCode, _ := vals["email_code"].(string)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	codeOK, err := s.verifyEmailCodeTx(ctx, tx, user, "telegram_bind", emailCode, &user.Email)
	if err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if !codeOK {
		tx.Rollback(ctx)
		fail("恢复邮箱未验证")
		writeDetail(w, 400, "请先验证当前邮箱")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	data, err := s.generateBindCode(ctx, user)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	detail := "经密码与邮箱验证码验证"
	if reauthOK {
		detail = "经 Passkey 与邮箱验证码验证"
	}
	s.recordEvent(ctx, loginEvent{
		UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
		Success: true, Reason: "telegram_bind", Detail: detail,
	})
	out := newPyObj()
	out.Set("verified", true)
	out.Set("bind_code", data.Vals["code"])
	out.Set("bot_username", data.Vals["bot_username"])
	out.Set("expires_in", int64(600))
	writeJSON(w, 200, out)
}

func (s *Server) hTgVerify(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if s.tgBindRateGuard(w, user.ID) {
		return
	}
	result, err := s.verifyBind(ctx, user)
	if err != nil {
		if errors.Is(err, errTgBind) {
			writeDetail(w, 400, strings.TrimPrefix(err.Error(), "tg bind: "))
			return
		}
		s.acctSecDetail(w, err)
		return
	}
	if success, _ := result.Vals["success"].(bool); success {
		out := newPyObj()
		out.Set("success", true)
		out.Set("telegram_id", result.Vals["telegram_id"])
		writeJSON(w, 200, out)
		return
	}
	writeJSON(w, 200, result)
}

func (s *Server) hTgStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	guideVal := strings.ToLower(strings.TrimSpace(s.tgCfg(ctx, "tg_bind_guide_enabled", "1")))
	guideEnabled := guideVal != "0" && guideVal != "false" && guideVal != "no" && guideVal != "off"
	out := newPyObj()
	out.Set("bound", user.TelegramID != nil)
	if user.TelegramID != nil {
		out.Set("telegram_id", PyNum{Raw: itoa64(*user.TelegramID)})
	} else {
		out.Set("telegram_id", nil)
	}
	out.Set("guide_enabled", guideEnabled)
	out.Set("bot_username", s.botUsername(ctx))
	writeJSON(w, 200, out)
}

func (s *Server) hTgUnbind(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if s.tgBindRateGuard(w, user.ID) {
		return
	}
	now := nowNaive()
	if _, err := s.pool.Exec(ctx,
		`UPDATE web_users SET telegram_id = NULL, updated_at = $2 WHERE id = $1`,
		user.ID, now); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, 200, out)
}
