package biz

import (
	"context"
	"net/http"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件是门户 JWT 鉴权的 biz 侧装配（第 6 步 S2 收敛后）：JWT
// 解码/新鲜度/吊销一律委托 internal/webauth 的唯一实现（与
// readapi/proto 同源），本文件只保留 biz 的用户视图与
// get_current_user / get_current_admin 的流程口径（api/user.py、
// api/admin_core.py）＋ admin_roles.py 的角色门。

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
	// is_active/is_staff 可空口径同 scanFullUser：指针中转扫，
	// NULL 落 false，不让鉴权读行因 NULL 整行失败。
	var isActive, isStaff *bool
	err := row.Scan(&u.ID, &u.Username, &isActive, &isStaff, &role,
		&u.TokenVersion, &u.TelegramID, &u.TgNotifySeek)
	if err != nil {
		return nil, err
	}
	if isActive != nil {
		u.IsActive = *isActive
	}
	if isStaff != nil {
		u.IsStaff = *isStaff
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

// ---- JWT 解码/新鲜度/吊销（委托 internal/webauth 唯一实现） ----

func (s *Server) jwtDecode(token, expectedType string) map[string]any {
	return s.validator.Decode(token, expectedType)
}

// pyIntLoose 是 webauth.PyIntLoose 的包内别名（对齐 Python int()
// 对 JSON 值的宽松转换：字符串去空白、数字间下划线、浮点截断、
// bool 取 1/0）。biz 的 JSON 层数字统一为 PyNum 形态，webauth
// 不认该类型，须先在此解开（否则凡经 ParsePyJSON / 内存 payload
// 拿到的数字都会被判非法——tg-login 的 user_id 即栽在此处）。
func pyIntLoose(v any) (int64, bool) {
	if n, ok := v.(PyNum); ok {
		return n.Int64()
	}
	return webauth.PyIntLoose(v)
}

// pyIntStrict 是 webauth.PyIntFromString 的包内别名（Python
// int(str) 口径）。
func pyIntStrict(s string) (int64, bool) { return webauth.PyIntFromString(s) }

func falsyJSONValue(v any) bool { return webauth.Falsy(v) }

// revokedSet 是 webauth.RevokedSet 的包内别名。
type revokedSet = webauth.RevokedSet

func newRevokedSet() *revokedSet { return webauth.NewRevokedSet() }

func (s *Server) isRevoked(ctx context.Context, cache *revokedSet, table, column, key string) (bool, error) {
	if table == "revoked_jwt" {
		return s.validator.IsJTIRevoked(ctx, key)
	}
	return s.validator.IsFamilyRevoked(ctx, key)
}

// enforceTokenFreshness 对齐 security.enforce_token_freshness
// （实现在 webauth.Validator）。
func (s *Server) enforceTokenFreshness(ctx context.Context, payload map[string]any, user *webUser) *httpError {
	if err := s.validator.EnforceFreshness(ctx, payload, user.TokenVersion); err != nil {
		return &httpError{status: err.Status, detail: err.Detail}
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
