package biz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 本文件是 api/emby_portal.py 的 auth_router（A1 门户账号面）
// 与 password_reset_router（A10 找回密码）。事件/限流/锁定
// 口径逐条对齐原文（已回源核对 record_event 的 username /
// user_id 取值）。

func (s *Server) fullUserByUsernameOpt(ctx context.Context, username string) *fullUser {
	user, err := s.fullUserByUsername(ctx, username)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			s.log.Error("biz: lookup user by username failed", "err", err)
		}
		return nil
	}
	return user
}

func (s *Server) fullUserByIDOpt(ctx context.Context, id int64) *fullUser {
	user, err := s.fullUserByID(ctx, s.pool, id)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			s.log.Error("biz: lookup user by id failed", "err", err)
		}
		return nil
	}
	return user
}

// touchLastLogin 落 last_login_at（对象赋值 → updated_at 同步）。
func (s *Server) touchLastLogin(ctx context.Context, userID int64) {
	now := nowNaive()
	if _, err := s.pool.Exec(ctx,
		`UPDATE web_users SET last_login_at = $2, updated_at = $2 WHERE id = $1`,
		userID, now); err != nil {
		s.log.Error("biz: touch last_login failed", "err", err)
	}
}

// ---- 注册 ----

func (s *Server) hRegisterConfig(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	out := newPyObj()
	out.Set("registration_mode", s.registrationMode(ctx))
	out.Set("invitation_enabled", s.inviteEnabled(ctx, s.pool))
	writeJSON(w, 200, out)
}

func (s *Server) hRegister(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		strField("username", 3, 32),
		reqStrField("password"),
		optStrField("email", -1),
		optStrField("invitation_code", -1),
		optStrField("trial_code", -1),
	})
	if !ok {
		return
	}
	// 注册密码 8–64 字节（集中校验，与改密/找回确认同一口径；
	// 原 strField(6, 64) 按码点计，6–7 位密码可注册）。
	if err := checkPasswordBytes(vals["password"].(string)); err != nil {
		writeDetail(w, 400, err.Error())
		return
	}
	ip := s.clientIPFull(r)
	rlEnabled, rlMax, rlWindow := s.registerRatelimit(ctx)
	sMax, sWindow := int64(3), int64(3600)
	if rlEnabled {
		allowed, _ := s.limiter.Check("register:"+ip, int(rlMax), float64(rlWindow))
		if !allowed {
			writeDetail(w, 429, "注册过于频繁，请稍后再试")
			return
		}
		sMax, sWindow = s.registerSuccessRatelimit(ctx)
		allowed, _ = s.limiter.Peek("register-success:"+ip, int(sMax), float64(sWindow))
		if !allowed {
			writeDetail(w, 429, "注册过于频繁，请稍后再试")
			return
		}
	}
	username := strings.TrimSpace(vals["username"].(string))
	if !usernameRe.MatchString(username) {
		writeDetail(w, 400, "用户名只能包含字母、数字、下划线，长度 3-32 位")
		return
	}
	if s.registrationMode(ctx) == "closed" {
		msg := "当前未开放注册"
		if v, err := s.configValueDirect(ctx, s.pool, "registration_closed_message"); err == nil && v != nil && *v != "" {
			msg = *v
		}
		writeDetail(w, 403, msg)
		return
	}
	ids, err := s.findUserIDsByUsernameCI(ctx, s.pool, username, false, nil)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if len(ids) > 0 {
		writeDetail(w, 409, "用户名已被注册")
		return
	}
	conflict, err := s.usernameConflict(ctx, s.pool, username, nil)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if conflict != 0 {
		writeDetail(w, 409, "用户名已被占用")
		return
	}
	var email *string
	if raw, present := vals["email"]; present && raw != nil {
		rawStr, _ := raw.(string)
		if rawStr != "" {
			stripped := strings.TrimSpace(rawStr)
			if !strings.Contains(stripped, "@") {
				writeDetail(w, 400, "邮箱格式不正确")
				return
			}
			_, err := s.userIDByEmailCI(ctx, stripped)
			if err == nil {
				writeDetail(w, 409, "邮箱已被注册")
				return
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				s.acctSecDetail(w, err)
				return
			}
			email = &stripped
		}
	}
	password, _ := vals["password"].(string)
	hash, err := webauth.HashPassword(password)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	publicID, err := s.newPublicID(ctx, s.pool)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	now := nowNaive()
	var userID int64
	err = commitWithRetry(func() error {
		return s.pool.QueryRow(ctx,
			`INSERT INTO web_users (username, password_hash, email, is_active,
				is_staff, token_version, public_id, register_channel,
				created_at, updated_at)
			 VALUES ($1, $2, $3, true, false, 0, $4, 'open', $5, $5)
			 RETURNING id`,
			username, hash, email, publicID, now).Scan(&userID)
	})
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	user := s.fullUserByIDOpt(ctx, userID)
	if user == nil {
		writeCodedError(w, http.StatusInternalServerError, "register_full_user_lookup_failed", "内部错误")
		return
	}
	if raw, present := vals["invitation_code"]; present && raw != nil {
		if codeStr, _ := raw.(string); codeStr != "" {
			if s.applyInvitation(ctx, user, codeStr) {
				channel := registerChannelResolve("open", true)
				if _, err := s.pool.Exec(ctx,
					`UPDATE web_users SET register_channel = $2 WHERE id = $1`,
					user.ID, channel); err != nil {
					s.log.Warn("biz: register channel attribution failed", "err", err)
				}
			}
		}
	}
	if raw, present := vals["trial_code"]; present && raw != nil {
		if codeStr, _ := raw.(string); codeStr != "" {
			s.claimTrialCode(ctx, codeStr, user)
		}
	}
	if rlEnabled {
		s.limiter.Check("register-success:"+ip, int(sMax), float64(sWindow))
	}
	writeJSON(w, 201, s.issueAuthResponse(ctx, user, r))
}

// ---- 登录 ----

func (s *Server) hLogin(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("username"),
		reqStrField("password"),
		optStrField("totp_code", -1),
	})
	if !ok {
		return
	}
	reqUsername, _ := vals["username"].(string)
	reqPassword, _ := vals["password"].(string)
	ip := s.clientIPFull(r)
	logIP := s.authlogClientIP(r)
	ua := requestUserAgent(r)
	if allowed, _ := s.limiter.Check("login:"+ip, 8, 60); !allowed {
		writeDetail(w, 429, "尝试过于频繁，请稍后再试")
		return
	}
	cfg := s.lockoutConfig(ctx)
	if blocked, retry := s.lockout.Check("portal", reqUsername, ip, cfg); blocked {
		s.recordEvent(ctx, loginEvent{
			Username: strings.TrimSpace(reqUsername), IP: logIP, Agent: ua,
			Success: false, Reason: "portal_login_failed",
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
		s.lockout.RecordFailure("portal", reqUsername, ip, cfg)
		var uid *int64
		if user != nil {
			uid = &user.ID
		}
		s.recordEvent(ctx, loginEvent{
			UserID: uid, Username: strings.TrimSpace(reqUsername), IP: logIP, Agent: ua,
			Success: false, Reason: "portal_login_failed", Detail: "用户名或密码错误",
		})
		writeDetail(w, 401, "用户名或密码错误")
		return
	}
	if !user.IsActive {
		s.recordEvent(ctx, loginEvent{
			UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
			Success: false, Reason: "portal_login_failed", Detail: "账户已被禁用",
		})
		writeDetail(w, 403, "账户已被禁用")
		return
	}
	totpEnabled, err := s.totpEnabledFor(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if totpEnabled {
		code := ""
		if raw, present := vals["totp_code"]; present && raw != nil {
			code, _ = raw.(string)
		}
		code = strings.TrimSpace(code)
		if code == "" {
			s.lockout.RecordFailure("portal", reqUsername, ip, cfg)
			s.recordEvent(ctx, loginEvent{
				UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
				Success: false, Reason: "portal_login_failed",
				Detail: "已启用动态验证码但未提供",
			})
			writeDetail(w, 401, "该账号已启用动态验证码，请输入 6 位动态验证码")
			return
		}
		okTotp, err := s.totpVerifyLogin(ctx, user.ID, code)
		if err != nil {
			s.acctSecDetail(w, err)
			return
		}
		if !okTotp {
			s.lockout.RecordFailure("portal", reqUsername, ip, cfg)
			s.recordEvent(ctx, loginEvent{
				UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
				Success: false, Reason: "portal_login_failed", Detail: "动态验证码不正确",
			})
			writeDetail(w, 401, "动态验证码不正确，请重试")
			return
		}
	}
	s.touchLastLogin(ctx, user.ID)
	s.recordEvent(ctx, loginEvent{
		UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
		Success: true, Reason: "portal_login",
	})
	if verdict := s.noteActivity(ctx, user, logIP); verdict != nil && verdict.Blocked {
		writeDetail(w, 403, "检测到该账号在短时间内于多个城市登录，已被暂停使用，请联系管理员")
		return
	}
	s.lockout.RecordSuccess("portal", user.Username)
	writeJSON(w, 200, s.issueAuthResponse(ctx, user, r))
}

// ---- refresh ----

func (s *Server) hRefresh(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("refresh_token"),
	})
	if !ok {
		return
	}
	token, _ := vals["refresh_token"].(string)
	payload := s.jwtDecode(token, "refresh")
	if payload == nil {
		writeDetail(w, 401, "无效或已过期的刷新凭证")
		return
	}
	userID, ok := pyIntLoose(payload["sub"])
	if !ok {
		writeDetail(w, 401, "无效的刷新凭证")
		return
	}
	user := s.fullUserByIDOpt(ctx, userID)
	if user == nil || !user.IsActive {
		writeDetail(w, 401, "用户不存在或已禁用")
		return
	}
	fid, _ := payload["fid"].(string)
	if fid != "" {
		revoked, err := s.validator.IsFamilyRevoked(ctx, fid)
		if err != nil {
			writeDetail(w, 401, "凭证校验失败，请重新登录")
			return
		}
		if revoked {
			writeDetail(w, 401, "会话已吊销，请重新登录")
			return
		}
	}
	// 会话绝对过期：签发时刻 + 绝对 TTL，到期不再续发。
	// fid 为空的旧令牌本轮跳过检查（轮换后按新 fid 建行，见下）。
	var absExp time.Time
	if fid != "" {
		var ok bool
		absExp, ok = s.webSessionAbsoluteExpiry(ctx, user, fid, r)
		if !ok {
			writeDetail(w, 401, "凭证校验失败，请重新登录")
			return
		}
		if !webauth.NowWall().Before(absExp) {
			webauth.RevokeFamily(ctx, s.pool, s.revokedFam, fid, user.ID, "session_absolute_expired")
			if _, err := s.pool.Exec(ctx,
				`DELETE FROM user_web_sessions WHERE user_id = $1 AND fid = $2`,
				user.ID, fid); err != nil {
				s.log.Warn("delete expired web session failed", "user", user.ID, "error", err)
			}
			writeDetail(w, 401, "登录已过期，请重新登录")
			return
		}
	}
	oldJTI, _ := payload["jti"].(string)
	reuseSuspected := false
	if oldJTI != "" {
		revoked, err := s.validator.IsJTIRevoked(ctx, oldJTI)
		if err != nil {
			writeDetail(w, 401, "凭证校验失败，请重新登录")
			return
		}
		reuseSuspected = revoked
	}
	inGrace := false
	if reuseSuspected {
		grace, nullRevokedAt := s.refreshRotationInGrace(ctx, oldJTI)
		if nullRevokedAt {
			// Python: (now - None) TypeError 未捕获 → 500。
			writeCodedError(w, http.StatusInternalServerError, "refresh_grace_null_revoked_at_failed", "内部错误")
			return
		}
		inGrace = grace
	}
	if reuseSuspected && !inGrace {
		if fid != "" {
			webauth.RevokeFamily(ctx, s.pool, s.revokedFam, fid, user.ID, "refresh_reuse_detected")
		} else {
			webauth.RevokeAllUserTokens(ctx, s.pool, s.log, user.ID)
			user = s.fullUserByIDOpt(ctx, userID)
		}
		writeDetail(w, 401, "检测到异常的刷新凭证，相关会话已吊销")
		return
	}
	if inGrace {
		tvRaw := payload["tv"]
		var tv int64
		if !falsyJSONValue(tvRaw) {
			n, ok := pyIntLoose(tvRaw)
			if !ok {
				writeCodedError(w, http.StatusInternalServerError, "refresh_tv_parse_failed", "内部错误")
				return
			}
			tv = n
		}
		if tv != user.TokenVersion {
			writeDetail(w, 401, "密码已变更，请重新登录")
			return
		}
	} else {
		if herr := s.enforceTokenFreshness(ctx, payload, user.web()); herr != nil {
			writeDetail(w, herr.Status, herr.Detail)
			return
		}
	}
	if oldJTI != "" {
		webauth.RevokeJTI(ctx, s.pool, s.revokedJTI, oldJTI, user.ID, "refresh_rotation")
	}
	newFid := fid
	if newFid == "" {
		// 旧令牌无 fid：新家族自本轮签发起算绝对过期，并建会话行。
		newFid = webauth.TokenHex(16)
		absExp = s.sessionAbsoluteExpiresAt(webauth.NowWall())
		s.recordWebSession(ctx, user, newFid, requestUserAgent(r), s.authlogClientIP(r))
	} else {
		s.touchWebSession(ctx, user.ID, newFid)
	}
	access := webauth.CreateAccessToken(s.secret, user.ID,
		map[string]any{"username": user.Username}, user.TokenVersion, newFid, s.accessTokenMinutes())
	// 新 refresh 令牌的 JWT 有效期不许超过家族绝对到期。
	refresh := webauth.CreateRefreshTokenTTL(s.secret, user.ID, user.TokenVersion, newFid, s.refreshTokenTTL(absExp))
	out := newPyObj()
	out.Set("access_token", access)
	out.Set("refresh_token", refresh)
	out.Set("token_type", "bearer")
	out.Set("expires_in", int64(s.accessTokenMinutes()*60))
	out.Set("user", s.userOut(ctx, nil, user))
	writeJSON(w, 200, out)
}

// refreshRotationInGrace 对齐 _refresh_rotation_in_grace：
// reason 恰为 refresh_rotation 且吊销时间在 120 秒内。
// revoked_at 为 NULL 时 Python 比较抛 TypeError → 500：第
// 二返回值标记该情形，调用方回 500。
func (s *Server) refreshRotationInGrace(ctx context.Context, jti string) (bool, bool) {
	var reason *string
	var revokedAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT reason, revoked_at FROM revoked_jwt WHERE jti = $1`, jti).
		Scan(&reason, &revokedAt)
	if err != nil {
		return false, false
	}
	if reason == nil || *reason != "refresh_rotation" {
		return false, false
	}
	if revokedAt == nil {
		return false, true
	}
	return nowNaive().Sub(*revokedAt) <= 120*time.Second, false
}

// ---- me / admin-handoff / logout ----

func (s *Server) hMe(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, 200, s.userOut(ctx, s.pool, user))
}

func (s *Server) hAdminHandoff(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if !user.IsStaff {
		writeDetail(w, 403, "当前账号没有管理权限")
		return
	}
	ip := s.clientIPFull(r)
	if allowed, _ := s.limiter.Check("admin_magic_frontend_handoff:"+ip, 5, 60); !allowed {
		writeDetail(w, 429, "操作太频繁，请稍后再试")
		return
	}
	code, err := s.issueExchangeCode(ctx, user.ID, ip)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	s.auditSync(ctx, user.ID, "admin_magic_frontend_handoff", "self", &user.ID, nil, ip)
	out := newPyObj()
	out.Set("url", "/admin/#magic="+code)
	writeJSON(w, 200, out)
}

func (s *Server) hLogout(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	auth := r.Header.Get("Authorization")
	token := ""
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		token = strings.TrimSpace(auth[7:])
	}
	if payload := s.jwtDecode(token, "access"); payload != nil {
		if jti, _ := payload["jti"].(string); jti != "" {
			webauth.RevokeJTI(ctx, s.pool, s.revokedJTI, jti, user.ID, "logout")
		}
	}
	now := nowNaive()
	if _, err := s.pool.Exec(ctx,
		`UPDATE web_users SET token_version = coalesce(token_version, 0) + 1,
			updated_at = $2 WHERE id = $1`, user.ID, now); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	s.clearWebSessions(ctx, user.ID)
	// 登出同时清掉同源图片鉴权 Cookie（图片 URL 已不带 api_key，
	// 留着旧 Cookie 等于登出后还能拿受限库图）。
	webauth.ClearImageCookie(w, r)
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "已登出")
	writeJSON(w, 200, out)
}

// ---- tg-login ----

func (s *Server) hTgLogin(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("token"),
	})
	if !ok {
		return
	}
	token, _ := vals["token"].(string)
	payload := s.consumeLoginToken(ctx, token)
	if payload == nil {
		writeDetail(w, 401, "登录链接无效或已过期，请在机器人中重新获取")
		return
	}
	uid, ok := pyIntLoose(payload["user_id"])
	if !ok {
		writeDetail(w, 401, "登录链接无效")
		return
	}
	user := s.fullUserByIDOpt(ctx, uid)
	if user == nil || !user.IsActive {
		writeDetail(w, 401, "用户不存在或已禁用")
		return
	}
	tgID, _ := pyIntLoose(payload["telegram_id"])
	if user.TelegramID == nil || *user.TelegramID != tgID {
		writeDetail(w, 401, "身份校验失败")
		return
	}
	s.touchLastLogin(ctx, user.ID)
	logIP := s.authlogClientIP(r)
	s.recordEvent(ctx, loginEvent{
		UserID: &user.ID, Username: user.Username, IP: logIP,
		Agent: requestUserAgent(r), Success: true, Reason: "tg_login",
	})
	if verdict := s.noteActivity(ctx, user, logIP); verdict != nil && verdict.Blocked {
		writeDetail(w, 403, "检测到该账号在短时间内于多个城市登录，已被暂停使用，请联系管理员")
		return
	}
	writeJSON(w, 200, s.issueAuthResponse(ctx, user, r))
}

// ---- login-factors / passkey 登录 ----

func (s *Server) hLoginFactors(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	username, ok := requireQuery(w, r, "username")
	if !ok {
		return
	}
	ip := s.clientIPFull(r)
	if allowed, _ := s.limiter.Check("loginfactors:"+ip, 20, 60); !allowed {
		writeDetail(w, 429, "尝试过于频繁，请稍后再试")
		return
	}
	out := newPyObj()
	user := s.fullUserByUsernameOpt(ctx, strings.TrimSpace(username))
	if user == nil {
		out.Set("totp_required", false)
		out.Set("passkey_available", false)
		writeJSON(w, 200, out)
		return
	}
	totpEnabled, err := s.totpEnabledFor(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	passkeys, err := s.listPasskeys(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out.Set("totp_required", totpEnabled)
	out.Set("passkey_available", len(passkeys) > 0)
	writeJSON(w, 200, out)
}

func (s *Server) hPasskeyLoginOptions(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("username"),
	})
	if !ok {
		return
	}
	ip := s.clientIPFull(r)
	if allowed, _ := s.limiter.Check("passkeyopts:"+ip, 10, 60); !allowed {
		writeDetail(w, 429, "尝试过于频繁，请稍后再试")
		return
	}
	username, _ := vals["username"].(string)
	user := s.fullUserByUsernameOpt(ctx, strings.TrimSpace(username))
	if user == nil || !user.IsActive {
		writeDetail(w, 400, "该账号尚未绑定 Passkey")
		return
	}
	options, token, err := s.passkeyAuthenticationOptions(ctx, r, user)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("options", options)
	out.Set("challenge_token", token)
	writeJSON(w, 200, out)
}

func (s *Server) hPasskeyLoginVerify(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("username"),
		dictField("credential", false),
		reqStrField("challenge_token"),
	})
	if !ok {
		return
	}
	ip := s.clientIPFull(r)
	if allowed, _ := s.limiter.Check("passkeyverify:"+ip, 10, 60); !allowed {
		writeDetail(w, 429, "尝试过于频繁，请稍后再试")
		return
	}
	username, _ := vals["username"].(string)
	logIP := s.authlogClientIP(r)
	ua := requestUserAgent(r)
	user := s.fullUserByUsernameOpt(ctx, strings.TrimSpace(username))
	if user == nil || !user.IsActive {
		var uid *int64
		if user != nil {
			uid = &user.ID
		}
		s.recordEvent(ctx, loginEvent{
			UserID: uid, Username: strings.TrimSpace(username), IP: logIP, Agent: ua,
			Success: false, Reason: "portal_login_failed",
			Detail: "Passkey 登录：用户不存在或已禁用",
		})
		writeDetail(w, 401, "Passkey 登录失败，请重试")
		return
	}
	credential, _ := vals["credential"].(*PyObj)
	token, _ := vals["challenge_token"].(string)
	if err := s.passkeyVerifyLoginAssertion(ctx, r, user, credential, token); err != nil {
		s.recordEvent(ctx, loginEvent{
			UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
			Success: false, Reason: "portal_login_failed",
			Detail: "Passkey 登录校验未通过",
		})
		var ae *acctSecError
		if errors.As(err, &ae) {
			writeDetail(w, 401, ae.Msg)
			return
		}
		s.acctSecDetail(w, err)
		return
	}
	s.touchLastLogin(ctx, user.ID)
	s.recordEvent(ctx, loginEvent{
		UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
		Success: true, Reason: "portal_login", Detail: "Passkey 登录",
	})
	if verdict := s.noteActivity(ctx, user, logIP); verdict != nil && verdict.Blocked {
		writeDetail(w, 403, "检测到该账号在短时间内于多个城市登录，已被暂停使用，请联系管理员")
		return
	}
	writeJSON(w, 200, s.issueAuthResponse(ctx, user, r))
}

// ---- 改密 / 换邮箱 ----

func (s *Server) hChangePasswordSendCode(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if user.Email == "" {
		writeDetail(w, 400, "账号还没有绑定邮箱，不用验证码，填当前密码就能改密码")
		return
	}
	ip := s.clientIPFull(r)
	if allowed, _ := s.limiter.Check("change-password-code:ip:"+ip, 10, 3600); !allowed {
		writeDetail(w, 429, "尝试过于频繁，请稍后再试")
		return
	}
	if allowed, _ := s.limiter.Check("change-password-code:user:"+itoa64(user.ID), 3, 3600); !allowed {
		writeDetail(w, 429, "验证码发得太频繁了，请过一会儿再试")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	code, err := s.issueEmailCodeTx(ctx, tx, user, "change_password", nil, ip)
	if err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !s.sendEmailCode(ctx, user, user.Email, code, "change_password") {
		writeCodedError(w, http.StatusInternalServerError, "change_password_send_code_send_email_code_failed", "验证码邮件发送失败，请稍后再试")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("verification", "email_code")
	out.Set("email_masked", maskEmail(user.Email))
	out.Set("expires_in", int64(600))
	writeJSON(w, 200, out)
}

func (s *Server) hChangePassword(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("old_password"),
		reqStrField("new_password"),
		optStrField("email_code", 6),
	})
	if !ok {
		return
	}
	ip := s.clientIPFull(r)
	logIP := s.authlogClientIP(r)
	ua := requestUserAgent(r)
	if allowed, _ := s.limiter.Check("change-password:"+ip+":"+itoa64(user.ID), 8, 60); !allowed {
		writeDetail(w, 429, "尝试过于频繁，请稍后再试")
		return
	}
	oldPassword, _ := vals["old_password"].(string)
	newPassword, _ := vals["new_password"].(string)
	// 新密码 8–64 字节（集中校验 checkPasswordBytes，与找回
	// 确认处同一口径；原内联 len() 校验已收敛进 helper）。
	if err := checkPasswordBytes(newPassword); err != nil {
		writeDetail(w, 400, err.Error())
		return
	}
	if !webauth.VerifyPassword(oldPassword, user.PasswordHash) {
		s.recordEvent(ctx, loginEvent{
			UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
			Success: false, Reason: "password_change_failed", Detail: "旧密码错误",
		})
		writeDetail(w, 400, "旧密码错误")
		return
	}
	if newPassword == oldPassword {
		writeDetail(w, 400, "新密码不能与旧密码相同")
		return
	}
	verification := "password_only"
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if user.Email != "" {
		verification = "email_code"
		codeRaw, present := vals["email_code"]
		code, _ := codeRaw.(string)
		if !present || codeRaw == nil || code == "" {
			tx.Rollback(ctx)
			writeDetail(w, 400, "请输入邮箱验证码")
			return
		}
		codeOK, err := s.verifyEmailCodeTx(ctx, tx, user, "change_password", code, nil)
		if err != nil {
			tx.Rollback(ctx)
			s.acctSecDetail(w, err)
			return
		}
		if !codeOK {
			tx.Rollback(ctx)
			s.recordEvent(ctx, loginEvent{
				UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
				Success: false, Reason: "password_change_failed",
				Detail: "邮箱验证码不正确或已过期",
			})
			writeDetail(w, 400, "验证码不正确或已过期，请重新获取")
			return
		}
	}
	if err := s.applyPasswordChangeTx(ctx, tx, user, newPassword); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	detail := "仅当前密码改密（无恢复邮箱）"
	if verification == "email_code" {
		detail = "经邮箱验证码改密"
	}
	s.recordEvent(ctx, loginEvent{
		UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
		Success: true, Reason: "password_change", Detail: detail,
	})
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "密码已更新")
	out.Set("verification", verification)
	// 改密已吊销全部 Emby 令牌；图片鉴权 Cookie 一并清除（需重新登录/读卡）。
	webauth.ClearImageCookie(w, r)
	writeJSON(w, 200, out)
}

// guardChangeEmailPassword 是 _guard_change_email_password：
// 限流 + 当前密码门。返回 false 表示已写完错误响应。
func (s *Server) guardChangeEmailPassword(w http.ResponseWriter, r *http.Request, user *fullUser, password string) bool {
	ctx := r.Context()
	ip := s.clientIPFull(r)
	if allowed, _ := s.limiter.Check("change-email:"+ip+":"+itoa64(user.ID), 8, 60); !allowed {
		writeDetail(w, 429, "尝试过于频繁，请稍后再试")
		return false
	}
	if !webauth.VerifyPassword(password, user.PasswordHash) {
		s.recordEvent(ctx, loginEvent{
			UserID: &user.ID, Username: user.Username, IP: s.authlogClientIP(r),
			Agent: requestUserAgent(r), Success: false,
			Reason: "email_change_failed", Detail: "当前密码不正确",
		})
		writeDetail(w, 400, "当前密码不正确")
		return false
	}
	return true
}

// validateNewRecoveryEmail 是 _validate_new_recovery_email。
// 返回 strip 后的新邮箱；失败已写响应回 ""。
func (s *Server) validateNewRecoveryEmail(w http.ResponseWriter, r *http.Request, user *fullUser, rawEmail string) string {
	ctx := r.Context()
	newEmail := strings.TrimSpace(rawEmail)
	if !strings.Contains(newEmail, "@") {
		writeDetail(w, 400, "邮箱格式不正确")
		return ""
	}
	if strings.EqualFold(newEmail, user.Email) {
		writeDetail(w, 400, "这就是你现在的邮箱，不用换")
		return ""
	}
	otherID, err := s.userIDByEmailCI(ctx, newEmail)
	if err == nil && otherID != user.ID {
		writeDetail(w, 409, "这个邮箱已经绑在别的账号上了，换个邮箱试试")
		return ""
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.acctSecDetail(w, err)
		return ""
	}
	return newEmail
}

func (s *Server) hChangeEmailSendCode(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("current_password"),
		strField("new_email", 3, 255),
	})
	if !ok {
		return
	}
	password, _ := vals["current_password"].(string)
	if !s.guardChangeEmailPassword(w, r, user, password) {
		return
	}
	rawEmail, _ := vals["new_email"].(string)
	newEmail := s.validateNewRecoveryEmail(w, r, user, rawEmail)
	if newEmail == "" {
		return
	}
	if allowed, _ := s.limiter.Check("change-email-code:user:"+itoa64(user.ID), 3, 3600); !allowed {
		writeDetail(w, 429, "验证码发得太频繁了，请过一会儿再试")
		return
	}
	ip := s.clientIPFull(r)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	code, err := s.issueEmailCodeTx(ctx, tx, user, "change_email", &newEmail, ip)
	if err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !s.sendEmailCode(ctx, user, newEmail, code, "change_email") {
		writeCodedError(w, http.StatusInternalServerError, "change_email_send_code_send_email_code_failed", "验证码邮件发送失败，请稍后再试")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("email_masked", maskEmail(newEmail))
	out.Set("expires_in", int64(600))
	writeJSON(w, 200, out)
}

func (s *Server) hChangeEmail(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
	vals, ok := validateFields(w, body, []fieldSpec{
		reqStrField("current_password"),
		strField("new_email", 3, 255),
		strField("code", 6, 6),
	})
	if !ok {
		return
	}
	password, _ := vals["current_password"].(string)
	if !s.guardChangeEmailPassword(w, r, user, password) {
		return
	}
	rawEmail, _ := vals["new_email"].(string)
	newEmail := s.validateNewRecoveryEmail(w, r, user, rawEmail)
	if newEmail == "" {
		return
	}
	code, _ := vals["code"].(string)
	oldEmail := user.Email
	logIP := s.authlogClientIP(r)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	codeOK, err := s.verifyEmailCodeTx(ctx, tx, user, "change_email", code, &newEmail)
	if err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if !codeOK {
		tx.Rollback(ctx)
		s.recordEvent(ctx, loginEvent{
			UserID: &user.ID, Username: user.Username, IP: logIP,
			Agent: requestUserAgent(r), Success: false,
			Reason: "email_change_failed", Detail: "新邮箱验证码不正确或已过期",
		})
		writeDetail(w, 400, "验证码不正确或已过期，请重新获取")
		return
	}
	now := nowNaive()
	if _, err := tx.Exec(ctx,
		`UPDATE web_users SET email = $2, updated_at = $3 WHERE id = $1`,
		user.ID, newEmail, now); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	s.recordEvent(ctx, loginEvent{
		UserID: &user.ID, Username: user.Username, IP: logIP,
		Agent: requestUserAgent(r), Success: true,
		Reason: "email_change", Detail: "恢复邮箱已更换（旧邮箱已发通知）",
	})
	if oldEmail != "" {
		content := fmt.Sprintf("你的 Aetrix 账号（%s）的恢复邮箱刚刚被更换为 %s。\n\n更换后，找回密码的邮件会发到新邮箱。如果不是你本人操作，请尽快登录账号改密码并检查账号安全。",
			user.Username, maskEmail(newEmail))
		s.deliverEmail(ctx, oldEmail, "Aetrix 恢复邮箱已更换", content)
	}
	out := newPyObj()
	out.Set("success", true)
	out.Set("email", newEmail)
	out.Set("email_masked", maskEmail(newEmail))
	writeJSON(w, 200, out)
}

// ---- 登录历史 ----

func (s *Server) hLoginHistory(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	q := r.URL.Query()
	limit := int64(20)
	offset := int64(0)
	if q.Has("limit") {
		n, ok := parseIntParam(w, q.Get("limit"), []any{"query", "limit"})
		if !ok {
			return
		}
		limit = n
	}
	if q.Has("offset") {
		n, ok := parseIntParam(w, q.Get("offset"), []any{"query", "offset"})
		if !ok {
			return
		}
		offset = n
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	var total int64
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM login_logs WHERE user_id = $1`, user.ID).Scan(&total); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	rows, err := s.pool.Query(ctx,
		`SELECT created_at, ip, region, user_agent, success, reason
		 FROM login_logs WHERE user_id = $1
		 ORDER BY created_at DESC, id DESC LIMIT $2 OFFSET $3`,
		user.ID, limit, offset)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	defer rows.Close()
	items := []any{}
	for rows.Next() {
		var createdAt *time.Time
		var ip, region, ua, reason *string
		// success 可空口径：指针中转扫，NULL 按 falsy 落 false（R7 硬化）。
		var successPtr *bool
		if err := rows.Scan(&createdAt, &ip, &region, &ua, &successPtr, &reason); err != nil {
			s.acctSecDetail(w, err)
			return
		}
		success := successPtr != nil && *successPtr
		o := newPyObj()
		o.Set("created_at", isoOrNil(createdAt))
		o.Set("ip", strOrNil(ip))
		regionVal := ""
		if region != nil {
			regionVal = *region
		}
		o.Set("region", regionVal)
		o.Set("user_agent", strOrNil(ua))
		o.Set("success", success)
		o.Set("reason", strOrNil(reason))
		label := "-"
		if reason != nil && *reason != "" {
			if l, ok := loginReasons[*reason]; ok {
				label = l
			} else {
				label = *reason
			}
		}
		o.Set("reason_label", label)
		items = append(items, o)
	}
	if err := rows.Err(); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("total", total)
	out.Set("items", items)
	writeJSON(w, 200, out)
}

// ---- A10 找回密码 ----

const resetUnifiedMessage = "如果该账号存在且绑定了邮箱，重置邮件已发送，请查收"

func resetUnifiedOut() *PyObj {
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", resetUnifiedMessage)
	return out
}

func sha256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// userIDByEmailCI 按邮箱大小写不敏感查用户 id（L-023/L-024
// 横切一处）：注册查重、改邮箱查重、找回密码、初始设置四口
// 共用。lower() 等值不用 ILIKE——找回 identifier 里的 %/_
// 不当通配符（%@% 曾可命中最小 id 有邮箱用户、烧其重置额度）。
// 未找到回 pgx.ErrNoRows。
func (s *Server) userIDByEmailCI(ctx context.Context, email string) (int64, error) {
	var uid int64
	err := s.pool.QueryRow(ctx,
		`SELECT id FROM web_users WHERE email IS NOT NULL AND lower(email) = lower($1)
		 ORDER BY id ASC LIMIT 1`, email).Scan(&uid)
	return uid, err
}

func (s *Server) hPasswordResetRequest(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		strField("identifier", 1, 255),
	})
	if !ok {
		return
	}
	ip := s.clientIPFull(r)
	logIP := s.authlogClientIP(r)
	ua := requestUserAgent(r)
	if allowed, _ := s.limiter.Check("password-reset-request:ip:"+ip, 5, 3600); !allowed {
		s.recordEvent(ctx, loginEvent{
			UserID: nil, Username: "", IP: logIP, Agent: ua,
			Success: false, Reason: "password_reset_request",
			Detail: "IP 维度限流，未发送",
		})
		writeDetail(w, 429, "尝试过于频繁，请稍后再试")
		return
	}
	identifier := strings.TrimSpace(vals["identifier"].(string))
	user := s.fullUserByUsernameOpt(ctx, identifier)
	if user == nil {
		if ids, err := s.findUserIDsByUsernameCI(ctx, s.pool, identifier, false, nil); err == nil && len(ids) > 0 {
			user = s.fullUserByIDOpt(ctx, ids[0])
		}
	}
	if user == nil && strings.Contains(identifier, "@") {
		if uid, err := s.userIDByEmailCI(ctx, identifier); err == nil {
			user = s.fullUserByIDOpt(ctx, uid)
		}
	}
	if user == nil || user.Email == "" {
		var uid *int64
		if user != nil {
			uid = &user.ID
		}
		s.recordEvent(ctx, loginEvent{
			UserID: uid, Username: identifier, IP: logIP, Agent: ua,
			Success: false, Reason: "password_reset_request",
			Detail: "账号不存在或未绑定邮箱",
		})
		writeJSON(w, 200, resetUnifiedOut())
		return
	}
	if allowed, _ := s.limiter.Check("password-reset-request:user:"+itoa64(user.ID), 3, 3600); !allowed {
		s.recordEvent(ctx, loginEvent{
			UserID: &user.ID, Username: identifier, IP: logIP, Agent: ua,
			Success: false, Reason: "password_reset_request",
			Detail: "账号维度限流，未发送",
		})
		writeJSON(w, 200, resetUnifiedOut())
		return
	}
	rawToken, err := tokenURLSafe(32)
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
		`UPDATE password_reset_tokens SET used_at = $2
		 WHERE user_id = $1 AND used_at IS NULL`, user.ID, now); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO password_reset_tokens (user_id, token_hash, created_at,
			expires_at, used_at, request_ip)
		 VALUES ($1, $2, $3, $4, NULL, $5)`,
		user.ID, sha256Hex(rawToken), now, now.Add(30*time.Minute),
		emptyToNil(truncRunes(ip, 64))); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !s.sendResetEmail(ctx, user, rawToken) {
		writeCodedError(w, http.StatusInternalServerError, "password_reset_request_send_reset_email_failed", "重置邮件发送失败，请稍后再试")
		return
	}
	s.recordEvent(ctx, loginEvent{
		UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
		Success: true, Reason: "password_reset_request", Detail: "重置邮件已申请",
	})
	writeJSON(w, 200, resetUnifiedOut())
}

// sendResetEmail 对齐 _send_reset_email。
func (s *Server) sendResetEmail(ctx context.Context, user *fullUser, rawToken string) bool {
	base := ""
	if v, err := s.configValueDirect(ctx, s.pool, "site_url"); err == nil && v != nil {
		base = *v
	}
	if base == "" {
		if v, err := s.configValueDirect(ctx, s.pool, "site_base_url"); err == nil && v != nil {
			base = *v
		}
	}
	base = strings.TrimRight(base, "/")
	if base == "" {
		return false
	}
	link := base + "/login?reset=" + rawToken
	content := fmt.Sprintf("你正在重置 Aetrix 账号（%s）的密码。\n\n请在 30 分钟内打开下面的链接设置新密码：\n%s\n\n如果不是你本人操作，请忽略这封邮件，你的密码不会有任何变化。",
		user.Username, link)
	return s.deliverEmail(ctx, user.Email, "重置你的 Aetrix 密码", content)
}

func (s *Server) hPasswordResetConfirm(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := validateFields(w, body, []fieldSpec{
		strField("token", 1, 255),
		reqStrField("new_password"),
	})
	if !ok {
		return
	}
	token := strings.TrimSpace(vals["token"].(string))
	newPassword, _ := vals["new_password"].(string)
	// 新密码 8–64 字节（集中校验 checkPasswordBytes，与改密处
	// 同一口径；原内联 len() 校验已收敛进 helper）。
	if err := checkPasswordBytes(newPassword); err != nil {
		writeDetail(w, 400, err.Error())
		return
	}
	ip := s.clientIPFull(r)
	logIP := s.authlogClientIP(r)
	ua := requestUserAgent(r)
	if allowed, _ := s.limiter.Check("password-reset-confirm:ip:"+ip, 10, 3600); !allowed {
		writeDetail(w, 429, "尝试过于频繁，请稍后再试")
		return
	}
	var rowID, rowUserID int64
	var expiresAt *time.Time
	var usedAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT id, user_id, expires_at, used_at FROM password_reset_tokens
		 WHERE token_hash = $1`, sha256Hex(token)).Scan(&rowID, &rowUserID, &expiresAt, &usedAt)
	rowFound := err == nil
	var user *fullUser
	if rowFound {
		user = s.fullUserByIDOpt(ctx, rowUserID)
	}
	now := nowNaive()
	invalid := !rowFound || usedAt != nil ||
		(expiresAt != nil && expiresAt.Before(now)) || user == nil
	if invalid {
		var uid *int64
		var uname string
		if user != nil {
			uid = &user.ID
			uname = user.Username
		}
		s.recordEvent(ctx, loginEvent{
			UserID: uid, Username: uname, IP: logIP, Agent: ua,
			Success: false, Reason: "password_reset_failed",
			Detail: "重置令牌无效或已过期",
		})
		writeDetail(w, 400, "重置链接无效或已过期，请重新申请")
		return
	}
	if webauth.VerifyPassword(newPassword, user.PasswordHash) {
		s.recordEvent(ctx, loginEvent{
			UserID: &user.ID, Username: user.Username, IP: logIP, Agent: ua,
			Success: false, Reason: "password_reset_failed",
			Detail: "新密码与旧密码相同",
		})
		writeDetail(w, 400, "新密码不能与旧密码相同")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if err := s.applyPasswordChangeTx(ctx, tx, user, newPassword); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if _, err := tx.Exec(ctx,
		`UPDATE password_reset_tokens SET used_at = $2 WHERE id = $1`,
		rowID, now); err != nil {
		tx.Rollback(ctx)
		s.acctSecDetail(w, err)
		return
	}
	if _, err := tx.Exec(ctx,
		`UPDATE password_reset_tokens SET used_at = $2
		 WHERE user_id = $1 AND used_at IS NULL`, user.ID, now); err != nil {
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
		Success: true, Reason: "password_reset", Detail: "经邮箱令牌重置",
	})
	out := newPyObj()
	out.Set("success", true)
	out.Set("message", "密码已重置，请使用新密码登录")
	// 重置密码已吊销全部 Emby 令牌；图片鉴权 Cookie 一并清除。
	webauth.ClearImageCookie(w, r)
	writeJSON(w, 200, out)
}
