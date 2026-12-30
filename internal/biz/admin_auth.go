package biz

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件是 api/admin_auth.py（A4 管理端登录）、api/admin_magic.py
// （A5 免登录链接）、api/admin_login_lockout.py（A6 管理面）与
// api/admins_admin.py（管理员 CRUD）。审计一律走 bizcore
// Audit.Write（同事务或 auditSync，终态与 Python 的 _audit +
// commit 等价）。

// ---- 角色 payload（admin_roles.permission_payload /
// roles_payload） ----

var roleHints = map[string]string{
	roleSuper:    "全部权限：含系统设置、上游 Key（能力中心）、播放与客户端策略、管理员与权限",
	roleOperator: "日常运营：用户 / 订阅 / 订单 / 卡码 / 求片 / 工单 / 媒体库 / 存储来源 / 服务器；不能改系统设置与权限",
	roleViewer:   "只读：能看所有页面与数据，任何修改都会被拒绝（适合审计与排查）",
}

func rolesPayload() []any {
	out := []any{}
	for _, role := range []string{roleSuper, roleOperator, roleViewer} {
		o := newPyObj()
		o.Set("value", role)
		o.Set("label", roleLabels[role])
		o.Set("hint", roleHints[role])
		out = append(out, o)
	}
	return out
}

// issueAdminSession 对齐 admin_magic._issue_admin_session /
// admin_login 的签发形状（无 expires_in、不建 web 会话行）。
func (s *Server) issueAdminSession(user *fullUser) *PyObj {
	fid := webauth.TokenHex(16)
	access := webauth.CreateAccessToken(s.secret, user.ID,
		map[string]any{"username": user.Username, "staff": true},
		user.TokenVersion, fid, s.accessTokenMinutes())
	// refresh JWT 有效期不许超过家族绝对到期（签发时刻 + 绝对 TTL；
	// 管理端会话不建 web 会话行，以 JWT 有效期本身为上限）。
	refresh := webauth.CreateRefreshTokenTTL(s.secret, user.ID, user.TokenVersion, fid,
		s.refreshTokenTTL(s.sessionAbsoluteExpiresAt(webauth.NowWall())))
	role := normalizeRole(user.AdminRole)
	uobj := newPyObj()
	uobj.Set("id", PyNum{Raw: itoa64(user.ID)})
	uobj.Set("username", user.Username)
	uobj.Set("is_staff", true)
	uobj.Set("admin_role", role)
	uobj.Set("role_label", roleLabels[role])
	uobj.Set("can_write", role != roleViewer)
	uobj.Set("is_super", role == roleSuper)
	out := newPyObj()
	out.Set("access_token", access)
	out.Set("refresh_token", refresh)
	out.Set("token_type", "bearer")
	out.Set("user", uobj)
	return out
}

// ---- A4 管理端登录 ----

func (s *Server) hAdminLogin(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("username"),
		reqStrField("password"),
	})
	if !ok {
		return
	}
	reqUsername, _ := vals["username"].(string)
	reqPassword, _ := vals["password"].(string)
	ip := s.clientIPFull(r)
	logIP := s.authlogClientIP(r)
	ua := requestUserAgent(r)
	if allowed, retry := s.limiter.Check("admin_login:"+ip, 8, 60); !allowed {
		s.recordEvent(ctx, loginEvent{
			Username: strings.TrimSpace(reqUsername), IP: logIP, Agent: ua,
			Success: false, Reason: "admin_login_failed",
			Detail: fmt.Sprintf("尝试过于频繁，已限流（%ds）", retry),
		})
		writeDetail(w, 429, "尝试过于频繁，请稍后再试")
		return
	}
	cfg := s.lockoutConfig(ctx)
	if blocked, retry := s.lockout.Check("admin", reqUsername, ip, cfg); blocked {
		s.recordEvent(ctx, loginEvent{
			Username: strings.TrimSpace(reqUsername), IP: logIP, Agent: ua,
			Success: false, Reason: "admin_login_failed",
			Detail: fmt.Sprintf("登录失败次数过多，已临时锁定（%ds）", retry),
		})
		writeDetail(w, 429, "登录失败次数过多，请稍后再试")
		return
	}
	user := s.fullUserByUsernameOpt(ctx, strings.TrimSpace(reqUsername))
	passwordOK := false
	if user == nil {
		webauth.VerifyPassword(reqPassword, webauth.DummyPasswordHash)
	} else {
		passwordOK = webauth.VerifyPassword(reqPassword, user.PasswordHash)
	}
	if !passwordOK {
		s.lockout.RecordFailure("admin", reqUsername, ip, cfg)
		var uid *int64
		if user != nil {
			uid = &user.ID
		}
		s.recordEvent(ctx, loginEvent{
			UserID: uid, Username: strings.TrimSpace(reqUsername), IP: logIP, Agent: ua,
			Success: false, Reason: "admin_login_failed", Detail: "用户名或密码错误",
		})
		writeDetail(w, 401, "用户名或密码错误")
		return
	}
	if !user.IsStaff {
		s.recordEvent(ctx, loginEvent{
			UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
			Success: false, Reason: "admin_login_failed",
			Detail: "账号没有管理员权限（尝试登录后台）",
		})
		writeDetail(w, 401, "用户名或密码错误")
		return
	}
	if !user.IsActive {
		s.recordEvent(ctx, loginEvent{
			UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
			Success: false, Reason: "admin_login_failed", Detail: "账号已被禁用",
		})
		writeDetail(w, 401, "用户名或密码错误")
		return
	}
	s.touchLastLogin(ctx, user.ID)
	s.recordEvent(ctx, loginEvent{
		UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
		Success: true, Reason: "admin_login",
	})
	s.lockout.RecordSuccess("admin", user.Username)
	writeJSON(w, 200, s.issueAdminSession(user))
}

func (s *Server) hAdminMe(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	role := normalizeRole(admin.AdminRole)
	createdAt := ""
	if full := s.fullUserByIDOpt(ctx, admin.ID); full != nil && full.CreatedAt != nil {
		createdAt = pyISO(*full.CreatedAt)
	}
	out := newPyObj()
	out.Set("id", PyNum{Raw: itoa64(admin.ID)})
	out.Set("username", admin.Username)
	out.Set("is_staff", true)
	out.Set("created_at", createdAt)
	out.Set("admin_role", role)
	out.Set("role_label", roleLabels[role])
	out.Set("can_write", role != roleViewer)
	out.Set("is_super", role == roleSuper)
	writeJSON(w, 200, out)
}

func (s *Server) hAdminChangePassword(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("old_password"),
		reqStrField("new_password"),
	})
	if !ok {
		return
	}
	ip := s.clientIPFull(r)
	if allowed, _ := s.limiter.Check("admin_change_password:"+ip+":"+itoa64(admin.ID), 8, 60); !allowed {
		writeDetail(w, 429, "尝试过于频繁，请稍后再试")
		return
	}
	full := s.fullUserByIDOpt(ctx, admin.ID)
	if full == nil {
		writeCodedError(w, http.StatusInternalServerError, "admin_change_password_full_user_lookup_failed", "内部错误")
		return
	}
	oldPassword, _ := vals["old_password"].(string)
	newPassword, _ := vals["new_password"].(string)
	// 新密码 8–64 字节（集中校验 checkPasswordBytes，与改密/
	// 找回确认同一口径；原 strField(8, 64) 按码点计，多字节
	// 密码会误放行超长/误拦短码）。
	if err := checkPasswordBytes(newPassword); err != nil {
		writeDetail(w, 400, err.Error())
		return
	}
	if !webauth.VerifyPassword(oldPassword, full.PasswordHash) {
		s.recordEvent(ctx, loginEvent{
			UserID: &full.ID, Username: full.Username, IP: s.authlogClientIP(r),
			Agent: requestUserAgent(r), Success: false,
			Reason: "admin_password_change_failed", Detail: "原密码错误",
		})
		writeDetail(w, 400, "原密码错误")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := s.applyPasswordChangeTx(ctx, tx, full, newPassword); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	targetType := "self"
	if err := s.core.Audit.Write(ctx, tx, &full.ID, "admin_change_password",
		&targetType, &full.ID, nil, nil); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "密码修改成功")
	// 改密已吊销全部 Emby 令牌；图片鉴权 Cookie 一并清除。
	webauth.ClearImageCookie(w, r)
	writeJSON(w, 200, out)
}

func (s *Server) hAdminLogout(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		optStrField("refresh_token", -1),
	})
	if !ok {
		return
	}
	s.auditSync(ctx, admin.ID, "admin_logout", "self", &admin.ID, nil, "")
	auth := r.Header.Get("Authorization")
	token := ""
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		token = auth[7:]
	}
	if token != "" {
		if payload := s.jwtDecode(token, "access"); payload != nil {
			if jti, _ := payload["jti"].(string); jti != "" {
				webauth.RevokeJTI(ctx, s.pool, s.revokedJTI, jti, admin.ID, "admin_logout")
			}
		}
	}
	if raw, present := vals["refresh_token"]; present && raw != nil {
		if refreshToken, _ := raw.(string); refreshToken != "" {
			if payload := s.jwtDecode(refreshToken, "refresh"); payload != nil {
				if subID, ok := pyIntLoose(payload["sub"]); ok && subID == admin.ID {
					if jti, _ := payload["jti"].(string); jti != "" {
						webauth.RevokeJTI(ctx, s.pool, s.revokedJTI, jti, admin.ID, "admin_logout")
					}
				}
			}
		}
	}
	now := nowNaive()
	if _, err := s.pool.Exec(ctx,
		`UPDATE web_users SET token_version = coalesce(token_version, 0) + 1,
			updated_at = $2 WHERE id = $1`, admin.ID, now); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "已登出")
	webauth.ClearImageCookie(w, r)
	writeJSON(w, 200, out)
}

// ---- A5 免登录链接 ----

// issueExchangeCode 对齐 admin_magic.issue_exchange_code：
// 60 秒一次性交换码，哈希落库，自带提交。
func (s *Server) issueExchangeCode(ctx context.Context, userID int64, ip string) (string, error) {
	code, err := tokenURLSafe(32)
	if err != nil {
		return "", err
	}
	now := nowNaive()
	_, err = s.pool.Exec(ctx,
		`INSERT INTO admin_magic_exchange_codes (admin_user_id, code_hash,
			created_at, expires_at, used_at, request_ip)
		 VALUES ($1, $2, $3, $4, NULL, $5)`,
		userID, sha256Hex(code), now, now.Add(60*time.Second),
		emptyToNil(truncRunes(ip, 64)))
	if err != nil {
		return "", err
	}
	return code, nil
}

type magicLinkRow struct {
	id          int64
	adminUserID int64
	tokenHash   string
	isActive    bool
	createdAt   *time.Time
	lastUsedAt  *time.Time
}

func (s *Server) magicLinkByHash(ctx context.Context, hash string) *magicLinkRow {
	var row magicLinkRow
	err := s.pool.QueryRow(ctx,
		`SELECT id, admin_user_id, token_hash, is_active, created_at, last_used_at
		 FROM admin_magic_links WHERE token_hash = $1`, hash).
		Scan(&row.id, &row.adminUserID, &row.tokenHash, &row.isActive,
			&row.createdAt, &row.lastUsedAt)
	if err != nil {
		return nil
	}
	if subtle.ConstantTimeCompare([]byte(row.tokenHash), []byte(hash)) != 1 {
		return nil
	}
	if !row.isActive {
		return nil
	}
	return &row
}

func (s *Server) magicLinkByAdmin(ctx context.Context, adminID int64) *magicLinkRow {
	var row magicLinkRow
	err := s.pool.QueryRow(ctx,
		`SELECT id, admin_user_id, token_hash, is_active, created_at, last_used_at
		 FROM admin_magic_links WHERE admin_user_id = $1`, adminID).
		Scan(&row.id, &row.adminUserID, &row.tokenHash, &row.isActive,
			&row.createdAt, &row.lastUsedAt)
	if err != nil {
		return nil
	}
	return &row
}

func (s *Server) hMagicLogin(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	key := r.URL.Query().Get("key")
	ip := s.clientIPFull(r)
	logIP := s.authlogClientIP(r)
	ua := requestUserAgent(r)
	allowed, _ := s.limiter.Check("admin_magic_login:"+ip, 5, 60)
	var link *magicLinkRow
	if allowed {
		link = s.magicLinkByHash(ctx, sha256Hex(key))
	}
	var user *fullUser
	if link != nil {
		candidate := s.fullUserByIDOpt(ctx, link.adminUserID)
		if candidate != nil && candidate.IsStaff && candidate.IsActive {
			user = candidate
		}
	}
	if link == nil || user == nil {
		var uid *int64
		if link != nil {
			uid = &link.adminUserID
		}
		s.recordEvent(ctx, loginEvent{
			UserID: uid, IP: logIP, Agent: ua, Success: false,
			Reason: "admin_magic_login_failed", Detail: "免登录链接校验未通过",
		})
		writeDetail(w, 404, "Not Found")
		return
	}
	code, err := s.issueExchangeCode(ctx, user.ID, ip)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	w.Header().Set("Location", "/admin/#magic="+code)
	w.WriteHeader(302)
}

func (s *Server) hMagicExchange(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("code"),
	})
	if !ok {
		return
	}
	code, _ := vals["code"].(string)
	ip := s.clientIPFull(r)
	logIP := s.authlogClientIP(r)
	ua := requestUserAgent(r)
	allowed, _ := s.limiter.Check("admin_magic_exchange:"+ip, 5, 60)

	fail := func(rowUserID *int64) {
		s.recordEvent(ctx, loginEvent{
			UserID: rowUserID, IP: logIP, Agent: ua, Success: false,
			Reason: "admin_magic_login_failed", Detail: "免登录交换码校验未通过",
		})
		writeDetail(w, 401, "登录链接无效或已过期")
	}

	var rowID, rowUserID int64
	var rowExpires *time.Time
	rowFound := false
	if allowed && code != "" {
		digest := sha256Hex(strings.TrimSpace(code))
		err := s.pool.QueryRow(ctx,
			`SELECT id, admin_user_id, code_hash, expires_at
			 FROM admin_magic_exchange_codes
			 WHERE code_hash = $1 AND used_at IS NULL`, digest).
			Scan(&rowID, &rowUserID, new(string), &rowExpires)
		if err == nil {
			rowFound = true
		}
	}
	var user *fullUser
	now := nowNaive()
	if rowFound && rowExpires != nil && rowExpires.After(now) {
		candidate := s.fullUserByIDOpt(ctx, rowUserID)
		if candidate != nil && candidate.IsStaff && candidate.IsActive {
			user = candidate
		}
	}
	if !rowFound || user == nil {
		var uid *int64
		if rowFound {
			uid = &rowUserID
		}
		fail(uid)
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	tag, err := tx.Exec(ctx,
		`UPDATE admin_magic_exchange_codes SET used_at = $2
		 WHERE id = $1 AND used_at IS NULL`, rowID, now)
	if err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if tag.RowsAffected() != 1 {
		tx.Rollback(ctx)
		fail(&rowUserID)
		return
	}
	if _, err := tx.Exec(ctx,
		`UPDATE admin_magic_links SET last_used_at = $2 WHERE admin_user_id = $1`,
		user.ID, now); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if _, err := tx.Exec(ctx,
		`UPDATE web_users SET last_login_at = $2, updated_at = $2 WHERE id = $1`,
		user.ID, now); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	targetType := "self"
	details := newPyObj()
	details.Set("via", "magic_link")
	if err := s.core.Audit.Write(ctx, tx, &user.ID, "admin_magic_login",
		&targetType, &user.ID, details, &ip); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	s.recordEvent(ctx, loginEvent{
		UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
		Success: true, Reason: "admin_magic_login",
	})
	writeJSON(w, 200, s.issueAdminSession(user))
}

func (s *Server) hMagicLinkStatus(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	link := s.magicLinkByAdmin(ctx, admin.ID)
	state := "none"
	var createdAt, lastUsedAt *time.Time
	if link != nil {
		if link.isActive {
			state = "active"
		} else {
			state = "disabled"
		}
		createdAt = link.createdAt
		lastUsedAt = link.lastUsedAt
	}
	out := newPyObj()
	out.Set("state", state)
	out.Set("username", admin.Username)
	out.Set("created_at", isoOrNil(createdAt))
	out.Set("last_used_at", isoOrNil(lastUsedAt))
	writeJSON(w, 200, out)
}

func (s *Server) hMagicLinkGenerate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	raw, err := tokenURLSafe(32)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	now := nowNaive()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO admin_magic_links (admin_user_id, token_hash, is_active,
			created_at, last_used_at)
		 VALUES ($1, $2, true, $3, NULL)
		 ON CONFLICT (admin_user_id) DO UPDATE
		 SET token_hash = EXCLUDED.token_hash, is_active = true,
			created_at = EXCLUDED.created_at, last_used_at = NULL`,
		admin.ID, sha256Hex(raw), now); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	targetType := "self"
	ip := s.clientIPFull(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "admin_magic_link_generate",
		&targetType, &admin.ID, nil, &ip); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	base := s.siteBaseURL(ctx)
	out := newPyObj()
	out.Set("url", base+"/api/admin/magic-login?key="+raw)
	writeJSON(w, 200, out)
}

func (s *Server) hMagicLinkDisable(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	link := s.magicLinkByAdmin(ctx, admin.ID)
	if link != nil && link.isActive {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if _, err := tx.Exec(ctx,
			`UPDATE admin_magic_links SET is_active = false WHERE id = $1`,
			link.id); err != nil {
			tx.Rollback(ctx)
			s.acctSecDetail(w, err)
			return
		}
		targetType := "self"
		ip := s.clientIPFull(r)
		if err := s.core.Audit.Write(ctx, tx, &admin.ID, "admin_magic_link_disable",
			&targetType, &admin.ID, nil, &ip); err != nil {
			tx.Rollback(ctx)
			s.acctSecDetail(w, err)
			return
		}
		if err := tx.Commit(ctx); err != nil {
			s.acctSecDetail(w, err)
			return
		}
	}
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, 200, out)
}

// siteBaseURL 对齐 config_store.read_value(site_url) or
// read_value(site_base_url)，去尾 /。
func (s *Server) siteBaseURL(ctx context.Context) string {
	base := ""
	if v, err := s.configValueDirect(ctx, s.pool, "site_url"); err == nil && v != nil {
		base = *v
	}
	if base == "" {
		if v, err := s.configValueDirect(ctx, s.pool, "site_base_url"); err == nil && v != nil {
			base = *v
		}
	}
	return strings.TrimRight(base, "/")
}

// ---- A6 登录锁定管理面 ----

func lockoutPayload(cfg webauth.LockoutConfig) *PyObj {
	out := newPyObj()
	out.Set("enabled", cfg.Enabled)
	out.Set("account_max_failures", PyNum{Raw: itoa64(int64(cfg.AccountMax))})
	out.Set("ip_max_failures", PyNum{Raw: itoa64(int64(cfg.IPMax))})
	out.Set("window_sec", PyNum{Raw: itoa64(int64(cfg.WindowSec))})
	out.Set("lock_sec", PyNum{Raw: itoa64(int64(cfg.LockSec))})
	return out
}

func (s *Server) hLoginLockoutGet(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	if _, herr := s.currentAdmin(ctx, r); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, 200, lockoutPayload(s.lockoutConfig(ctx)))
}

var lockoutDescriptions = map[string]string{
	"login_lockout_enabled":              "登录失败锁定总开关（默认开）",
	"login_lockout_account_max_failures": "登录失败锁定：账号维度阈值（窗口内失败次数）",
	"login_lockout_ip_max_failures":      "登录失败锁定：IP 维度阈值（窗口内失败次数）",
	"login_lockout_window_sec":           "登录失败锁定：失败计数窗口（秒）",
	"login_lockout_lock_sec":             "登录失败锁定：锁定持续时间（秒）",
}

// saveConfigValues 对齐 config_service.save_config 的落库段：
// 整批 upsert（description 仅新行），写后失效 bizcfg 缓存。
func (s *Server) saveConfigValues(ctx context.Context, values [][2]string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	now := nowNaive()
	for _, kv := range values {
		desc := lockoutDescriptions[kv[0]]
		if _, err := tx.Exec(ctx,
			`INSERT INTO system_configs (key, value, description, updated_at)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (key) DO UPDATE
			 SET value = EXCLUDED.value, updated_at = EXCLUDED.updated_at`,
			kv[0], kv[1], desc, now); err != nil {
			tx.Rollback(ctx)
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	for _, kv := range values {
		s.cfg.Invalidate(kv[0])
	}
	return nil
}

func (s *Server) hLoginLockoutPut(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		boolField("enabled", true),
		intField("account_max_failures", 10, true),
		intField("ip_max_failures", 30, true),
		intField("window_sec", 900, true),
		intField("lock_sec", 900, true),
	})
	if !ok {
		return
	}
	enabled, _ := vals["enabled"].(bool)
	accountMax, _ := vals["account_max_failures"].(int64)
	ipMax, _ := vals["ip_max_failures"].(int64)
	windowSec, _ := vals["window_sec"].(int64)
	lockSec, _ := vals["lock_sec"].(int64)
	for _, chk := range []struct {
		name string
		v    int64
		lo   int64
		hi   int64
	}{
		{"account_max_failures", accountMax, 1, 1000},
		{"ip_max_failures", ipMax, 1, 1000},
		{"window_sec", windowSec, 60, 86400},
		{"lock_sec", lockSec, 60, 86400},
	} {
		if chk.v < chk.lo || chk.v > chk.hi {
			writeDetail(w, 400, fmt.Sprintf("%s 必须在 %d~%d 之间", chk.name, chk.lo, chk.hi))
			return
		}
	}
	enabledStr := "false"
	if enabled {
		enabledStr = "true"
	}
	values := [][2]string{
		{"login_lockout_enabled", enabledStr},
		{"login_lockout_account_max_failures", itoa64(accountMax)},
		{"login_lockout_ip_max_failures", itoa64(ipMax)},
		{"login_lockout_window_sec", itoa64(windowSec)},
		{"login_lockout_lock_sec", itoa64(lockSec)},
	}
	// Python 读回口径复刻（DV-53）：cedar 的 SessionLocal 是
	// autoflush=False，save_config 新增的行在 _payload 查询时
	// 仍是 pending、查不到，于是「写前不存在的键」在 PUT 响应
	// 里回的是写前生效值（缺行即默认值）；已存键走 identity
	// map 才回新值。写已落库、后续 GET 与守卫读到的都是新值，
	// 仅此响应的读回带这一偏差——Go 逐形对齐：先记写前存在
	// 性与写前生效值，响应按存在性拼。
	preCfg := s.lockoutConfig(ctx)
	existed := map[string]bool{}
	if rows, err := s.pool.Query(ctx,
		`SELECT key FROM system_configs WHERE key = ANY($1)`,
		[]string{"login_lockout_enabled", "login_lockout_account_max_failures",
			"login_lockout_ip_max_failures", "login_lockout_window_sec",
			"login_lockout_lock_sec"}); err == nil {
		defer rows.Close()
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err == nil {
				existed[k] = true
			}
		}
	}
	if err := s.saveConfigValues(ctx, values); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	respCfg := webauth.LockoutConfig{
		Enabled: enabled, AccountMax: int(accountMax), IPMax: int(ipMax),
		WindowSec: int(windowSec), LockSec: int(lockSec),
	}
	if !existed["login_lockout_enabled"] {
		respCfg.Enabled = preCfg.Enabled
	}
	if !existed["login_lockout_account_max_failures"] {
		respCfg.AccountMax = preCfg.AccountMax
	}
	if !existed["login_lockout_ip_max_failures"] {
		respCfg.IPMax = preCfg.IPMax
	}
	if !existed["login_lockout_window_sec"] {
		respCfg.WindowSec = preCfg.WindowSec
	}
	if !existed["login_lockout_lock_sec"] {
		respCfg.LockSec = preCfg.LockSec
	}
	payload := lockoutPayload(respCfg)
	saved := []any{"login_lockout_enabled", "login_lockout_account_max_failures",
		"login_lockout_ip_max_failures", "login_lockout_window_sec", "login_lockout_lock_sec"}
	details := newPyObj()
	details.Set("keys", saved)
	details.Set("enabled", respCfg.Enabled)
	rawHost := clientIP(r)
	targetType := "system"
	if err := func() error {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		if err := s.core.Audit.Write(ctx, tx, &admin.ID, "login_lockout_update_config",
			&targetType, nil, details, &rawHost); err != nil {
			tx.Rollback(ctx)
			return err
		}
		return tx.Commit(ctx)
	}(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, 200, payload)
}

// ---- 管理员 CRUD ----

func serializeAdmin(u *fullUser) *PyObj {
	role := normalizeRole(u.AdminRole)
	out := newPyObj()
	out.Set("id", PyNum{Raw: itoa64(u.ID)})
	out.Set("username", u.Username)
	out.Set("email", u.Email)
	out.Set("is_active", u.IsActive)
	out.Set("admin_role", role)
	out.Set("role_label", roleLabels[role])
	out.Set("last_login_at", isoOrNil(u.LastLoginAt))
	out.Set("created_at", isoOrNil(u.CreatedAt))
	return out
}

func (s *Server) listStaffUsers(ctx context.Context) ([]*fullUser, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+fullUserCols+` FROM web_users WHERE is_staff = true ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*fullUser
	for rows.Next() {
		u, err := scanFullUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Server) hAdminsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	users, err := s.listStaffUsers(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	admins := []any{}
	superCount := 0
	for _, u := range users {
		admins = append(admins, serializeAdmin(u))
		if normalizeRole(u.AdminRole) == roleSuper {
			superCount++
		}
	}
	me := newPyObj()
	me.Set("id", PyNum{Raw: itoa64(admin.ID)})
	me.Set("admin_role", normalizeRole(admin.AdminRole))
	out := newPyObj()
	out.Set("admins", admins)
	out.Set("roles", rolesPayload())
	out.Set("me", me)
	out.Set("super_count", PyNum{Raw: itoa64(int64(superCount))})
	out.Set("limit", PyNum{Raw: "50"})
	writeJSON(w, 200, out)
}

func parseAdminRole(raw string) (string, bool) {
	role := strings.ToLower(strings.TrimSpace(raw))
	switch role {
	case roleSuper, roleOperator, roleViewer:
		return role, true
	}
	return "", false
}

func (s *Server) hAdminsCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		optStrField("username", -1),
		optStrField("email", -1),
		defStrField("role", "operator", -1, -1),
	})
	if !ok {
		return
	}
	roleRaw, _ := vals["role"].(string)
	role, valid := parseAdminRole(roleRaw)
	if !valid {
		writeDetail(w, 400, "角色只能是 super / operator / viewer")
		return
	}
	username, _ := vals["username"].(string)
	email, _ := vals["email"].(string)
	username = strings.TrimSpace(username)
	email = strings.TrimSpace(email)
	if username == "" && email == "" {
		writeDetail(w, 400, "请填写用户名或邮箱")
		return
	}
	var byName, byEmail *fullUser
	if username != "" {
		byName = s.fullUserByUsernameOpt(ctx, username)
	}
	if email != "" {
		uid, err := s.userIDByEmailCI(ctx, email)
		if err == nil {
			byEmail = s.fullUserByIDOpt(ctx, uid)
		}
	}
	var target *fullUser
	switch {
	case byName != nil && byEmail != nil:
		if byName.ID != byEmail.ID {
			writeDetail(w, 400, "用户名与邮箱没有命中同一账号，请检查后重试")
			return
		}
		target = byName
	case byName != nil:
		target = byName
	default:
		target = byEmail
	}
	if target == nil {
		writeDetail(w, 404, "找不到这个账号（需要先在站点注册）")
		return
	}
	if target.IsStaff {
		writeDetail(w, 400, fmt.Sprintf("「%s」已经是管理员了", target.Username))
		return
	}
	staff, err := s.listStaffUsers(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if len(staff) >= 50 {
		writeDetail(w, 400, "管理员已达上限（50 个）")
		return
	}
	if !target.IsActive {
		writeDetail(w, 400, fmt.Sprintf("「%s」已被停用：先在「用户」页启用，再授予管理员", target.Username))
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	now := nowNaive()
	if _, err := tx.Exec(ctx,
		`UPDATE web_users SET is_staff = true, admin_role = $2, updated_at = $3
		 WHERE id = $1`, target.ID, role, now); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	targetType := "user"
	details := newPyObj()
	details.Set("username", target.Username)
	details.Set("role", role)
	ip := s.clientIPFull(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "admin_grant",
		&targetType, &target.ID, details, &ip); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	target.IsStaff = true
	target.AdminRole = role
	out := newPyObj()
	out.Set("success", true)
	out.Set("admin", serializeAdmin(target))
	writeJSON(w, 200, out)
}

// lockedLoginableSuperCount 在 tx 内锁全部 staff 行并计数
// 「可登录 super」（role=super 且 is_active）。
func lockedLoginableSuperCount(ctx context.Context, tx pgx.Tx) (int, error) {
	rows, err := tx.Query(ctx,
		`SELECT admin_role, is_active FROM web_users
		 WHERE is_staff = true ORDER BY id FOR UPDATE`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var role *string
		// is_active 可空（审计 R6）：指针中转扫，NULL 按
		// Python falsy 不计入可登录 super——曾扫进普通 bool，
		// 任一 staff 行 NULL 即整次计数报错。
		var activePtr *bool
		if err := rows.Scan(&role, &activePtr); err != nil {
			return 0, err
		}
		active := activePtr != nil && *activePtr
		raw := ""
		if role != nil {
			raw = *role
		}
		if normalizeRole(raw) == roleSuper && active {
			count++
		}
	}
	return count, rows.Err()
}

func (s *Server) hAdminsUpdate(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, ok := parseIntParam(w, params["user_id"], []any{"path", "user_id"})
	if !ok {
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		optStrField("role", -1),
		optBoolField("is_active"),
	})
	if !ok {
		return
	}
	target := s.fullUserByIDOpt(ctx, userID)
	if target == nil {
		writeDetail(w, 404, "用户不存在")
		return
	}
	if !target.IsStaff {
		writeDetail(w, 400, "这个账号不是管理员")
		return
	}
	if target.ID == admin.ID {
		writeDetail(w, 400, "不能修改自己的角色或状态（避免把自己关在门外）")
		return
	}
	var newRole *string
	if raw, present := vals["role"]; present && raw != nil {
		roleStr, _ := raw.(string)
		role, valid := parseAdminRole(roleStr)
		if !valid {
			writeDetail(w, 400, "角色只能是 super / operator / viewer")
			return
		}
		if role != normalizeRole(target.AdminRole) {
			newRole = &role
		}
	}
	var newActive *bool
	if raw, present := vals["is_active"]; present && raw != nil {
		b, _ := raw.(bool)
		if b != target.IsActive {
			newActive = &b
		}
	}
	if newRole == nil && newActive == nil {
		out := newPyObj()
		out.Set("success", true)
		out.Set("changed", newPyObj())
		out.Set("admin", serializeAdmin(target))
		writeJSON(w, 200, out)
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	// super 守卫：目标当前是可登录 super 且本次变更会让它失去
	// super 或被停用时，须保证改后仍有可登录 super。
	losesSuper := newRole != nil && *newRole != roleSuper
	deactivates := newActive != nil && !*newActive
	if normalizeRole(target.AdminRole) == roleSuper && target.IsActive && (losesSuper || deactivates) {
		count, err := lockedLoginableSuperCount(ctx, tx)
		if err != nil {
			tx.Rollback(ctx)
			s.acctSecDetail(w, err)
			return
		}
		if count <= 1 {
			tx.Rollback(ctx)
			writeDetail(w, 400, "至少要保留一个可登录的超级管理员：请先给别的账号授予超级管理员")
			return
		}
	}
	changed := newPyObj()
	now := nowNaive()
	if newRole != nil {
		if _, err := tx.Exec(ctx,
			`UPDATE web_users SET admin_role = $2, updated_at = $3 WHERE id = $1`,
			target.ID, *newRole, now); err != nil {
			tx.Rollback(ctx)
			s.acctSecDetail(w, err)
			return
		}
		changed.Set("role", *newRole)
		target.AdminRole = *newRole
	}
	if newActive != nil {
		if _, err := tx.Exec(ctx,
			`UPDATE web_users SET is_active = $2, updated_at = $3 WHERE id = $1`,
			target.ID, *newActive, now); err != nil {
			tx.Rollback(ctx)
			s.acctSecDetail(w, err)
			return
		}
		changed.Set("is_active", *newActive)
		target.IsActive = *newActive
		if !*newActive {
			if _, err := tx.Exec(ctx,
				`UPDATE emby_api_tokens SET is_revoked = true WHERE user_id = $1`,
				target.ID); err != nil {
				tx.Rollback(ctx)
				s.acctSecDetail(w, err)
				return
			}
			if _, err := tx.Exec(ctx,
				`UPDATE web_users SET token_version = coalesce(token_version, 0) + 1
				 WHERE id = $1`, target.ID); err != nil {
				tx.Rollback(ctx)
				s.acctSecDetail(w, err)
				return
			}
		}
	}
	targetType := "user"
	details := newPyObj()
	details.Set("username", target.Username)
	for _, k := range changed.Keys {
		details.Set(k, changed.Vals[k])
	}
	ip := s.clientIPFull(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "admin_update",
		&targetType, &target.ID, details, &ip); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("changed", changed)
	out.Set("admin", serializeAdmin(target))
	writeJSON(w, 200, out)
}

func (s *Server) hAdminsDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	admin, herr := s.currentAdmin(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	userID, ok := parseIntParam(w, params["user_id"], []any{"path", "user_id"})
	if !ok {
		return
	}
	target := s.fullUserByIDOpt(ctx, userID)
	if target == nil {
		writeDetail(w, 404, "用户不存在")
		return
	}
	if !target.IsStaff {
		writeDetail(w, 400, "这个账号不是管理员")
		return
	}
	if target.ID == admin.ID {
		writeDetail(w, 400, "不能撤销自己（避免把自己关在门外）")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if normalizeRole(target.AdminRole) == roleSuper && target.IsActive {
		count, err := lockedLoginableSuperCount(ctx, tx)
		if err != nil {
			tx.Rollback(ctx)
			s.acctSecDetail(w, err)
			return
		}
		if count <= 1 {
			tx.Rollback(ctx)
			writeDetail(w, 400, "至少要保留一个可登录的超级管理员：请先给别的账号授予超级管理员")
			return
		}
	}
	now := nowNaive()
	if _, err := tx.Exec(ctx,
		`UPDATE web_users SET is_staff = false, admin_role = NULL, updated_at = $2
		 WHERE id = $1`, target.ID, now); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	targetType := "user"
	details := newPyObj()
	details.Set("username", target.Username)
	ip := s.clientIPFull(r)
	if err := s.core.Audit.Write(ctx, tx, &admin.ID, "admin_revoke",
		&targetType, &target.ID, details, &ip); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, 200, out)
}

var _ = errors.Is
var _ = pgx.ErrNoRows
