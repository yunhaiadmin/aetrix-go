package biz

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 本文件是门户 JWT 鉴权的 biz 侧实现（第 6 步 S2 收敛前的第三个接触
// 点，按规格既定安排在本包内落一份）：口径逐条对齐 cedar
// security.py（decode_token / enforce_token_freshness）+
// api/user.py get_current_user + api/admin_core.py get_current_admin +
// admin_roles.py 的角色门。SECRET_KEY 与 Python 同源（env 注入）。

// httpError 是带状态码的 detail 错误（FastAPI HTTPException 形状）。
type httpError struct {
	status int
	detail string
}

func (e *httpError) Error() string { return e.detail }

// webUser 是鉴权与插件面用到的 web_users 子集。
type webUser struct {
	ID           int64
	Username     string
	IsActive     bool
	IsStaff      bool
	AdminRole    string
	TokenVersion int64
	TelegramID   *int64
	TgNotifySeek bool
}

const userCols = `id, username, is_active, is_staff, admin_role, token_version, telegram_id, tg_notify_seek`

func scanWebUser(row interface {
	Scan(dest ...any) error
}) (*webUser, error) {
	u := &webUser{}
	var role *string
	err := row.Scan(&u.ID, &u.Username, &u.IsActive, &u.IsStaff, &role,
		&u.TokenVersion, &u.TelegramID, &u.TgNotifySeek)
	if err != nil {
		return nil, err
	}
	if role != nil {
		u.AdminRole = *role
	}
	return u, nil
}

func (s *Server) userByID(ctx context.Context, id int64) (*webUser, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+userCols+` FROM web_users WHERE id = $1`, id)
	u, err := scanWebUser(row)
	if err != nil {
		return nil, err
	}
	return u, nil
}

// ---- JWT 解码（python-jose HS256 口径，与 readapi jwtDecode 同语义） ----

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

// pyIntLoose 对齐 Python int() 对 JSON 值的宽松转换（字符串去空白、
// 允许数字间下划线、浮点截断）；bool 不可转（与 readapi 同口径）。
func pyIntLoose(v any) (int64, bool) {
	switch t := v.(type) {
	case json.Number:
		if i, err := strconv.ParseInt(t.String(), 10, 64); err == nil {
			return i, true
		}
		f, err := strconv.ParseFloat(t.String(), 64)
		if err != nil {
			return 0, false
		}
		return int64(f), true
	case float64:
		return int64(t), true
	case string:
		return pyIntStrict(t)
	default:
		return 0, false
	}
}

// pyIntStrict 对齐 Python int(str)：首尾空白可、符号可、数字间单个
// 下划线可，其余非法。
func pyIntStrict(s string) (int64, bool) {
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
	digits := strings.ReplaceAll(t, "_", "")
	if digits == "" {
		return 0, false
	}
	// 下划线只许夹在数字之间（Python 口径的近似：首尾与连续下划线非法）。
	if strings.HasPrefix(t, "_") || strings.HasSuffix(t, "_") || strings.Contains(t, "__") {
		return 0, false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, false
	}
	if neg {
		n = -n
	}
	return n, true
}

func falsyJSONValue(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case bool:
		return !t
	case string:
		return t == ""
	case json.Number:
		f, err := t.Float64()
		return err == nil && f == 0
	case float64:
		return t == 0
	}
	return false
}

// ---- 吊销检查（肯定缓存 + 查库，fail-closed） ----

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

func (s *Server) isRevoked(ctx context.Context, cache *revokedSet, table, column, key string) (bool, error) {
	if key == "" {
		return false, nil
	}
	if cache.has(key) {
		return true, nil
	}
	var found bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM `+table+` WHERE `+column+` = $1)`, key).Scan(&found)
	if err != nil {
		return false, err
	}
	if found {
		cache.add(key)
	}
	return found, nil
}

// enforceTokenFreshness 对齐 security.enforce_token_freshness。
func (s *Server) enforceTokenFreshness(ctx context.Context, payload map[string]any, user *webUser) *httpError {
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
		// Python int(...) 的 ValueError 未被捕获 → 500。
		return &httpError{status: 500, detail: "Internal Server Error"}
	}
	if tv != user.TokenVersion {
		return &httpError{status: 401, detail: "密码已变更，请重新登录"}
	}
	return nil
}

// ---- Bearer 提取（HTTPBearer auto_error=False 口径） ----

func bearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return "", false
	}
	scheme, param, found := strings.Cut(h, " ")
	if !found || !strings.EqualFold(scheme, "bearer") {
		return "", false
	}
	return param, true
}

// currentUser 对齐 api/user.py get_current_user。
func (s *Server) currentUser(ctx context.Context, r *http.Request) (*webUser, *httpError) {
	token, ok := bearerToken(r)
	if !ok {
		return nil, &httpError{status: 401, detail: "未提供认证凭证"}
	}
	payload := s.jwtDecode(token, "access")
	if payload == nil {
		return nil, &httpError{status: 401, detail: "无效或已过期的凭证"}
	}
	uid, ok := pyIntLoose(payload["sub"])
	if !ok {
		return nil, &httpError{status: 401, detail: "无效或已过期的凭证"}
	}
	user, err := s.userByID(ctx, uid)
	if err != nil {
		return nil, &httpError{status: 401, detail: "用户不存在"}
	}
	if !user.IsActive {
		return nil, &httpError{status: 403, detail: "用户已被禁用"}
	}
	if herr := s.enforceTokenFreshness(ctx, payload, user); herr != nil {
		return nil, herr
	}
	return user, nil
}

// currentAdmin 对齐 api/admin_core.py get_current_admin（含角色门）。
func (s *Server) currentAdmin(ctx context.Context, r *http.Request) (*webUser, *httpError) {
	token, ok := bearerToken(r)
	if !ok {
		return nil, &httpError{status: 401, detail: "未提供认证凭证"}
	}
	payload := s.jwtDecode(token, "access")
	if payload == nil {
		return nil, &httpError{status: 401, detail: "无效或已过期的凭证"}
	}
	uid, ok := pyIntLoose(payload["sub"])
	if !ok {
		return nil, &httpError{status: 401, detail: "无效或已过期的凭证"}
	}
	user, err := s.userByID(ctx, uid)
	if err != nil || !user.IsStaff {
		return nil, &httpError{status: 403, detail: "需要管理员权限"}
	}
	if !user.IsActive {
		return nil, &httpError{status: 403, detail: "管理员已被禁用"}
	}
	if herr := s.enforceTokenFreshness(ctx, payload, user); herr != nil {
		return nil, herr
	}
	if reason := adminBlockedReason(r.Method, r.URL.Path, user.AdminRole); reason != "" {
		return nil, &httpError{status: 403, detail: reason}
	}
	return user, nil
}

// ---- 管理员角色门（admin_roles.py） ----

const (
	roleSuper    = "super"
	roleOperator = "operator"
	roleViewer   = "viewer"
)

var roleLabels = map[string]string{
	roleSuper:    "超级管理员",
	roleOperator: "运营",
	roleViewer:   "只读审计",
}

func normalizeRole(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case roleSuper, roleOperator, roleViewer:
		return v
	}
	return roleViewer
}

var safeMethods = map[string]bool{"GET": true, "HEAD": true, "OPTIONS": true}

var superOnlyPrefixes = []string{
	"/api/admin/admins",
	"/api/admin/economy/settings",
	"/api/admin/economy/wallet/settings",
	"/api/admin/teams/config",
	"/api/admin/playback/policy",
	"/api/admin/capabilities",
	"/api/admin/share-guard",
	"/api/admin/access-guard",
	"/api/admin/api-keys",
	"/api/admin/auth/magic-link",
	"/api/admin/emby/mounts/rclone/conf",
	"/api/admin/settings/registration",
	"/api/admin/hotlink-config",
	"/api/admin/login-logs/purge",
	"/api/admin/items-dedup-cache-config",
	"/api/admin/transfer-config",
	"/api/admin/emby/scrape/tmdb-keys",
	"/api/admin/emby/scrape/meta-sources/",
}

var superOnlyAllPrefixes = []string{
	"/api/admin/system/backup",
	"/api/admin/license",
}

var superOnlySuffixes = []string{"/rclone-conf"}

// adminBlockedReason 对齐 admin_roles.blocked_reason（None="" 放行）。
func adminBlockedReason(method, path, rawRole string) string {
	role := normalizeRole(rawRole)
	if role == roleViewer && !safeMethods[method] {
		return "当前账号是「只读审计」角色：可以查看，不能修改；需要写权限请让超级管理员调整角色"
	}
	if role != roleSuper {
		for _, p := range superOnlyAllPrefixes {
			if strings.HasPrefix(path, p) {
				return "这一项需要「超级管理员」角色（当前：" + roleLabels[role] + "）"
			}
		}
		for _, suf := range superOnlySuffixes {
			if strings.HasSuffix(path, suf) {
				return "这一项需要「超级管理员」角色（当前：" + roleLabels[role] + "）"
			}
		}
		if !safeMethods[method] {
			for _, p := range superOnlyPrefixes {
				if strings.HasPrefix(path, p) {
					return "这一项需要「超级管理员」角色（当前：" + roleLabels[role] + "）"
				}
			}
		}
	}
	return ""
}
