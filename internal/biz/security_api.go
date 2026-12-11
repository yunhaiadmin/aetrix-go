package biz

import (
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// emailOrNil 对齐 Python 的 email 字段（None → JSON null；
// fullUser 把 NULL 归一为空串，此处空串回 null，与 _user_out
// 同口径）。
func emailOrNil(email string) any {
	if email == "" {
		return nil
	}
	return email
}

// 本文件是 api/account_security.py 的端点层（A3 账号安全面
// ＋ platform /me）。鉴权一律 get_current_user_jwt 等价物
// currentFullUser；限流 _rate_guard 走共享滑动窗口。

// acctsecRateGuard 对齐 _rate_guard：acctsec:{action}:{uid}
// 滑窗，超限 429。返回 true 表示已拦截并写完响应。
func (s *Server) acctsecRateGuard(w http.ResponseWriter, userID int64, action string, limit int) bool {
	if limit <= 0 {
		limit = 10
	}
	ok, _ := s.limiter.Check("acctsec:"+action+":"+itoa64(userID), limit, 60)
	if !ok {
		writeDetail(w, 429, "操作过于频繁，请稍后再试")
		return true
	}
	return false
}

// acctSecDetail 把服务层错误写成 detail：acctSecError /
// pyValueError 的原文即 Python str(exc)；其余 500。
func (s *Server) acctSecDetail(w http.ResponseWriter, err error) {
	var ae *acctSecError
	if errors.As(err, &ae) {
		writeDetail(w, 400, ae.msg)
		return
	}
	var pv *pyValueError
	if errors.As(err, &pv) {
		writeDetail(w, 400, pv.msg)
		return
	}
	s.log.Error("biz: account security internal error", "err", err)
	writeCodedError(w, http.StatusInternalServerError, "account_security_internal_error", "内部错误")
}

func (s *Server) hSecurityOverview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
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
	keys, err := s.listPlatformAPIKeys(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	canCreate, err := s.hasStrongFactor(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	totpObj := newPyObj()
	totpObj.Set("enabled", totpEnabled)
	pkItems := []any{}
	for _, p := range passkeys {
		pkItems = append(pkItems, passkeyOut(p))
	}
	pkObj := newPyObj()
	pkObj.Set("max", PyNum{Raw: itoa64(s.passkeyMaxPerUser(ctx))})
	pkObj.Set("items", pkItems)
	keyItems := []any{}
	for _, k := range keys {
		keyItems = append(keyItems, platformKeyOut(k))
	}
	akObj := newPyObj()
	akObj.Set("can_create", canCreate)
	akObj.Set("validity_days", PyNum{Raw: itoa64(s.platformAPIKeyValidityDays(ctx))})
	akObj.Set("items", keyItems)
	out := newPyObj()
	out.Set("totp", totpObj)
	out.Set("passkeys", pkObj)
	out.Set("api_keys", akObj)
	out.Set("has_recovery_email", user.Email != "")
	out.Set("recovery_email_masked", maskEmail(user.Email))
	writeJSON(w, 200, out)
}

func (s *Server) hTOTPSetup(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if s.acctsecRateGuard(w, user.ID, "totp_setup", 10) {
		return
	}
	secret, uri, err := s.totpStartSetup(ctx, user)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("secret", secret)
	out.Set("otpauth_uri", uri)
	writeJSON(w, 200, out)
}

func (s *Server) hTOTPEnable(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
		strField("code", 6, 6),
	})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "totp_enable", 10) {
		return
	}
	code, _ := vals["code"].(string)
	done, err := s.totpConfirmEnable(ctx, user.ID, code)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !done {
		writeDetail(w, 400, "验证码不正确或已过期，请重新输入")
		return
	}
	out := newPyObj()
	out.Set("enabled", true)
	writeJSON(w, 200, out)
}

func (s *Server) hTOTPDisable(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
		reqStrField("password"),
	})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "totp_disable", 5) {
		return
	}
	password, _ := vals["password"].(string)
	if !webauth.VerifyPassword(password, user.PasswordHash) {
		writeDetail(w, 403, "密码不正确，无法关闭动态验证码")
		return
	}
	if err := s.totpDisable(ctx, user.ID); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("enabled", false)
	writeJSON(w, 200, out)
}

func (s *Server) hPasskeyRegisterOptions(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if s.acctsecRateGuard(w, user.ID, "passkey_options", 10) {
		return
	}
	existing, err := s.listPasskeys(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	maxCount := s.passkeyMaxPerUser(ctx)
	if int64(len(existing)) >= maxCount {
		writeDetail(w, 400, "Passkey 数量已达上限（"+itoa64(maxCount)+" 枚），请先删除一枚")
		return
	}
	options, token, err := s.passkeyRegistrationOptions(ctx, r, user)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("options", options)
	out.Set("challenge_token", token)
	writeJSON(w, 200, out)
}

func (s *Server) hPasskeyRegisterVerify(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
		dictField("credential", false),
		reqStrField("challenge_token"),
		optStrField("device_name", -1),
	})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "passkey_verify", 10) {
		return
	}
	credential, _ := vals["credential"].(*PyObj)
	token, _ := vals["challenge_token"].(string)
	var deviceName *string
	if v, present := vals["device_name"]; present && v != nil {
		if str, ok := v.(string); ok {
			deviceName = &str
		}
	}
	row, err := s.passkeyVerifyAndStore(ctx, r, user, credential, token, deviceName)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	writeJSON(w, 200, passkeyOut(row))
}

// hReauthPasskeyOptions 是 POST /api/user/security/reauth/passkey/options：
// 已登录态的 Passkey 重验证断言选项（purpose=reauth 的 challenge，
// 与登录断言分用途、不可混用）。
func (s *Server) hReauthPasskeyOptions(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if s.acctsecRateGuard(w, user.ID, "reauth_passkey_options", 10) {
		return
	}
	options, token, err := s.passkeyAuthenticationOptionsFor(ctx, r, user, "reauth")
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("options", options)
	out.Set("challenge_token", token)
	writeJSON(w, 200, out)
}

// hReauthPasskeyVerify 是 POST /api/user/security/reauth/passkey/verify：
// 服务端验签通过后发 5 分钟单次 reauth token（绑定用户＋会话，
// 哈希存储），供敏感操作（TG 绑定网页验证）持 token 免密。
// 不换发登录令牌、不新增会话。
func (s *Server) hReauthPasskeyVerify(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
		dictField("credential", false),
		reqStrField("challenge_token"),
	})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "reauth_passkey_verify", 10) {
		return
	}
	credential, _ := vals["credential"].(*PyObj)
	token, _ := vals["challenge_token"].(string)
	if err := s.passkeyVerifyAssertion(ctx, r, user, credential, token, "reauth"); err != nil {
		var ae *acctSecError
		if errors.As(err, &ae) {
			writeDetail(w, 401, ae.msg)
			return
		}
		s.acctSecDetail(w, err)
		return
	}
	raw, err := s.issueReauthToken(ctx, user.ID, s.currentAccessFid(r))
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("reauth_token", raw)
	out.Set("expires_in", int64(300))
	writeJSON(w, 200, out)
}

func (s *Server) hPasskeyDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	passkeyID, ok := parseIntParam(w, params["passkey_id"], []any{"path", "passkey_id"})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "passkey_delete", 10) {
		return
	}
	row, err := s.passkeyByID(ctx, passkeyID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if row == nil || row.userID != user.ID {
		writeDetail(w, 404, "Passkey 不存在")
		return
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM user_passkeys WHERE id = $1`, row.id); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := newPyObj()
	out.Set("deleted", true)
	writeJSON(w, 200, out)
}

func (s *Server) hAPIKeyCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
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
		optStrField("name", 64),
	})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "apikey_create", 5) {
		return
	}
	// 门禁三档（友站口径）：一档无邮箱 → 403 请先绑定邮箱；
	// 二档有邮箱但无 TOTP/Passkey → 403（errNoStrongFactor，
	// hasStrongFactor 硬前置）；三档进创建。
	if user.Email == "" {
		writeDetail(w, 403, "请先绑定邮箱，才能创建 API Key。")
		return
	}
	name, _ := vals["name"].(string)
	row, plaintext, err := s.createPlatformAPIKey(ctx, user.ID, name)
	if err != nil {
		if errors.Is(err, errNoStrongFactor) {
			writeDetail(w, 403, errNoStrongFactor.Error())
			return
		}
		s.acctSecDetail(w, err)
		return
	}
	out := platformKeyOut(row)
	out.Set("plaintext", plaintext)
	writeJSON(w, 200, out)
}

func (s *Server) hAPIKeyList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	keys, err := s.listPlatformAPIKeys(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	items := []any{}
	for _, k := range keys {
		items = append(items, platformKeyOut(k))
	}
	out := newPyObj()
	out.Set("items", items)
	writeJSON(w, 200, out)
}

func (s *Server) hAPIKeyRevoke(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	keyRowID, ok := parseIntParam(w, params["key_row_id"], []any{"path", "key_row_id"})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "apikey_revoke", 10) {
		return
	}
	done, err := s.revokePlatformAPIKey(ctx, user.ID, keyRowID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !done {
		writeDetail(w, 404, "API Key 不存在")
		return
	}
	out := newPyObj()
	out.Set("revoked", true)
	writeJSON(w, 200, out)
}

func (s *Server) hSessionsList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	writeJSON(w, 200, s.listActiveSessions(ctx, user))
}

func (s *Server) hSessionLock(w http.ResponseWriter, r *http.Request, params map[string]string) {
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
		reqBoolField("locked"),
	})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "session_lock", 10) {
		return
	}
	locked, _ := vals["locked"].(bool)
	out, err := s.setSessionLock(ctx, user, params["session_id"], locked)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if out == nil {
		writeDetail(w, 404, "会话不存在")
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) hSessionRename(w http.ResponseWriter, r *http.Request, params map[string]string) {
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
		strField("display_name", 1, 100),
	})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "session_rename", 10) {
		return
	}
	name, _ := vals["display_name"].(string)
	out, err := s.renameSession(ctx, user, params["session_id"], name)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if out == nil {
		writeDetail(w, 404, "会话不存在")
		return
	}
	writeJSON(w, 200, out)
}

func (s *Server) hSessionRevoke(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.currentFullUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if s.acctsecRateGuard(w, user.ID, "session_revoke", 10) {
		return
	}
	done, err := s.revokeSession(ctx, user, params["session_id"])
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !done {
		writeDetail(w, 404, "会话不存在")
		return
	}
	out := newPyObj()
	out.Set("revoked", true)
	writeJSON(w, 200, out)
}

// hPlatformMe 是 GET /api/platform/me（X-API-Key 鉴权）。
func (s *Server) hPlatformMe(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	plaintext := strings.TrimSpace(r.Header.Get("X-API-Key"))
	key, err := s.verifyPlatformAPIKey(ctx, plaintext)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if key == nil {
		writeDetail(w, 401, "API Key 无效、已过期或已吊销")
		return
	}
	user, err := s.fullUserByID(ctx, s.pool, key.UserID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.acctSecDetail(w, err)
		return
	}
	if user == nil || !user.IsActive {
		writeDetail(w, 401, "API Key 归属账号不存在或已禁用")
		return
	}
	keyObj := newPyObj()
	keyObj.Set("key_id", key.KeyID)
	keyObj.Set("name", key.Name)
	keyObj.Set("expires_at", isoOrNil(key.ExpiresAt))
	out := newPyObj()
	out.Set("id", PyNum{Raw: itoa64(user.ID)})
	out.Set("username", user.Username)
	out.Set("email", emailOrNil(user.Email))
	out.Set("is_active", user.IsActive)
	out.Set("created_at", isoOrNil(user.CreatedAt))
	out.Set("api_key", keyObj)
	writeJSON(w, 200, out)
}
