package readapi

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// 本文件是第 5 步 S6 的全保真鉴权实现：与 backend/emby_server/auth.py
// + backend/security.py 的 JWT 接触点逐字对齐，是 Go 侧唯一实现
// （规格 §2B B3「本步 S6 收敛为 Go 侧唯一实现」）。与 auth.go 的
// 只读口径（第 2 步 readapi 自身端点用）分工：本文件的校验带 Python
// 原有的写副作用（last_used_at 节流写、devices.touch_device），
// 经 bridge 供协议面使用；只读面 handler 仍走 requireUser 不写库。
//
// 强化（规格 §8）：令牌校验带 5 秒短 TTL 正结论缓存——同一令牌的
// 高频校验（播放器轮询）在窗口内免查库；只存正结论，吊销/停用的
// 可见延迟上界 5 秒（偏差 DV-33）。

// ---- X-Emby-Authorization 解析（Python 原版，大小写敏感） ----

// ParseEmbyAuthorizationPy 对齐 auth.parse_emby_authorization：
// 逗号分段、每段 key=value；key 含空格时取首个空格之后的部分
// （剥 "MediaBrowser " 方案前缀）；value 去首尾空白后剥掉首尾
// 全部引号字符。键大小写敏感（只认 "Token"/"Client" 等原样键），
// 与 auth.go 的小写化解析是两条不同口径，不许混用。
func ParseEmbyAuthorizationPy(header string) map[string]string {
	result := map[string]string{}
	if header == "" {
		return result
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if i := strings.Index(key, " "); i >= 0 {
			key = strings.TrimSpace(key[i+1:])
		}
		value := strings.Trim(strings.TrimSpace(v), "\"")
		if key != "" {
			result[key] = value
		}
	}
	return result
}

// httpBearerCredentials 对齐 FastAPI HTTPBearer(auto_error=False)：
// Authorization 头按首个空格 partition，param 去首尾空白；
// scheme 大小写不敏感须为 bearer，且 scheme/credentials 均非空
// 才有凭据。返回 (credentials, 是否有凭据)。
func httpBearerCredentials(r *http.Request) (string, bool) {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		return "", false
	}
	scheme, param, _ := strings.Cut(auth, " ")
	creds := strings.TrimSpace(param)
	if scheme == "" || creds == "" {
		return "", false
	}
	if !strings.EqualFold(scheme, "bearer") {
		return "", false
	}
	return creds, true
}

// tokenFromRequest 对齐 auth._token_from_request：返回 (候选, 是否
// 已定）。Python 的语义是「第一个命中的来源定生死」：某来源给出
// 候选（哪怕 strip 后为空串）就不再看后面的来源，校验失败即整体
// 失败，不逐个尝试。
func tokenFromRequest(r *http.Request) (string, bool) {
	t := r.Header.Get("X-Emby-Token")
	if t == "" {
		t = r.Header.Get("X-MediaBrowser-Token")
	}
	if t != "" {
		return strings.TrimSpace(t), true
	}
	fields := ParseEmbyAuthorizationPy(r.Header.Get("X-Emby-Authorization"))
	if tok := strings.TrimSpace(fields["Token"]); tok != "" {
		return tok, true
	}
	auth := r.Header.Get("Authorization")
	if auth == "" {
		auth = r.Header.Get("X-Emby-Authorization")
	}
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "bearer ") {
		return strings.TrimSpace(auth[7:]), true
	}
	if tok := r.URL.Query().Get("api_key"); tok != "" {
		return tok, true
	}
	return "", false
}

// ---- 令牌行与用户全视图 ----

// tokenRowFull 是 emby_api_tokens 的全保真行视图（校验 + 节流写用）。
type tokenRowFull struct {
	ID         int64
	UserID     int64
	DeviceID   string
	LastUsedAt *time.Time
	ExpiresAt  *time.Time
}

// tokenUsable 对齐 play_sign.token_is_usable（行已按未吊销过滤）：
// expires_at 为空 = 永不过期；否则须严格大于当前墙钟。
func tokenUsable(row *tokenRowFull, now time.Time) bool {
	if row == nil {
		return false
	}
	if row.ExpiresAt != nil && !row.ExpiresAt.After(now) {
		return false
	}
	return true
}

func (s *Server) tokenRowByDigest(ctx context.Context, digest string) (*tokenRowFull, error) {
	var row tokenRowFull
	var deviceID *string
	err := s.store.pool.QueryRow(ctx,
		`SELECT id, user_id, device_id, last_used_at, expires_at
		 FROM emby_api_tokens WHERE token = $1 AND is_revoked = false`, digest).
		Scan(&row.ID, &row.UserID, &deviceID, &row.LastUsedAt, &row.ExpiresAt)
	if err != nil {
		return nil, err
	}
	if deviceID != nil {
		row.DeviceID = *deviceID
	}
	return &row, nil
}

// fullUser 是 web_users 的全视图（鉴权全保真路径内部用，含
// password_hash / token_version / emby_username）。
type fullUser struct {
	User
	EmbyUsername string
	PasswordHash string
	TokenVersion int64
}

func (s *Server) userFullByID(ctx context.Context, id int64) (*fullUser, error) {
	var u fullUser
	var embyName, pwHash *string
	var tv *int64
	err := s.store.pool.QueryRow(ctx,
		`SELECT id, username, is_active, is_staff, parent_user_id, admin_role,
		        emby_username, password_hash, token_version
		 FROM web_users WHERE id = $1`, id).
		Scan(&u.ID, &u.Username, &u.IsActive, &u.IsStaff, &u.ParentUserID,
			&u.AdminRole, &embyName, &pwHash, &tv)
	if err != nil {
		return nil, err
	}
	if embyName != nil {
		u.EmbyUsername = *embyName
	}
	if pwHash != nil {
		u.PasswordHash = *pwHash
	}
	if tv != nil {
		u.TokenVersion = *tv
	}
	return &u, nil
}

func hashTokenHex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ---- 5 秒正结论缓存（强化，DV-33） ----

const authPosTTL = 5 * time.Second
const authPosMaxEntries = 10000

type authPosEntry struct {
	user *User
	row  *tokenRowFull
	at   time.Time
}

type authPosCache struct {
	mu sync.Mutex
	m  map[string]*authPosEntry
}

func newAuthPosCache() *authPosCache {
	return &authPosCache{m: map[string]*authPosEntry{}}
}

func (c *authPosCache) get(digest string) (*User, *tokenRowFull, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[digest]
	if !ok || time.Since(e.at) >= authPosTTL {
		return nil, nil, false
	}
	row := *e.row
	return e.user, &row, true
}

func (c *authPosCache) put(digest string, u *User, row *tokenRowFull) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= authPosMaxEntries {
		c.m = map[string]*authPosEntry{}
	}
	cp := *row
	c.m[digest] = &authPosEntry{user: u, row: &cp, at: time.Now()}
}

// ---- client_ip（ratelimit.get_client_ip 全口径） ----

// proxyClientHostFull 对齐 uvicorn ProxyHeadersMiddleware 改写后的
// request.client.host（与 proto 的 proxyClientHost 同口径——Python
// 只有一个 request.client.host）：直连对端在信任集（CLI 默认
// forwarded-allow-ips = "127.0.0.1"）内且带 XFF 时，按
// get_trusted_client_address 改写；否则直连对端。
func proxyClientHostFull(r *http.Request) string {
	peer := r.RemoteAddr
	if h, _, err := net.SplitHostPort(peer); err == nil {
		peer = h
	}
	peer = strings.TrimSpace(peer)
	if peer != "127.0.0.1" {
		return peer
	}
	if vals := r.Header.Values("X-Forwarded-For"); len(vals) > 0 {
		if host := uvicornTrustedClient(strings.Join(vals, ", ")); host != "" {
			return host
		}
	}
	return peer
}

// uvicornTrustedClient 对齐 uvicorn 的
// _TrustedHosts.get_trusted_client_address（信任集 {"127.0.0.1"}）：
// XFF 自右向左取首个不在信任集的主机（条目先剥端口）；全部可信
// 时取首项。S6 对拍实证：XFF "203.0.113.9, 70.0.0.1" 在对端
// 127.0.0.1 时改写结果是 70.0.0.1（最右未信任项），不是首项——
// 单项 XFF 时两口径恰好等价，S1–S5 用例未覆盖多段才未暴露。
func uvicornTrustedClient(xff string) string {
	hosts := strings.Split(xff, ",")
	for i := range hosts {
		hosts[i] = strings.TrimSpace(hosts[i])
	}
	for i := len(hosts) - 1; i >= 0; i-- {
		if host := uvicornParseHostPort(hosts[i]); host != "127.0.0.1" {
			return host
		}
	}
	return uvicornParseHostPort(hosts[0])
}

// uvicornParseHostPort 对齐 uvicorn _parse_host_port：方括号 IPv6
// 取括号内（可带 :port）；恰一个冒号且尾随为整数端口时剥端口；
// 其余原样（不校验 IP 合法性）。
func uvicornParseHostPort(v string) string {
	if strings.HasPrefix(v, "[") {
		if end := strings.Index(v, "]"); end >= 0 {
			return v[1:end]
		}
		return v
	}
	if strings.Count(v, ":") == 1 {
		host, port, _ := strings.Cut(v, ":")
		if _, err := strconv.Atoi(port); err == nil {
			return host
		}
	}
	return v
}

var infraPeerNetsFull = func() []*net.IPNet {
	var nets []*net.IPNet
	for _, cidr := range []string{
		"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16",
		"169.254.0.0/16", "::1/128", "fc00::/7", "fe80::/10",
	} {
		if _, n, err := net.ParseCIDR(cidr); err == nil {
			nets = append(nets, n)
		}
	}
	return nets
}()

func ipInNets(ipStr string, nets []*net.IPNet) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return false
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// trustedProxyNetsFull 对齐 ratelimit._parse_trusted_proxies：
// env TRUSTED_PROXIES（逗号分隔 IP/CIDR，非法项忽略）恒并入
// 127.0.0.0/8 与 ::1/128。
func (s *Server) trustedProxyNetsFull() []*net.IPNet {
	nets := []*net.IPNet{}
	for _, cidr := range []string{"127.0.0.0/8", "::1/128"} {
		if _, n, err := net.ParseCIDR(cidr); err == nil {
			nets = append(nets, n)
		}
	}
	raw := s.cfg.Get("TRUSTED_PROXIES", "")
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "/") {
			if _, n, err := net.ParseCIDR(part); err == nil {
				nets = append(nets, n)
			}
			continue
		}
		if ip := net.ParseIP(part); ip != nil {
			bits := 32
			if ip.To4() == nil {
				bits = 128
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
		}
	}
	return nets
}

// clientIPFull 对齐 ratelimit.get_client_ip（authlog.client_ip 的
// 委托目标）：direct = 改写后的 client.host；direct 既不在可信
// 代理名单也不在自有代理层网段 → 用 direct；可信时取 XFF 首个
// 合法 IP，否则 X-Real-IP 合法值，再回落 direct。
func (s *Server) clientIPFull(r *http.Request) string {
	direct := proxyClientHostFull(r)
	if direct == "" {
		return "unknown"
	}
	if !ipInNets(direct, s.trustedProxyNetsFull()) && !ipInNets(direct, infraPeerNetsFull) {
		return direct
	}
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		first := strings.TrimSpace(strings.SplitN(fwd, ",", 2)[0])
		if first != "" && net.ParseIP(first) != nil {
			return first
		}
	}
	if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" && net.ParseIP(real) != nil {
		return real
	}
	return direct
}

// ClientIP 导出 clientIPFull（协议面登录的限流/锁定/日志取 IP 与
// 此处同一实现，横切只许一套）。
func (s *Server) ClientIP(r *http.Request) string { return s.clientIPFull(r) }

// ---- devices.touch_device ----

const deviceTouchInterval = 300 * time.Second

// touchDeviceFull 对齐 devices.touch_device：设备行不存在或
// last_seen 距今 < 300 秒 → 无操作；否则更新 last_seen_at
// （ip 非空才覆盖 ip）。写失败只记日志（Python 侧异常会 500，
// 此处是校验尾巴的尽力写，与节流写同处理；见 authenticateFull）。
func (s *Server) touchDeviceFull(ctx context.Context, userID int64, deviceID, ip string) {
	if deviceID == "" {
		return
	}
	now := nowWall()
	var lastSeen *time.Time
	err := s.store.pool.QueryRow(ctx,
		`SELECT last_seen_at FROM user_devices WHERE user_id = $1 AND device_id = $2`,
		userID, deviceID).Scan(&lastSeen)
	if err != nil {
		return
	}
	if lastSeen != nil && now.Sub(*lastSeen) < deviceTouchInterval {
		return
	}
	if ip != "" {
		_, err = s.store.pool.Exec(ctx,
			`UPDATE user_devices SET last_seen_at = $1, ip = $2
			 WHERE user_id = $3 AND device_id = $4`, now, ip, userID, deviceID)
	} else {
		_, err = s.store.pool.Exec(ctx,
			`UPDATE user_devices SET last_seen_at = $1
			 WHERE user_id = $2 AND device_id = $3`, now, userID, deviceID)
	}
	if err != nil {
		s.log.Warn("touch_device write failed", "error", err)
	}
}

// ---- resolve_token / get_emby_user 全保真 ----

// resolveTokenFull 对齐 auth.resolve_token：_token_from_request 的
// 唯一候选 → SHA256 查未吊销行 → token_is_usable → 用户存在且
// is_active → touch_device。返回 (user, row, 命中凭据的摘要, 是否命中)。
func (s *Server) resolveTokenFull(ctx context.Context, r *http.Request) (*User, *tokenRowFull, string, bool) {
	cand, decided := tokenFromRequest(r)
	if !decided || cand == "" {
		return nil, nil, "", false
	}
	digest := hashTokenHex(cand)
	if u, row, ok := s.authCache.get(digest); ok {
		return u, row, digest, true
	}
	row, err := s.tokenRowByDigest(ctx, digest)
	if err != nil || !tokenUsable(row, nowWall()) {
		return nil, nil, "", false
	}
	u, err := s.userByID(ctx, row.UserID)
	if err != nil || u == nil || !u.IsActive {
		return nil, nil, "", false
	}
	s.touchDeviceFull(ctx, u.ID, row.DeviceID, s.clientIPFull(r))
	s.authCache.put(digest, u, row)
	return u, row, digest, true
}

// authenticateFull 对齐 auth.get_emby_user 两段式：
//  1. HTTPBearer 腿：Authorization Bearer 凭据查行（可用 + 用户
//     激活）；本腿不做 touch_device。
//  2. 回落 resolve_token（唯一候选定生死 + touch_device）。
//
// 命中后统一做 last_used_at 节流写（EMBY_TOKEN_TOUCH_SECONDS，
// 默认 60 秒；<=0 = 每次都写）。全败回 401 "Invalid access token"。
// DB 读错误按未命中处理（与 S1–S5 既有桥口径一致）。
func (s *Server) authenticateFull(ctx context.Context, r *http.Request) (*User, *httpError) {
	var user *User
	var row *tokenRowFull
	var digest string

	if creds, ok := httpBearerCredentials(r); ok {
		d := hashTokenHex(creds)
		if u, cachedRow, hit := s.authCache.get(d); hit {
			user, row, digest = u, cachedRow, d
		} else if tokenRow, err := s.tokenRowByDigest(ctx, d); err == nil && tokenUsable(tokenRow, nowWall()) {
			if u, err := s.userByID(ctx, tokenRow.UserID); err == nil && u != nil && u.IsActive {
				user, row, digest = u, tokenRow, d
				s.authCache.put(d, u, tokenRow)
			}
		}
	}
	if user == nil {
		if u, tokenRow, d, ok := s.resolveTokenFull(ctx, r); ok {
			user, row, digest = u, tokenRow, d
		}
	}
	if user == nil {
		return nil, &httpError{status: 401, detail: "Invalid access token"}
	}

	// last_used_at 节流写（auth.py 的校验尾巴，两腿共用）。
	now := nowWall()
	interval := s.tokenTouchSeconds
	if interval <= 0 || row.LastUsedAt == nil ||
		now.Sub(*row.LastUsedAt) >= time.Duration(interval*float64(time.Second)) {
		if _, err := s.store.pool.Exec(ctx,
			`UPDATE emby_api_tokens SET last_used_at = $1 WHERE id = $2`,
			now, row.ID); err != nil {
			s.log.Warn("token last_used_at write failed", "error", err)
		} else {
			// 刷新缓存快照里的 last_used_at，避免窗口内重复写。
			row.LastUsedAt = &now
			s.authCache.put(digest, user, row)
		}
	}
	return user, nil
}

// ---- JWT 接触点（security.py：decode_token / 新鲜度 / 吊销） ----

// falsyJSONValue 对齐 Python 真值判定（JSON 值域）：None/False/
// 0/""/[]/{} 为假，其余为真。
func falsyJSONValue(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case bool:
		return !t
	case json.Number:
		f, err := strconv.ParseFloat(t.String(), 64)
		return err == nil && f == 0
	case float64:
		return t == 0
	case string:
		return t == ""
	case []any:
		return len(t) == 0
	case map[string]any:
		return len(t) == 0
	default:
		return false
	}
}

// pyIntLoose 对齐 Python int(v) 的宽容口径（JWT 载荷字段用）：
// 字符串去空白后按十进制解析（允许正负号与数字间单下划线）、
// 浮点向零截断、bool 取 1/0；其余（None/容器/非法串）失败。
func pyIntLoose(v any) (int64, bool) {
	switch t := v.(type) {
	case nil:
		return 0, false
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	case json.Number:
		return pyIntLooseNumber(t.String())
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return 0, false
		}
		if t >= float64(math.MaxInt64) || t < float64(math.MinInt64) {
			return 0, false
		}
		return int64(t), true
	case string:
		return pyIntLooseString(t)
	default:
		return 0, false
	}
}

func pyIntLooseNumber(s string) (int64, bool) {
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i, true
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	if f >= float64(math.MaxInt64) || f < float64(math.MinInt64) {
		return 0, false
	}
	return int64(f), true
}

func pyIntLooseString(s string) (int64, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, false
	}
	neg := false
	if t[0] == '+' || t[0] == '-' {
		neg = t[0] == '-'
		t = t[1:]
	}
	if t == "" {
		return 0, false
	}
	parts := strings.Split(t, "_")
	if len(parts) > 1 {
		for _, p := range parts {
			if p == "" {
				return 0, false
			}
		}
		t = strings.Join(parts, "")
	}
	for _, c := range t {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil {
		return 0, false
	}
	if neg {
		n = -n
	}
	return n, true
}

// jwtDecode 对齐 security.decode_token（python-jose 的 HS256 校验）：
// 三段式、header.alg 须为 HS256、HMAC-SHA256 验签（密钥 =
// SECRET_KEY，与 Python 同源）、载荷须为 JSON 对象；exp 存在时
// 须可转 int 且 exp > 当前时刻（jose 口径：exp <= now 即过期）、
// nbf 存在时不得在未来、iat 存在时须可转 int。类型不符
// expectedType（非空时）→ nil。任何不合 → nil（不区分原因，
// 与 jose 的 JWTError 归一口径一致）。
func (s *Server) jwtDecode(token, expectedType string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(s.secret) == 0 {
		return nil
	}
	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil
	}
	var header map[string]any
	if err := json.Unmarshal(headerRaw, &header); err != nil {
		return nil
	}
	if alg, _ := header["alg"].(string); alg != "HS256" {
		return nil
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil
	}
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(string(payloadRaw)))
	dec.UseNumber()
	var payload map[string]any
	if err := dec.Decode(&payload); err != nil || payload == nil {
		return nil
	}
	now := time.Now().Unix()
	if v, present := payload["exp"]; present {
		exp, ok := pyIntLoose(v)
		if !ok || exp <= now {
			return nil
		}
	}
	if v, present := payload["nbf"]; present {
		nbf, ok := pyIntLoose(v)
		if !ok || nbf > now {
			return nil
		}
	}
	if v, present := payload["iat"]; present {
		if _, ok := pyIntLoose(v); !ok {
			return nil
		}
	}
	if expectedType != "" {
		if typ, _ := payload["type"].(string); typ != expectedType {
			return nil
		}
	}
	return payload
}

// resolveJWTUserID 对齐 security.resolve_jwt_user_id：
// decode_token(access) → int(sub)。
func (s *Server) resolveJWTUserID(token string) (int64, bool) {
	payload := s.jwtDecode(token, "access")
	if payload == nil {
		return 0, false
	}
	return pyIntLoose(payload["sub"])
}

// revokedSet 是吊销肯定结论的进程内缓存（对齐 security 的
// _revoked_cache 口径：只记肯定、上限 10000 满时整体清空）。
type revokedSet struct {
	mu  sync.Mutex
	set map[string]bool
}

func newRevokedSet() *revokedSet { return &revokedSet{set: map[string]bool{}} }

func (c *revokedSet) has(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.set[key]
}

func (c *revokedSet) add(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.set) >= 10000 {
		c.set = map[string]bool{}
	}
	c.set[key] = true
}

// isRevoked 对齐 security.is_jti_revoked / is_family_revoked 的查法：
// 缓存命中直接判；未命中查库；**查库出错 fail-closed**（返回
// error，调用方回 401「凭证校验失败，请重新登录」）。
func (s *Server) isRevoked(ctx context.Context, cache *revokedSet, table, column, key string) (bool, error) {
	if key == "" {
		return false, nil
	}
	if cache.has(key) {
		return true, nil
	}
	var found bool
	err := s.store.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM `+table+` WHERE `+column+` = $1)`, key).Scan(&found)
	if err != nil {
		return false, err
	}
	if found {
		cache.add(key)
	}
	return found, nil
}

// enforceTokenFreshness 对齐 security.enforce_token_freshness：
// 载荷为空 → 401「无效或已过期的凭证」；jti 吊销 → 401「凭证已
// 吊销，请重新登录」；家族吊销 → 401「会话已吊销，请重新登录」；
// tv 与用户 token_version 不符 → 401「密码已变更，请重新登录」。
// 吊销查库失败 fail-closed → 401「凭证校验失败，请重新登录」。
// tv 非法（int() 抛 ValueError）→ Python 侧未捕获 = 500，此处回
// 500（detail 由桥的渲染口径决定）。
func (s *Server) enforceTokenFreshness(ctx context.Context, payload map[string]any, user *fullUser) *httpError {
	if payload == nil {
		return &httpError{status: 401, detail: "无效或已过期的凭证"}
	}
	if jti, _ := payload["jti"].(string); jti != "" {
		revoked, err := s.isRevoked(ctx, s.revokedJTI, "revoked_jwt", "jti", jti)
		if err != nil {
			s.log.Error("revoked_jwt lookup failed, fail-closed", "error", err)
			return &httpError{status: 401, detail: "凭证校验失败，请重新登录"}
		}
		if revoked {
			return &httpError{status: 401, detail: "凭证已吊销，请重新登录"}
		}
	}
	if fid, _ := payload["fid"].(string); fid != "" {
		revoked, err := s.isRevoked(ctx, s.revokedFam, "revoked_token_families", "fid", fid)
		if err != nil {
			s.log.Error("revoked_token_families lookup failed, fail-closed", "error", err)
			return &httpError{status: 401, detail: "凭证校验失败，请重新登录"}
		}
		if revoked {
			return &httpError{status: 401, detail: "会话已吊销，请重新登录"}
		}
	}
	tvRaw := payload["tv"]
	var tv int64
	if falsyJSONValue(tvRaw) {
		tv = 0
	} else if n, ok := pyIntLoose(tvRaw); ok {
		tv = n
	} else {
		// Python int(payload.get("tv", 0) or 0)：真值不可转 int 时
		// ValueError 未被捕获 → 500。
		return &httpError{status: 500, detail: "Internal Server Error"}
	}
	if tv != user.TokenVersion {
		return &httpError{status: 401, detail: "密码已变更，请重新登录"}
	}
	return nil
}

// authenticateMixed 对齐 auth.get_admin_or_emby_user（JWT 接触点
// ①）：Authorization 头去掉全部 "Bearer " 后 strip → JWT 优先
// （resolve_jwt_user_id → 用户激活 → decode + 新鲜度执法，执法
// 抛出的 401 原样返回）；JWT 腿不通 → 回落 resolve_token；
// 全败 401「未提供认证凭证」。
func (s *Server) authenticateMixed(ctx context.Context, r *http.Request) (*User, *httpError) {
	raw := strings.TrimSpace(strings.ReplaceAll(r.Header.Get("Authorization"), "Bearer ", ""))
	if raw != "" {
		if uid, ok := s.resolveJWTUserID(raw); ok {
			fu, err := s.userFullByID(ctx, uid)
			if err == nil && fu != nil && fu.IsActive {
				if payload := s.jwtDecode(raw, "access"); payload != nil {
					if herr := s.enforceTokenFreshness(ctx, payload, fu); herr != nil {
						return nil, herr
					}
					return &fu.User, nil
				}
			}
		}
	}
	if u, _, _, ok := s.resolveTokenFull(ctx, r); ok {
		return u, nil
	}
	return nil, &httpError{status: 401, detail: "未提供认证凭证"}
}

// ---- 门户网页专用令牌（rotate_web_portal_token，规格 B6） ----

const webPortalDeviceID = "aetrix-web-portal"
const webPortalAppName = "Aetrix Web"
const webPortalReuseMinRemaining = 24 * time.Hour

// tokenExpiryDefault 对齐 play_sign.token_expiry_default：
// now + EMBY_TOKEN_TTL_DAYS 天（env 解析口径见 New）。
func (s *Server) tokenExpiryDefault() time.Time {
	return nowWall().Add(time.Duration(s.tokenTTLdays) * 24 * time.Hour)
}

// TokenExpiryDefault 导出 tokenExpiryDefault（协议面 issue_token
// 的 expires_at 与此处同一实现）。
func (s *Server) TokenExpiryDefault() time.Time { return s.tokenExpiryDefault() }

func newTokenPlaintext() (string, error) {
	var b [20]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// NewTokenPlaintext 导出新令牌明文生成（secrets.token_hex(20)：
// 20 字节随机 → 40 位小写 hex；协议面 issue_token 共用）。
func NewTokenPlaintext() (string, error) { return newTokenPlaintext() }

// rotateWebPortalToken 对齐 auth.rotate_web_portal_token：
// currentKey 非空且对得上该用户未吊销的专用行、token_is_usable、
// 剩余有效期 > 24h（永久行视为可复用）→ 原样返回；否则吊销该
// 用户全部未吊销专用行并签发新行。不走 issue_token（无设备
// 登记/黑名单）。返回明文。
func (s *Server) rotateWebPortalToken(ctx context.Context, userID int64, currentKey string) (string, error) {
	now := nowWall()
	if currentKey != "" {
		var row tokenRowFull
		err := s.store.pool.QueryRow(ctx,
			`SELECT id, user_id, device_id, last_used_at, expires_at
			 FROM emby_api_tokens
			 WHERE user_id = $1 AND device_id = $2 AND token = $3 AND is_revoked = false`,
			userID, webPortalDeviceID, hashTokenHex(currentKey)).
			Scan(&row.ID, &row.UserID, &row.DeviceID, &row.LastUsedAt, &row.ExpiresAt)
		if err == nil && tokenUsable(&row, now) &&
			(row.ExpiresAt == nil || row.ExpiresAt.After(now.Add(webPortalReuseMinRemaining))) {
			return currentKey, nil
		}
		if err != nil && err != pgx.ErrNoRows {
			return "", err
		}
	}
	tokenValue, err := newTokenPlaintext()
	if err != nil {
		return "", err
	}
	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`UPDATE emby_api_tokens SET is_revoked = true
		 WHERE user_id = $1 AND device_id = $2 AND is_revoked = false`,
		userID, webPortalDeviceID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO emby_api_tokens
			(token, user_id, device_id, app_name, app_version, last_ip,
			 created_at, last_used_at, is_revoked, expires_at)
		 VALUES ($1, $2, $3, $4, '1.0', NULL, $5, $5, false, $6)`,
		hashTokenHex(tokenValue), userID, webPortalDeviceID, webPortalAppName,
		now, s.tokenExpiryDefault()); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return tokenValue, nil
}
