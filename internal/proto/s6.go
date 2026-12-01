package proto

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// 本文件是第 5 步 S6 的登录面：POST /Users/AuthenticateByName
// （含全小写别名），逐字对齐 backend/emby_server/api.py 的
// authenticate_by_name + backend/ratelimit.py（滑动窗口限流 +
// 失败锁定）+ backend/emby_server/auth.py 的 issue_token +
// backend/emby_server/player_blacklist.py + backend/devices.py 的
// register_device + backend/authlog.py 的 record_event。
//
// 校验本体（密码/令牌/JWT）不在本文件：统一走 internal/readapi
// 的全保真实现（S6 收敛，横切只许一套）。
//
// 偏差登记（规格 §17）：限流逐字复刻 Python 的滑动窗口，不按
// §8 换令牌桶（DV-32）；登录日志 region 恒 NULL（DV-35）。

// initS6Fields 初始化 S6 的进程内状态（限流器与锁定守卫，对齐
// ratelimit.py 的模块级单例）。
func (s *Server) initS6Fields() {
	s.s6Limiter = newSlidingLimiter()
	s.s6Lockout = newLockoutGuard()
}

// pyStrip 对齐 Python str.strip()：Unicode 空白 + \x1c-\x1f
// （Python str.isspace 含这四个控制字符，Go unicode.IsSpace 不含）。
func pyStrip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		if r >= 0x1c && r <= 0x1f {
			return true
		}
		return r == ' ' || r == '\t' || r == '\n' || r == '\v' || r == '\f' || r == '\r' ||
			r == 0x85 || r == 0xa0 || (r >= 0x2000 && r <= 0x200a) ||
			r == 0x1680 || r == 0x2028 || r == 0x2029 || r == 0x202f || r == 0x205f || r == 0x3000
	})
}

// truncRunes 按 Python 的 str[:n] 切片口径截断（码点数）。
func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// ---- 滑动窗口限流（ratelimit.SlidingWindowLimiter 逐字复刻） ----

// slidingLimiter 对齐 ratelimit.SlidingWindowLimiter：单调时钟、
// 窗口内记账、超限时 Retry-After 按最老条目算
// int(window - (now - q[0])) + 1（下限 1）；key 数超 5000 时按
// 见过的最大窗口清死桶。不换令牌桶（DV-32）。
type slidingLimiter struct {
	mu        sync.Mutex
	hits      map[string][]time.Time
	maxWindow float64
}

func newSlidingLimiter() *slidingLimiter {
	return &slidingLimiter{hits: map[string][]time.Time{}}
}

func (l *slidingLimiter) check(key string, maxEvents int, windowSeconds float64) (bool, int) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if windowSeconds > l.maxWindow {
		l.maxWindow = windowSeconds
	}
	q := l.hits[key]
	cutoff := now.Add(-time.Duration(windowSeconds * float64(time.Second)))
	i := 0
	for i < len(q) && q[i].Before(cutoff) {
		i++
	}
	q = q[i:]
	if len(q) >= maxEvents {
		retry := int(windowSeconds-now.Sub(q[0]).Seconds()) + 1
		if retry < 1 {
			retry = 1
		}
		l.hits[key] = q
		return false, retry
	}
	q = append(q, now)
	l.hits[key] = q
	if len(l.hits) > 5000 {
		l.purgeLocked(now)
	}
	return true, 0
}

func (l *slidingLimiter) purgeLocked(now time.Time) {
	span := l.maxWindow
	if span == 0 {
		span = 60
	}
	cutoff := now.Add(-time.Duration(span * float64(time.Second)))
	for k, v := range l.hits {
		if len(v) == 0 || v[len(v)-1].Before(cutoff) {
			delete(l.hits, k)
		}
	}
}

// ---- 失败锁定（ratelimit.LoginLockoutGuard 逐字复刻） ----

// lockoutConfig 对齐 ratelimit.LoginLockoutConfig。
type lockoutConfig struct {
	enabled    bool
	accountMax int
	ipMax      int
	windowSec  int
	lockSec    int
}

// loginLockoutConfig 对齐 ratelimit.login_lockout_config：5 键直查
// DB（不走热读缓存）、缺行/非法/读库异常一律回默认；enabled 叠加
// env 接管（LOGIN_LOCKOUT_ENABLED，store.switch_env_value 口径）。
func (s *Server) loginLockoutConfig(ctx context.Context) lockoutConfig {
	cfg := lockoutConfig{enabled: true, accountMax: 10, ipMax: 30, windowSec: 900, lockSec: 900}
	values := map[string]string{}
	rows, err := s.pool.Query(ctx,
		`SELECT key, value FROM system_configs
		 WHERE key IN ('login_lockout_enabled', 'login_lockout_account_max_failures',
		               'login_lockout_ip_max_failures', 'login_lockout_window_sec',
		               'login_lockout_lock_sec')`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var k string
			var v *string
			if err := rows.Scan(&k, &v); err == nil {
				if v != nil {
					values[k] = *v
				} else {
					values[k] = ""
				}
			}
		}
		if rows.Err() != nil {
			values = map[string]string{}
		}
	}
	parseInt := func(key string, def int) int {
		n, err := pyIntFromString(values[key])
		if err != nil || n < 1 {
			return def
		}
		return int(n)
	}
	cfg.accountMax = parseInt("login_lockout_account_max_failures", 10)
	cfg.ipMax = parseInt("login_lockout_ip_max_failures", 30)
	cfg.windowSec = parseInt("login_lockout_window_sec", 900)
	cfg.lockSec = parseInt("login_lockout_lock_sec", 900)
	rawEnabled := strings.ToLower(pyStrip(values["login_lockout_enabled"]))
	if v, ok := s.shared.PanelRemovedEnvValue("login_lockout_enabled"); ok {
		rawEnabled = strings.ToLower(pyStrip(v))
	}
	switch rawEnabled {
	case "false", "0", "no", "off":
		cfg.enabled = false
	}
	return cfg
}

// lockoutGuard 对齐 ratelimit.LoginLockoutGuard：账号 + IP 双维度
// 失败计数与临时锁定（进程内、单调时钟）；锁定中不累加不续期；
// 成功只清账号维度。
type lockoutGuard struct {
	mu          sync.Mutex
	fails       map[string][]time.Time
	lockedUntil map[string]time.Time
}

func newLockoutGuard() *lockoutGuard {
	return &lockoutGuard{
		fails:       map[string][]time.Time{},
		lockedUntil: map[string]time.Time{},
	}
}

func lockoutAcctKey(scope, account string) string {
	a := strings.ToLower(pyStrip(account))
	if a == "" {
		a = "-"
	}
	return scope + ":acct:" + a
}

func lockoutIPKey(scope, ip string) string {
	v := pyStrip(ip)
	if v == "" {
		v = "unknown"
	}
	return scope + ":ip:" + v
}

func (g *lockoutGuard) check(scope, account, ip string, cfg lockoutConfig) (bool, int) {
	if !cfg.enabled {
		return false, 0
	}
	now := time.Now()
	retry := 0
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, key := range []string{lockoutAcctKey(scope, account), lockoutIPKey(scope, ip)} {
		if until, ok := g.lockedUntil[key]; ok {
			if until.After(now) {
				if r := int(until.Sub(now).Seconds()) + 1; r > retry {
					retry = r
				}
			} else {
				delete(g.lockedUntil, key)
			}
		}
	}
	return retry > 0, retry
}

func (g *lockoutGuard) recordFailure(scope, account, ip string, cfg lockoutConfig) {
	if !cfg.enabled {
		return
	}
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	dims := []struct {
		key       string
		threshold int
	}{
		{lockoutAcctKey(scope, account), cfg.accountMax},
		{lockoutIPKey(scope, ip), cfg.ipMax},
	}
	for _, d := range dims {
		if until, ok := g.lockedUntil[d.key]; ok {
			if until.After(now) {
				continue
			}
			delete(g.lockedUntil, d.key)
		}
		q := g.fails[d.key]
		cutoff := now.Add(-time.Duration(float64(cfg.windowSec) * float64(time.Second)))
		i := 0
		for i < len(q) && q[i].Before(cutoff) {
			i++
		}
		q = append(q[i:], now)
		if len(q) >= d.threshold {
			g.lockedUntil[d.key] = now.Add(time.Duration(float64(cfg.lockSec) * float64(time.Second)))
			q = nil
		}
		g.fails[d.key] = q
	}
	if len(g.fails) > 5000 {
		g.purgeLocked(now, cfg)
	}
}

func (g *lockoutGuard) recordSuccess(scope, account string) {
	key := lockoutAcctKey(scope, account)
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.fails, key)
	delete(g.lockedUntil, key)
}

func (g *lockoutGuard) purgeLocked(now time.Time, cfg lockoutConfig) {
	cutoff := now.Add(-time.Duration(float64(cfg.windowSec) * float64(time.Second)))
	for k, v := range g.fails {
		if len(v) == 0 || v[len(v)-1].Before(cutoff) {
			delete(g.fails, k)
		}
	}
	for k, u := range g.lockedUntil {
		if !u.After(now) {
			delete(g.lockedUntil, k)
		}
	}
}

// ---- 配置直查（devices._config_int / _config_bool） ----

// configIntDirect 对齐 devices._config_int：行不存在/值为空 →
// 默认；int() 解析失败 → 默认；解析成功原样返回（不钳制，
// 钳制在消费方，如 device_limit 的 max(·, 0)）。
func (s *Server) configIntDirect(ctx context.Context, key string, def int) int {
	var v *string
	err := s.pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err != nil {
		return def
	}
	if v == nil || pyStrip(*v) == "" {
		return def
	}
	bi, _, err := pyIntBigFromString(*v)
	if err != nil {
		return def
	}
	if !bi.IsInt64() {
		// Python int 无界：超大正值在设备上限比较里等价于无穷大。
		if bi.Sign() < 0 {
			return -1 << 62
		}
		return 1 << 62
	}
	return int(bi.Int64())
}

// configBoolDirect 对齐 devices._config_bool：行不存在 → 默认；
// 行存在但值为空串 → 默认；值是 NULL 时 Python 走 str(None) =
// "None" → 不在真值集 → False（不回默认）；其余按真值集
// {1,true,yes,on}（去空白小写）。
func (s *Server) configBoolDirect(ctx context.Context, key string, def bool) bool {
	var v *string
	err := s.pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&v)
	if err != nil {
		return def
	}
	if v == nil {
		return false
	}
	t := pyStrip(*v)
	if t == "" {
		return def
	}
	switch strings.ToLower(t) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ---- 登录日志（authlog.record_event） ----

// recordLoginEvent 对齐 authlog.record_event：字段按
// (值 or "")[:n] or None 截断（码点数）、空串落 NULL；region 恒
// NULL（geoip 未移植，DV-35；Python 未配 geoip 时同样为空）。
// 写失败返回 error（Python 侧异常不吞 → 调用方 500）。
func (s *Server) recordLoginEvent(ctx context.Context, userID *int64, username, ip, agent string, success bool, reason, detail string) error {
	trunc := func(v string, n int) *string {
		if v == "" {
			return nil
		}
		out := truncRunes(v, n)
		return &out
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO login_logs
			(user_id, username, ip, user_agent, success, reason, detail, region, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, NULL, $8)`,
		userID, trunc(username, 64), trunc(ip, 64), trunc(agent, 300),
		success, trunc(reason, 100), trunc(detail, 255), readapi.NowWall())
	return err
}

// ---- 播放器登录黑名单（player_blacklist.py） ----

const blacklistBlockMessage = "该播放器已被服务器停用，请更换播放器"

type blacklistRule struct {
	label   string
	match   []string
	exclude []string
}

// defaultBlacklistRules 对齐 player_blacklist.DEFAULT_RULES。
var defaultBlacklistRules = []blacklistRule{
	{label: "爆米花", match: []string{"popcorn", "爆米花", "filmly"}},
	{label: "Infuse 媒体库模式", match: []string{"infuse"}, exclude: []string{"infuse-direct"}},
}

// pyStrFull 对齐 Python str(v)（黑名单 label 归一用；None 由调用
// 方先判，不进这里）。
func pyStrFull(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		if strings.ContainsAny(t.String(), ".eE") {
			if f, err := strconv.ParseFloat(t.String(), 64); err == nil {
				return pyFloatRepr(f)
			}
		}
		return t.String()
	case float64:
		return pyFloatRepr(t)
	case []any:
		return pyReprList(t)
	case map[string]any:
		return pyReprMap(t)
	case nil:
		return "None"
	default:
		return ""
	}
}

// coerceBlacklistRules 对齐 config_schema.coerce_player_blacklist_rules
// (strict=False)：非数组 → 空；非对象条目跳过；match/exclude 非
// 字符串数组（或含非字符串）→ 该字段回空；模式串 strip + 小写、
// 空串丢弃；label 非 None 时 str() 化、None → ""。
func coerceBlacklistRules(parsed any) []blacklistRule {
	list, ok := parsed.([]any)
	if !ok {
		return []blacklistRule{}
	}
	rules := []blacklistRule{}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		patterns := func(field string) []string {
			raw, present := m[field]
			if !present || raw == nil {
				return []string{}
			}
			arr, ok := raw.([]any)
			if !ok {
				return []string{}
			}
			out := []string{}
			for _, p := range arr {
				ps, ok := p.(string)
				if !ok {
					return []string{}
				}
				if t := pyStrip(ps); t != "" {
					out = append(out, strings.ToLower(t))
				}
			}
			return out
		}
		rule := blacklistRule{match: patterns("match"), exclude: patterns("exclude")}
		if label, present := m["label"]; present && label != nil {
			rule.label = pyStrFull(label)
		}
		rules = append(rules, rule)
	}
	return rules
}

// loadBlacklistRules 对齐 player_blacklist.load_rules：配置行
// （store 热读）为空/纯空白 → 代码默认名单；JSON 解析失败 →
// 空名单 fail-open + warning；解析成功 → 逐条 coerce。
func (s *Server) loadBlacklistRules(ctx context.Context) []blacklistRule {
	raw := s.shared.ConfigString(ctx, "player_login_blacklist", "")
	if pyStrip(raw) == "" {
		out := make([]blacklistRule, len(defaultBlacklistRules))
		copy(out, defaultBlacklistRules)
		return out
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		s.log.Warn("player_login_blacklist is not valid JSON; blacklist disabled", "error", err)
		return []blacklistRule{}
	}
	if _, err := dec.Token(); err != io.EOF {
		s.log.Warn("player_login_blacklist has trailing data; blacklist disabled")
		return []blacklistRule{}
	}
	return coerceBlacklistRules(parsed)
}

// matchBlacklist 对齐 player_blacklist.match_blacklist：haystacks
// 是 client 与 user_agent 的小写非空集（空集回 nil）；逐规则：
// 任一 exclude 命中任一 haystack → 跳过本条；任一 match 命中 →
// 返回该规则。子串匹配、大小写不敏感。
func matchBlacklist(rules []blacklistRule, client, userAgent string) *blacklistRule {
	var haystacks []string
	for _, h := range []string{client, userAgent} {
		if h != "" {
			haystacks = append(haystacks, strings.ToLower(h))
		}
	}
	if len(haystacks) == 0 {
		return nil
	}
	containsAny := func(pat string) bool {
		for _, h := range haystacks {
			if strings.Contains(h, pat) {
				return true
			}
		}
		return false
	}
	for i := range rules {
		rule := &rules[i]
		if len(rule.match) == 0 {
			continue
		}
		excluded := false
		for _, ex := range rule.exclude {
			if containsAny(ex) {
				excluded = true
				break
			}
		}
		if excluded {
			continue
		}
		for _, m := range rule.match {
			if containsAny(m) {
				return rule
			}
		}
	}
	return nil
}

// clientNameFromRequest 对齐 player_blacklist.client_name_from_request：
// X-Emby-Authorization 的 Client（大小写敏感）→ X-Emby-Client 头 → ""。
func clientNameFromRequest(r *http.Request) string {
	fields := readapi.ParseEmbyAuthorizationPy(r.Header.Get("X-Emby-Authorization"))
	if c := fields["Client"]; c != "" {
		return c
	}
	return r.Header.Get("X-Emby-Client")
}

// ---- 设备登记（devices.register_device） ----

// deviceLimitError 对齐 devices.DeviceLimitExceeded（只带 message；
// devices 列表不进登录响应体）。
type deviceLimitError struct{ message string }

func (e *deviceLimitError) Error() string { return e.message }

// playerBlacklistedError 对齐 player_blacklist.PlayerLoginBlacklisted。
type playerBlacklistedError struct {
	label  string
	client string
}

func (e *playerBlacklistedError) Error() string { return blacklistBlockMessage }

// registerDevice 对齐 devices.register_device：已登记且封禁 →
// 拒绝；新设备且超上限（staff 豁免、上限 0 = 关闭）→ auto_evict
// 时踢最久未用者（连带吊销其令牌）否则拒绝；随后插入或更新
// （name/client/app_version/ip 仅新值非空时覆盖，last_seen 恒更新）。
func (s *Server) registerDevice(ctx context.Context, userID int64, isStaff bool, deviceID, name, client, appVersion, ip string) error {
	if deviceID == "" {
		deviceID = "unknown-device"
	}
	deviceID = truncRunes(deviceID, 128)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var blocked bool
	exists := true
	err = tx.QueryRow(ctx,
		`SELECT is_blocked FROM user_devices WHERE user_id = $1 AND device_id = $2`,
		userID, deviceID).Scan(&blocked)
	if err == pgx.ErrNoRows {
		exists = false
	} else if err != nil {
		return err
	}
	if exists && blocked {
		return &deviceLimitError{message: "该设备已被禁用，请联系管理员解除"}
	}

	now := readapi.NowWall()
	if !exists {
		limit := s.configIntDirect(ctx, "device_limit_per_user", 0)
		if limit < 0 {
			limit = 0
		}
		if limit > 0 && !isStaff {
			var lockedID int64
			if err := tx.QueryRow(ctx,
				`SELECT id FROM web_users WHERE id = $1 FOR UPDATE`, userID).Scan(&lockedID); err != nil {
				return err
			}
			cutoff := now.AddDate(0, 0, -30)
			rows, err := tx.Query(ctx,
				`SELECT device_id, last_seen_at FROM user_devices
				 WHERE user_id = $1 AND is_blocked = false
				   AND (last_seen_at IS NULL OR last_seen_at >= $2)
				 ORDER BY last_seen_at DESC`, userID, cutoff)
			if err != nil {
				return err
			}
			type activeDevice struct {
				deviceID string
				lastSeen *time.Time
			}
			var actives []activeDevice
			for rows.Next() {
				var ad activeDevice
				if err := rows.Scan(&ad.deviceID, &ad.lastSeen); err != nil {
					rows.Close()
					return err
				}
				actives = append(actives, ad)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			if len(actives) >= limit {
				if s.configBoolDirect(ctx, "device_limit_auto_evict", false) {
					// 踢最久未用：min(last_seen_at or datetime.min)，
					// 并列取列表序首个（与 Python min 同口径）。
					victim := actives[0]
					victimKey := time.Time{}
					if victim.lastSeen != nil {
						victimKey = *victim.lastSeen
					}
					for _, ad := range actives[1:] {
						k := time.Time{}
						if ad.lastSeen != nil {
							k = *ad.lastSeen
						}
						if k.Before(victimKey) {
							victim, victimKey = ad, k
						}
					}
					if _, err := tx.Exec(ctx,
						`UPDATE emby_api_tokens SET is_revoked = true
						 WHERE user_id = $1 AND device_id = $2`, userID, victim.deviceID); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx,
						`DELETE FROM user_devices WHERE user_id = $1 AND device_id = $2`,
						userID, victim.deviceID); err != nil {
						return err
					}
				} else {
					return &deviceLimitError{message: fmt.Sprintf(
						"设备数已达上限（%d 台），请先在个人中心移除不再使用的设备", limit)}
				}
			}
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO user_devices
				(user_id, device_id, name, client, app_version, ip, first_seen_at, last_seen_at, is_blocked)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $7, false)`,
			userID, deviceID, name, client, appVersion, ip, now); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx,
			`UPDATE user_devices SET
				name = CASE WHEN $3 <> '' THEN $3 ELSE name END,
				client = CASE WHEN $4 <> '' THEN $4 ELSE client END,
				app_version = CASE WHEN $5 <> '' THEN $5 ELSE app_version END,
				ip = CASE WHEN $6 <> '' THEN $6 ELSE ip END,
				last_seen_at = $7
			 WHERE user_id = $1 AND device_id = $2`,
			userID, deviceID, name, client, appVersion, ip, now); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ---- issue_token（auth.issue_token） ----

type issuedToken struct {
	plaintext string
	deviceID  string
	tokenHash string
}

// issueToken 对齐 auth.issue_token：黑名单执法（顶部唯一一处、
// 设备登记之前）→ 设备登记 → 签发新行（明文只回一次、库里存
// SHA256、expires_at 走 TokenExpiryDefault）。
func (s *Server) issueToken(ctx context.Context, user *loginUserRow, r *http.Request, ip string) (*issuedToken, error) {
	clientName := clientNameFromRequest(r)
	if rule := matchBlacklist(s.loadBlacklistRules(ctx), clientName, r.Header.Get("User-Agent")); rule != nil {
		return nil, &playerBlacklistedError{label: rule.label, client: clientName}
	}
	auth := readapi.ParseEmbyAuthorizationPy(r.Header.Get("X-Emby-Authorization"))
	deviceID := auth["DeviceId"]
	if deviceID == "" {
		deviceID = r.Header.Get("X-Device-Id")
	}
	if deviceID == "" {
		deviceID = "unknown-device"
	}
	deviceID = truncRunes(deviceID, 100)
	appName := auth["Client"]
	if appName == "" {
		appName = "Emby Client"
	}
	appVersion := auth["Version"]
	if appVersion == "" {
		appVersion = "1.0"
	}
	devName := auth["Device"]
	if devName == "" {
		devName = appName
	}
	if err := s.registerDevice(ctx, user.id, user.isStaff, deviceID, devName, appName, appVersion, ip); err != nil {
		return nil, err
	}
	plaintext, err := readapi.NewTokenPlaintext()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(plaintext))
	digest := hex.EncodeToString(sum[:])
	now := readapi.NowWall()
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO emby_api_tokens
			(token, user_id, device_id, app_name, app_version, last_ip,
			 created_at, last_used_at, is_revoked, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $7, false, $8)`,
		digest, user.id, deviceID, appName, appVersion, ip, now,
		s.shared.TokenExpiryDefault()); err != nil {
		return nil, err
	}
	return &issuedToken{plaintext: plaintext, deviceID: deviceID, tokenHash: digest}, nil
}

// ---- 登录端点（api.authenticate_by_name） ----

// loginUserRow 是登录查名命中的 web_users 行。
type loginUserRow struct {
	id           int64
	username     string
	passwordHash string
	isActive     bool
	isStaff      bool
}

func (s *Server) loginUserByName(ctx context.Context, username string) *loginUserRow {
	var u loginUserRow
	var pw *string
	err := s.pool.QueryRow(ctx,
		`SELECT id, username, password_hash, is_active, is_staff
		 FROM web_users WHERE emby_username = $1 OR username = $1 LIMIT 1`, username).
		Scan(&u.id, &u.username, &pw, &u.isActive, &u.isStaff)
	if err != nil {
		return nil
	}
	if pw != nil {
		u.passwordHash = *pw
	}
	return &u
}

// loginBodyFail 是登录 body 解析的失败形态（三类：422 校验、
// 400 解析错误、500 纯文本）。
type loginBodyFail struct {
	kind string // "validation" | "badrequest" | "plain500"
	errs []validationError
}

func (f *loginBodyFail) write(w http.ResponseWriter) {
	switch f.kind {
	case "badrequest":
		writeDetail(w, http.StatusBadRequest, "There was an error parsing the body")
	case "plain500":
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
	default:
		writeValidation422(w, f.errs)
	}
}

// parseLoginBody 对齐 FastAPI 0.162 对 `credentials: dict =
// Body(...)` 的读取（routing.py 的 get_request_handler）：
//   - 空体 → 422 missing；
//   - Content-Type 为 application/json / *+json → request.json()
//     （CPython json.loads 对 bytes 先按 BOM 探测解码：UTF-8 BOM
//     剥除；非法 UTF-8 → UnicodeDecodeError 不属 JSONDecodeError
//     → 通用异常分支 400 {"detail":"There was an error parsing
//     the body"}；语法错 → 422 json_invalid，loc 偏移是解码后
//     字符串的字符位）；
//   - 其余（含无 Content-Type，strict_content_type 默认 True）→
//     body 是原始字节 → 422 dict_type（input 是字节按 UTF-8 解码
//     的串；非法 UTF-8 时校验错误在序列化期抛 UnicodeDecodeError
//     → 500 纯文本）；
//   - JSON 解出非 dict → 422 dict_type。
//
// UTF-16/32 编码的 JSON 不处理（DV-34）。
func parseLoginBody(r *http.Request) (map[string]any, *loginBodyFail) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, &loginBodyFail{kind: "plain500"}
	}
	if len(raw) == 0 {
		return nil, &loginBodyFail{kind: "validation", errs: []validationError{missingBodyError()}}
	}
	if isJSONContentType(r.Header.Get("Content-Type")) {
		b := raw
		if bytes.HasPrefix(b, []byte{0xEF, 0xBB, 0xBF}) {
			b = b[3:]
		}
		if !utf8.Valid(b) {
			return nil, &loginBodyFail{kind: "badrequest"}
		}
		v, msg, pos := pyJSONDecode(b)
		if msg != "" {
			if pos > len(b) {
				pos = len(b)
			}
			pos = utf8.RuneCount(b[:pos])
			return nil, &loginBodyFail{kind: "validation", errs: []validationError{jsonInvalidError(pos, msg)}}
		}
		if m, ok := v.(map[string]any); ok {
			return m, nil
		}
		return nil, &loginBodyFail{kind: "validation", errs: []validationError{dictTypeError(v)}}
	}
	if !utf8.Valid(raw) {
		return nil, &loginBodyFail{kind: "plain500"}
	}
	return nil, &loginBodyFail{kind: "validation", errs: []validationError{dictTypeError(string(raw))}}
}

// credPassword 是 credentials 里 Pw/password 折叠后的密码值：
// Python `(credentials.get("Pw") or credentials.get("password")
// or "")`——结果或为空串、或是真值（字符串或非字符串；非字符串
// 真值进 verify_password 会抛 AttributeError → 500，崩点位置见
// handleAuthenticateByName）。
type credPassword struct {
	str    string
	nonStr bool
	truthy bool
}

func extractCredPassword(creds map[string]any) credPassword {
	v := creds["Pw"]
	if !pyBool(v) {
		v = creds["password"]
	}
	if !pyBool(v) {
		return credPassword{}
	}
	if s, ok := v.(string); ok {
		return credPassword{str: s, truthy: true}
	}
	return credPassword{nonStr: true, truthy: true}
}

// extractCredUsername 对齐 `(credentials.get("Username") or
// "").strip()`：假值 → ""；字符串 → strip；真值非字符串 →
// AttributeError（crash=true，handler 回 500 纯文本）。
func extractCredUsername(creds map[string]any) (string, bool) {
	v := creds["Username"]
	if !pyBool(v) {
		return "", false
	}
	s, ok := v.(string)
	if !ok {
		return "", true
	}
	return pyStrip(s), false
}

// writeTooMany 写限流/锁定的 429（Python 的 Response 字面量
// body，含冒号后空格；Retry-After 头）。
func writeTooMany(w http.ResponseWriter, retryAfter int) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte(`{"error": "TooManyAttempts"}`))
}

// writeErrorMessage 写 issue_token 两类 403 的 body：Python
// json.dumps({"error":..., "message":...}, ensure_ascii=False)
// （默认分隔符带空格）+ media_type "application/json; charset=utf-8"。
func writeErrorMessage(w http.ResponseWriter, status int, code, message string) {
	// json.dumps 默认分隔符是 ", " 与 ": "（带空格），逐字符串
	// 编码后手工拼接（Go 的 Encoder 是紧凑分隔符，不能直用）。
	encStr := func(s string) string {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(s)
		return strings.TrimRight(buf.String(), "\n")
	}
	body := `{"error": ` + encStr(code) + `, "message": ` + encStr(message) + `}`
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// loginPlayState / loginSessionInfo / loginResponse 对齐
// authenticate_by_name 成功响应的字段序（Python dict 插入序）。
type loginPlayState struct {
	CanSeek    bool   `json:"CanSeek"`
	IsPaused   bool   `json:"IsPaused"`
	IsMuted    bool   `json:"IsMuted"`
	RepeatMode string `json:"RepeatMode"`
}

type loginSessionInfo struct {
	UserId                string         `json:"UserId"`
	UserName              string         `json:"UserName"`
	Client                string         `json:"Client"`
	DeviceName            string         `json:"DeviceName"`
	DeviceId              string         `json:"DeviceId"`
	Id                    string         `json:"Id"`
	ServerId              string         `json:"ServerId"`
	ApplicationVersion    string         `json:"ApplicationVersion"`
	IsAuthenticated       bool           `json:"IsAuthenticated"`
	IsActive              bool           `json:"IsActive"`
	HasCustomDeviceName   bool           `json:"HasCustomDeviceName"`
	LastActivityDate      string         `json:"LastActivityDate"`
	SupportsRemoteControl bool           `json:"SupportsRemoteControl"`
	SupportsMediaControl  bool           `json:"SupportsMediaControl"`
	PlayState             loginPlayState `json:"PlayState"`
	AdditionalUsers       []any          `json:"AdditionalUsers"`
	NowPlayingQueue       []any          `json:"NowPlayingQueue"`
	SupportedCommands     []any          `json:"SupportedCommands"`
	PlayableMediaTypes    []any          `json:"PlayableMediaTypes"`
}

type loginResponse struct {
	User        userDTO          `json:"User"`
	AccessToken string           `json:"AccessToken"`
	ServerId    string           `json:"ServerId"`
	SessionInfo loginSessionInfo `json:"SessionInfo"`
}

// handleAuthenticateByName 是登录端点本体。
//
// GET/HEAD：Python 侧登录路径只注册了 POST，GET/HEAD 会按路径
// 匹配落到 get_user（/Users/{user_id}，user_id 为字面段
// "AuthenticateByName"/"authenticatebyname"）——此处同口径委托
// handleGetUser（先走同一鉴权）。
//
// POST 顺序与 Python 逐项同序：body 解析（422/400/500）→
// 用户名/密码提取（真值非字符串 Username 在此 500）→ 滑动窗口
// 限流（10/60s，IP+账号桶）→ 失败锁定检查 → 查名 → 失败支
// （DUMMY 抹时序/禁用/空密码/密码错，统一 401 空 body + 锁定
// 记账 + 失败日志）→ issue_token（黑名单 403 / 设备上限 403）
// → 成功日志 → 防共享轨迹 → 锁定清零 → 成功响应。
func (s *Server) handleAuthenticateByName(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		user, status, detail := s.shared.Authenticate(ctx, r)
		if user == nil {
			writeDetail(w, status, detail)
			return
		}
		seg := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		r2 := r.WithContext(context.WithValue(ctx, ctxUserKey{}, user))
		s.handleGetUser(w, r2, map[string]string{"user_id": seg})
		return
	}

	creds, fail := parseLoginBody(r)
	if fail != nil {
		fail.write(w)
		return
	}
	username, crash := extractCredUsername(creds)
	if crash {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	pw := extractCredPassword(creds)
	ip := s.shared.ClientIP(r)
	agent := r.Header.Get("User-Agent")

	account := strings.ToLower(username)
	if account == "" {
		account = "-"
	}
	if ok, retry := s.s6Limiter.check("emby-auth:"+ip+":"+account, 10, 60); !ok {
		writeTooMany(w, retry)
		return
	}

	lockCfg := s.loginLockoutConfig(ctx)
	if blocked, retry := s.s6Lockout.check("emby", username, ip, lockCfg); blocked {
		writeTooMany(w, retry)
		return
	}

	var user *loginUserRow
	if username != "" {
		user = s.loginUserByName(ctx, username)
	}

	// authFail 对齐 _auth_fail：锁定记账 + 失败日志 → 401 空 body
	// （日志写失败时 Python 异常冒泡成 500，此处同口径）。
	authFail := func() {
		s.s6Lockout.recordFailure("emby", username, ip, lockCfg)
		var uid *int64
		if user != nil {
			uid = &user.id
		}
		if err := s.recordLoginEvent(ctx, uid, username, ip, agent, false, "emby_login_failed", "用户名或密码错误"); err != nil {
			writeText(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}

	if user == nil {
		// 用户不存在也走一次等价 bcrypt 校验抹时序（A-003）；
		// 密码是真值非字符串时在 _bcrypt_input 处崩 → 500。
		if pw.truthy {
			if pw.nonStr {
				writeText(w, http.StatusInternalServerError, "Internal Server Error")
				return
			}
			_ = readapi.VerifyPassword(pw.str, readapi.DummyPasswordHash)
		}
		authFail()
		return
	}
	if !user.isActive || !pw.truthy {
		authFail()
		return
	}
	// 密码校验：哈希为空时 verify_password 先回 False 不碰明文
	// （不崩）；哈希非空 + 明文真值非字符串 → AttributeError 500。
	if user.passwordHash != "" && pw.nonStr {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if !readapi.VerifyPassword(pw.str, user.passwordHash) {
		authFail()
		return
	}

	issued, err := s.issueToken(ctx, user, r, ip)
	if err != nil {
		var blErr *playerBlacklistedError
		var limErr *deviceLimitError
		switch {
		case errors.As(err, &blErr):
			client := blErr.client
			if client == "" {
				client = "Emby Client"
			}
			if rerr := s.recordLoginEvent(ctx, &user.id, user.username, ip, agent, false,
				"player_blacklisted", client+" / "+blErr.label); rerr != nil {
				writeText(w, http.StatusInternalServerError, "Internal Server Error")
				return
			}
			writeErrorMessage(w, http.StatusForbidden, "PlayerBlacklisted", blacklistBlockMessage)
			return
		case errors.As(err, &limErr):
			if rerr := s.recordLoginEvent(ctx, &user.id, user.username, ip, agent, false,
				"device_limit", limErr.message); rerr != nil {
				writeText(w, http.StatusInternalServerError, "Internal Server Error")
				return
			}
			writeErrorMessage(w, http.StatusForbidden, "DeviceLimitExceeded", limErr.message)
			return
		default:
			writeText(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
	}

	auth := readapi.ParseEmbyAuthorizationPy(r.Header.Get("X-Emby-Authorization"))
	clientForDetail := auth["Client"]
	if clientForDetail == "" {
		clientForDetail = "Emby Client"
	}
	if err := s.recordLoginEvent(ctx, &user.id, user.username, ip, agent, true,
		"emby_login", clientForDetail+" / "+issued.deviceID); err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}

	// 防共享·跨城市轨迹（默认 off 不判定不写库）：enforce 命中时
	// 账号已被停用、刚签发的令牌也已吊销 → 403 拒绝本次登录。
	gs := s.guardSettings(ctx)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	guardUser := &readapi.User{ID: user.id, Username: user.username, IsActive: user.isActive, IsStaff: user.isStaff}
	blocked, gerr := s.noteActivity(ctx, tx, guardUser, ip, readapi.NowWall(), gs)
	if gerr != nil {
		_ = tx.Rollback(ctx)
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if blocked {
		writeErrorMessage(w, http.StatusForbidden, "AccountSuspended",
			"检测到该账号在短时间内于多个城市登录，已被暂停使用，请联系管理员")
		return
	}

	s.s6Lockout.recordSuccess("emby", username)

	row, err := s.userRowByID(ctx, user.id)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	now := readapi.NowWall()
	client := auth["Client"]
	if client == "" {
		client = "Emby"
	}
	deviceName := auth["Device"]
	if deviceName == "" {
		deviceName = "Unknown Device"
	}
	appVersion := auth["Version"]
	if appVersion == "" {
		appVersion = "1.0"
	}
	writeJSON(w, http.StatusOK, loginResponse{
		User:        s.dtoFor(row),
		AccessToken: issued.plaintext,
		ServerId:    s.shared.ServerID(),
		SessionInfo: loginSessionInfo{
			UserId:              strconv.FormatInt(user.id, 10),
			UserName:            user.username,
			Client:              client,
			DeviceName:          deviceName,
			DeviceId:            issued.deviceID,
			Id:                  issued.tokenHash[:16],
			ServerId:            s.shared.ServerID(),
			ApplicationVersion:  appVersion,
			IsAuthenticated:     true,
			IsActive:            true,
			HasCustomDeviceName: false,
			LastActivityDate:    readapi.IsoZ(&now),
			PlayState: loginPlayState{
				CanSeek: false, IsPaused: false, IsMuted: false, RepeatMode: "RepeatNone",
			},
			AdditionalUsers:    []any{},
			NowPlayingQueue:    []any{},
			SupportedCommands:  []any{},
			PlayableMediaTypes: []any{},
		},
	})
}
