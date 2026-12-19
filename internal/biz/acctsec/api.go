package acctsec

import (
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/pyjson"
	"github.com/yunhaiadmin/aetrix-go/internal/biz/pyvalidate"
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
func (s *Service) acctsecRateGuard(w http.ResponseWriter, userID int64, action string, limit int) bool {
	if limit <= 0 {
		limit = 10
	}
	ok, _ := s.deps.Limiter.Check("acctsec:"+action+":"+itoa64(userID), limit, 60)
	if !ok {
		writeDetail(w, 429, "操作过于频繁，请稍后再试")
		return true
	}
	return false
}

// acctSecDetail 把服务层错误写成 detail：Error 的 Msg 原文即
// Python str(exc)；其余 500（与 biz acctSecDetail 同形）。
func (s *Service) acctSecDetail(w http.ResponseWriter, err error) {
	var ae *Error
	if errors.As(err, &ae) {
		writeDetail(w, 400, ae.Msg)
		return
	}
	s.deps.Log.Error("biz: account security internal error", "err", err)
	writeCodedError(w, http.StatusInternalServerError, "account_security_internal_error", "内部错误")
}

func (s *Service) HandleSecurityOverview(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	totpEnabled, err := s.TotpEnabledFor(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	passkeys, err := s.ListPasskeys(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	keys, err := s.ListPlatformAPIKeys(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	canCreate, err := s.hasStrongFactor(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	totpObj := pyjson.New()
	totpObj.Set("enabled", totpEnabled)
	pkItems := []any{}
	for _, p := range passkeys {
		pkItems = append(pkItems, passkeyOut(p))
	}
	pkObj := pyjson.New()
	pkObj.Set("max", pyjson.Num{Raw: itoa64(s.PasskeyMaxPerUser(ctx))})
	pkObj.Set("items", pkItems)
	keyItems := []any{}
	for _, k := range keys {
		keyItems = append(keyItems, platformKeyOut(k))
	}
	akObj := pyjson.New()
	akObj.Set("can_create", canCreate)
	akObj.Set("validity_days", pyjson.Num{Raw: itoa64(s.platformAPIKeyValidityDays(ctx))})
	akObj.Set("items", keyItems)
	out := pyjson.New()
	out.Set("totp", totpObj)
	out.Set("passkeys", pkObj)
	out.Set("api_keys", akObj)
	out.Set("has_recovery_email", user.Email != "")
	out.Set("recovery_email_masked", MaskEmail(user.Email))
	writeJSON(w, 200, out)
}

func (s *Service) HandleTOTPSetup(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(r)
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
	out := pyjson.New()
	out.Set("secret", secret)
	out.Set("otpauth_uri", uri)
	writeJSON(w, 200, out)
}

func (s *Service) HandleTOTPEnable(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := pyvalidate.ParseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := pyvalidate.ValidateFields(w, body, []pyvalidate.FieldSpec{
		pyvalidate.StrField("code", 6, 6),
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
	out := pyjson.New()
	out.Set("enabled", true)
	writeJSON(w, 200, out)
}

func (s *Service) HandleTOTPDisable(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := pyvalidate.ParseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := pyvalidate.ValidateFields(w, body, []pyvalidate.FieldSpec{
		pyvalidate.ReqStrField("password"),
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
	out := pyjson.New()
	out.Set("enabled", false)
	writeJSON(w, 200, out)
}

func (s *Service) HandlePasskeyRegisterOptions(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if s.acctsecRateGuard(w, user.ID, "passkey_options", 10) {
		return
	}
	existing, err := s.ListPasskeys(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	maxCount := s.PasskeyMaxPerUser(ctx)
	if int64(len(existing)) >= maxCount {
		writeDetail(w, 400, "Passkey 数量已达上限（"+itoa64(maxCount)+" 枚），请先删除一枚")
		return
	}
	options, token, err := s.passkeyRegistrationOptions(ctx, r, user)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := pyjson.New()
	out.Set("options", options)
	out.Set("challenge_token", token)
	writeJSON(w, 200, out)
}

func (s *Service) HandlePasskeyRegisterVerify(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := pyvalidate.ParseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := pyvalidate.ValidateFields(w, body, []pyvalidate.FieldSpec{
		pyvalidate.DictField("credential", false),
		pyvalidate.ReqStrField("challenge_token"),
		pyvalidate.OptStrField("device_name", -1),
	})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "passkey_verify", 10) {
		return
	}
	credential, _ := vals["credential"].(*pyjson.Obj)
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
func (s *Service) HandleReauthPasskeyOptions(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if s.acctsecRateGuard(w, user.ID, "reauth_passkey_options", 10) {
		return
	}
	options, token, err := s.PasskeyAuthenticationOptionsFor(ctx, r, user, "reauth")
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := pyjson.New()
	out.Set("options", options)
	out.Set("challenge_token", token)
	writeJSON(w, 200, out)
}

// hReauthPasskeyVerify 是 POST /api/user/security/reauth/passkey/verify：
// 服务端验签通过后发 5 分钟单次 reauth token（绑定用户＋会话，
// 哈希存储），供敏感操作（TG 绑定网页验证）持 token 免密。
// 不换发登录令牌、不新增会话。
func (s *Service) HandleReauthPasskeyVerify(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := pyvalidate.ParseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := pyvalidate.ValidateFields(w, body, []pyvalidate.FieldSpec{
		pyvalidate.DictField("credential", false),
		pyvalidate.ReqStrField("challenge_token"),
	})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "reauth_passkey_verify", 10) {
		return
	}
	credential, _ := vals["credential"].(*pyjson.Obj)
	token, _ := vals["challenge_token"].(string)
	if err := s.passkeyVerifyAssertion(ctx, r, user, credential, token, "reauth"); err != nil {
		var ae *Error
		if errors.As(err, &ae) {
			writeDetail(w, 401, ae.Msg)
			return
		}
		s.acctSecDetail(w, err)
		return
	}
	raw, err := s.IssueReauthToken(ctx, user.ID, s.CurrentAccessFid(r))
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := pyjson.New()
	out.Set("reauth_token", raw)
	out.Set("expires_in", int64(300))
	writeJSON(w, 200, out)
}

func (s *Service) HandlePasskeyDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	passkeyID, ok := pyvalidate.ParseIntParam(w, params["passkey_id"], []any{"path", "passkey_id"})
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
	if _, err := s.deps.Pool.Exec(ctx, `DELETE FROM user_passkeys WHERE id = $1`, row.id); err != nil {
		s.acctSecDetail(w, err)
		return
	}
	out := pyjson.New()
	out.Set("deleted", true)
	writeJSON(w, 200, out)
}

func (s *Service) HandleAPIKeyCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := pyvalidate.ParseModelBody(w, r)
	if !ok {
		return
	}
	vals, ok := pyvalidate.ValidateFields(w, body, []pyvalidate.FieldSpec{
		pyvalidate.OptStrField("name", 64),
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
	row, plaintext, err := s.CreatePlatformAPIKey(ctx, user.ID, name)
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

func (s *Service) HandleAPIKeyList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	keys, err := s.ListPlatformAPIKeys(ctx, user.ID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	items := []any{}
	for _, k := range keys {
		items = append(items, platformKeyOut(k))
	}
	out := pyjson.New()
	out.Set("items", items)
	writeJSON(w, 200, out)
}

func (s *Service) HandleAPIKeyRevoke(w http.ResponseWriter, r *http.Request, params map[string]string) {
	ctx := r.Context()
	user, herr := s.currentUser(r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	keyRowID, ok := pyvalidate.ParseIntParam(w, params["key_row_id"], []any{"path", "key_row_id"})
	if !ok {
		return
	}
	if s.acctsecRateGuard(w, user.ID, "apikey_revoke", 10) {
		return
	}
	done, err := s.RevokePlatformAPIKey(ctx, user.ID, keyRowID)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if !done {
		writeDetail(w, 404, "API Key 不存在")
		return
	}
	out := pyjson.New()
	out.Set("revoked", true)
	writeJSON(w, 200, out)
}

// hPlatformMe 是 GET /api/platform/me（X-API-Key 鉴权）。
func (s *Service) HandlePlatformMe(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	plaintext := strings.TrimSpace(r.Header.Get("X-API-Key"))
	key, err := s.VerifyPlatformAPIKey(ctx, plaintext)
	if err != nil {
		s.acctSecDetail(w, err)
		return
	}
	if key == nil {
		writeDetail(w, 401, "API Key 无效、已过期或已吊销")
		return
	}
	user, err := s.deps.UserByID(ctx, key.UserID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.acctSecDetail(w, err)
		return
	}
	if user == nil || !user.IsActive {
		writeDetail(w, 401, "API Key 归属账号不存在或已禁用")
		return
	}
	keyObj := pyjson.New()
	keyObj.Set("key_id", key.KeyID)
	keyObj.Set("name", key.Name)
	keyObj.Set("expires_at", IsoOrNil(key.ExpiresAt))
	out := pyjson.New()
	out.Set("id", pyjson.Num{Raw: itoa64(user.ID)})
	out.Set("username", user.Username)
	out.Set("email", emailOrNil(user.Email))
	out.Set("is_active", user.IsActive)
	out.Set("created_at", IsoOrNil(user.CreatedAt))
	out.Set("api_key", keyObj)
	writeJSON(w, 200, out)
}
