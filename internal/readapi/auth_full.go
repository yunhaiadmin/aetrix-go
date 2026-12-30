package readapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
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
	var isActive, isStaff *bool
	err := s.store.pool.QueryRow(ctx,
		`SELECT id, username, is_active, is_staff, parent_user_id, admin_role,
		        emby_username, password_hash, token_version
		 FROM web_users WHERE id = $1`, id).
		Scan(&u.ID, &u.Username, &isActive, &isStaff, &u.ParentUserID,
			&u.AdminRole, &embyName, &pwHash, &tv)
	if err != nil {
		return nil, err
	}
	// is_active/is_staff 可空口径：NULL 落 false（L-056 同族硬化）。
	if isActive != nil {
		u.IsActive = *isActive
	}
	if isStaff != nil {
		u.IsStaff = *isStaff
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

// evict 删一条正结论（写路径吊销后的同进程一致性：DV-33 的
// 「写路径成功后按 digest 刷新快照」在吊销腿的形态——吊销方
// 进程若不淘汰自己刚写库的吊销，5 秒窗口内会继续放行已吊销
// 令牌，S4 logout-twice 对拍实证）。
func (c *authPosCache) evict(digest string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, digest)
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

// proxyClientHostFull / clientIPFull 已收敛到 internal/webauth
// （S2 横切收口，与 biz/proto 同一实现）；此处只留薄包装，
// trustedProxiesEnv 经 cfg 注入（与 Python os.getenv 同源）。
func proxyClientHostFull(r *http.Request) string { return webauth.ProxyClientHost(r) }

func (s *Server) clientIPFull(r *http.Request) string {
	return webauth.ClientIP(r, s.cfg.Get("TRUSTED_PROXIES", ""))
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
		return nil, &httpError{Status: 401, Detail: "Invalid access token"}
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

// falsyJSONValue / pyIntLoose 已收敛到 internal/webauth（S2）。
func falsyJSONValue(v any) bool { return webauth.Falsy(v) }

func pyIntLoose(v any) (int64, bool) { return webauth.PyIntLoose(v) }

// jwtDecode 已收敛到 internal/webauth.Decode（S2，唯一实现）。
func (s *Server) jwtDecode(token, expectedType string) map[string]any {
	return webauth.Decode(s.secret, token, expectedType)
}

// resolveJWTUserID 已收敛到 internal/webauth.ResolveUserID（S2）。
func (s *Server) resolveJWTUserID(token string) (int64, bool) {
	return webauth.ResolveUserID(s.secret, token)
}

// revokedSet 已收敛到 internal/webauth.RevokedSet（S2）。
type revokedSet = webauth.RevokedSet

func newRevokedSet() *revokedSet { return webauth.NewRevokedSet() }

// isRevoked 已收敛到 internal/webauth.Validator（S2）：缓存命中
// 直接判、未命中查库、查库出错 fail-closed。
func (s *Server) isRevoked(ctx context.Context, cache *revokedSet, table, column, key string) (bool, error) {
	if table == "revoked_jwt" {
		return s.validator.IsJTIRevoked(ctx, key)
	}
	return s.validator.IsFamilyRevoked(ctx, key)
}

// enforceTokenFreshness 已收敛到 internal/webauth.Validator（S2，
// 唯一实现）；此处只做错误形态转换。
func (s *Server) enforceTokenFreshness(ctx context.Context, payload map[string]any, user *fullUser) *httpError {
	if err := s.validator.EnforceFreshness(ctx, payload, user.TokenVersion); err != nil {
		return &httpError{Status: err.Status, Detail: err.Detail}
	}
	return nil
}

// authenticateMixed 对齐 auth.get_admin_or_emby_user（JWT 接触点
// ①）：Authorization 头去掉全部 "Bearer " 后 strip → JWT 优先
// （resolve_jwt_user_id → 用户激活 → decode + 新鲜度执法，执法
// 抛出的 401 原样返回）；JWT 腿不通 → 回落 resolve_token；
// 全败 401「未提供认证凭证」。
func (s *Server) authenticateMixed(ctx context.Context, r *http.Request) (*User, *httpError) {
	raw := httpx.BearerReplaceAll(r)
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
	return nil, &httpError{Status: 401, Detail: "未提供认证凭证"}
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

// reusableWebPortalToken 找该用户已有、未吊销、可用且剩余有效期 >24h
// （永久行视为可复用）的 aetrix-web-portal 行，并由 (userID, rowID) 确定性
// 复算出当时签发的那把明文返回（库里只存 SHA256 摘要；旧随机令牌行复算
// 对不上摘要则跳过）。
func (s *Server) reusableWebPortalToken(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, userID int64, now time.Time) (string, bool, error) {
	rows, err := q.Query(ctx,
		`SELECT id, token, expires_at FROM emby_api_tokens
		 WHERE user_id = $1 AND device_id = $2 AND is_revoked = false
		 ORDER BY id DESC`, userID, webPortalDeviceID)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var stored string
		var exp *time.Time
		if err := rows.Scan(&id, &stored, &exp); err != nil {
			return "", false, err
		}
		// 已过期或剩余 <=24h：不复用（留给下面轮换续期）。
		if exp != nil && !exp.After(now.Add(webPortalReuseMinRemaining)) {
			continue
		}
		cand := webauth.WebPortalTokenPlaintext(s.secret, userID, id)
		if hashTokenHex(cand) == stored {
			return cand, true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	return "", false, nil
}

// rotateWebPortalToken 对齐 auth.rotate_web_portal_token：
// currentKey 非空且对得上该用户未吊销的专用行、token_is_usable、
// 剩余有效期 > 24h（永久行视为可复用）→ 原样返回。
//
// 2026-12-30 修复：currentKey 缺失/对不上时不再「吊销全部+新建」——
// 只要已有未吊销、剩余 >24h 的 aetrix-web-portal 行，就复算同一把明文
// 直接复用返回（多端/多上下文读卡拿到同一把，不互踢、不写爆令牌表）；
// 只有没有可复用行时才吊销旧行并签发新行。新行令牌由 (userID, rowID)
// 经 HMAC 确定性派生（库里只存摘要），以后任何端都能被复算复用。
func (s *Server) rotateWebPortalToken(ctx context.Context, userID int64, currentKey string) (string, error) {
	now := nowWall()
	if currentKey != "" {
		var row tokenRowFull
		// device_id 可空口径：指针中转扫，NULL 按空串落值（R7 硬化，
		// 与 tokenRowByDigest 同口径）。
		var deviceID *string
		err := s.store.pool.QueryRow(ctx,
			`SELECT id, user_id, device_id, last_used_at, expires_at
			 FROM emby_api_tokens
			 WHERE user_id = $1 AND device_id = $2 AND token = $3 AND is_revoked = false`,
			userID, webPortalDeviceID, hashTokenHex(currentKey)).
			Scan(&row.ID, &row.UserID, &deviceID, &row.LastUsedAt, &row.ExpiresAt)
		if deviceID != nil {
			row.DeviceID = *deviceID
		}
		if err == nil && tokenUsable(&row, now) &&
			(row.ExpiresAt == nil || row.ExpiresAt.After(now.Add(webPortalReuseMinRemaining))) {
			return currentKey, nil
		}
		if err != nil && err != pgx.ErrNoRows {
			return "", err
		}
	}
	if key, ok, err := s.reusableWebPortalToken(ctx, s.store.pool, userID, now); err != nil {
		return "", err
	} else if ok {
		return key, nil
	}
	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	// 同一账号并发轮换串行化：锁住用户行，拿到锁后再查一次可复用行。
	var lockedID int64
	if err := tx.QueryRow(ctx, `SELECT id FROM web_users WHERE id = $1 FOR UPDATE`, userID).Scan(&lockedID); err != nil && err != pgx.ErrNoRows {
		return "", err
	}
	if key, ok, err := s.reusableWebPortalToken(ctx, tx, userID, now); err != nil {
		return "", err
	} else if ok {
		return key, nil
	}
	if _, err := tx.Exec(ctx,
		`UPDATE emby_api_tokens SET is_revoked = true
		 WHERE user_id = $1 AND device_id = $2 AND is_revoked = false`,
		userID, webPortalDeviceID); err != nil {
		return "", err
	}
	placeholder, err := newTokenPlaintext()
	if err != nil {
		return "", err
	}
	var newID int64
	if err := tx.QueryRow(ctx,
		`INSERT INTO emby_api_tokens
			(token, user_id, device_id, app_name, app_version, last_ip,
			 created_at, last_used_at, is_revoked, expires_at)
		 VALUES ($1, $2, $3, $4, '1.0', NULL, $5, $5, false, $6)
		 RETURNING id`,
		"pending-"+placeholder, userID, webPortalDeviceID, webPortalAppName,
		now, s.tokenExpiryDefault()).Scan(&newID); err != nil {
		return "", err
	}
	tokenValue := webauth.WebPortalTokenPlaintext(s.secret, userID, newID)
	if _, err := tx.Exec(ctx,
		`UPDATE emby_api_tokens SET token = $1 WHERE id = $2`,
		hashTokenHex(tokenValue), newID); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return tokenValue, nil
}
