package biz

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// 本文件是 portal 的 storage-bindings 系列移植：Python
// backend/emby_server/user_bindings.py（列表 / providers /
// 删除）＋ drive_oauth.py 的 refresh_drive_binding（重验）。
// 绑盘已下线：providers 名单按现行算法恒不含已下线 provider
// 与 drive（开关收敛为常量关）；解绑/重验只处理存量行。
//
// 与 Python 的已知差异（响应不可见）：delete_binding 与
// _apply_refresh_failure 在删行/落态前有 best-effort 的外部
// 副作用（收回用户副本 anyone-reader 分享、解绑时调 Google
// 吊销 refresh_token、待收回登记）——本移植不带这些副作用，
// 只落库内状态与响应（proto 侧 s7 已有同名钩子的独立实现，
// 与本端点的响应/落态口径无关）。

// ---- BindingError 等价物 ----

type bindingError struct {
	kind    string
	message string
}

func (e *bindingError) Error() string { return e.message }

// bindingErrorStatus 对齐 portal._binding_error_status。
func bindingErrorStatus(kind string) int {
	switch kind {
	case "not_found":
		return http.StatusNotFound
	case "transient":
		return http.StatusBadGateway
	case "conflict":
		return http.StatusConflict
	case "disabled", "forbidden":
		return http.StatusForbidden
	}
	return http.StatusBadRequest
}

var userBindingErrorMessages = map[string]string{
	"auth_error":          "账号凭据不对，请重新绑定。",
	"expired":             "登录已过期，请重新绑定。",
	"throttled":           "账号被限制，请稍后再试或更换账号绑定。",
	"pan115_vip_required": "该 115 账号不是 VIP，115 绑定需要 VIP 账号，请开通后重新绑定。",
	"quark_vip_required":  "该夸克账号不是会员，夸克绑定需要会员账号（免费账号下载限速、容量有限，无法正常使用），请开通会员后重新绑定。",
	"provider_removed":    "该网盘已下线，请改绑 Google Drive。",
}

var userBindingErrorOverrides = map[string]map[string]string{
	"quark": {
		"expired":   "夸克登录已过期，请重新绑定。",
		"throttled": "夸克临时拦截了这次验证（风控或操作频繁），账号没有过期，请稍后再试。",
	},
}

// userBindingErrorMessage 对齐 user_bindings.error_message
// （键名以 Python BINDING_ERROR_MESSAGES 为准，含
// pan115_vip_required；adminops3.go 的同名表键名有出入，
// 见该处既有实现，本组按 Python 原文走）。
func userBindingErrorMessage(kind string, provider string) string {
	if provider != "" {
		if ov, ok := userBindingErrorOverrides[provider]; ok {
			if msg, ok := ov[kind]; ok {
				return msg
			}
		}
	}
	if msg, ok := userBindingErrorMessages[kind]; ok {
		return msg
	}
	return "绑定不可用，请重新绑定。"
}

var errorKindToStatus = map[string]string{
	"auth_error":          "invalid",
	"expired":             "expired",
	"throttled":           "invalid",
	"pan115_vip_required": "invalid",
	"quark_vip_required":  "invalid",
	"provider_removed":    "invalid",
}

// ---- 绑定行 ----

type bindingRow struct {
	ID             int64
	UserID         int64
	Provider       string
	AccountLabel   string
	CredentialID   *int64
	Status         string
	LastVerifiedAt *time.Time
	LastErrorKind  *string
	GrantedScopes  *string
	OAuthClient    *string
	CreatedAt      *time.Time
}

const bindingCols = `id, user_id, provider, account_label, credential_id, status,
	last_verified_at, last_error_kind, granted_scopes, oauth_client, created_at`

func scanBinding(row interface{ Scan(dest ...any) error }) (*bindingRow, error) {
	b := &bindingRow{}
	var provider, label, status *string
	err := row.Scan(&b.ID, &b.UserID, &provider, &label, &b.CredentialID,
		&status, &b.LastVerifiedAt, &b.LastErrorKind, &b.GrantedScopes,
		&b.OAuthClient, &b.CreatedAt)
	if err != nil {
		return nil, err
	}
	b.Provider = strPtrVal(provider)
	b.AccountLabel = strPtrVal(label)
	b.Status = strPtrVal(status)
	return b, nil
}

func (s *Server) bindingByIDForUser(ctx context.Context, userID, bindingID int64) (*bindingRow, error) {
	b, err := scanBinding(s.pool.QueryRow(ctx,
		`SELECT `+bindingCols+` FROM user_storage_bindings
		 WHERE id = $1 AND user_id = $2`, bindingID, userID))
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return b, err
}

// normalizeOAuthClient 对齐 drive_oauth._normalize_client：
// 只有字面 "oauth2" 是第二入口，其余归一 primary。
func normalizeOAuthClient(client string) string {
	if client == "oauth2" {
		return "oauth2"
	}
	return "primary"
}

func oauthClientID(client string) string {
	if normalizeOAuthClient(client) == "oauth2" {
		return strings.TrimSpace(os.Getenv("DRIVE_OAUTH2_CLIENT_ID"))
	}
	return strings.TrimSpace(os.Getenv("DRIVE_OAUTH_CLIENT_ID"))
}

func oauthClientSecret(client string) string {
	if normalizeOAuthClient(client) == "oauth2" {
		return strings.TrimSpace(os.Getenv("DRIVE_OAUTH2_CLIENT_SECRET"))
	}
	return strings.TrimSpace(os.Getenv("DRIVE_OAUTH_CLIENT_SECRET"))
}

// serializeBinding 对齐 user_bindings.serialize_binding。
func serializeBinding(b *bindingRow) *PyObj {
	out := newPyObj()
	out.Set("id", b.ID)
	out.Set("provider", b.Provider)
	out.Set("account_label", b.AccountLabel)
	var oauthClient any
	var needsRebind bool
	var grantedList any
	if b.Provider == "drive" {
		c := normalizeOAuthClient(strPtrVal(b.OAuthClient))
		oauthClient = c
		scopes := map[string]bool{}
		if b.GrantedScopes != nil {
			for _, sc := range strings.Fields(*b.GrantedScopes) {
				scopes[sc] = true
			}
			list := []any{}
			for _, sc := range strings.Fields(*b.GrantedScopes) {
				list = append(list, sc)
			}
			grantedList = list
		}
		needsRebind = !scopes[driveFileScope]
	}
	out.Set("oauth_client", oauthClient)
	out.Set("status", b.Status)
	out.Set("last_verified_at", pyISOPtr(b.LastVerifiedAt))
	out.Set("last_error_kind", b.LastErrorKind)
	if b.LastErrorKind != nil {
		out.Set("error_message", userBindingErrorMessage(*b.LastErrorKind, b.Provider))
	} else {
		out.Set("error_message", nil)
	}
	out.Set("has_credential", true)
	out.Set("needs_rebind", needsRebind)
	out.Set("granted_scopes", grantedList)
	out.Set("created_at", pyISOPtr(b.CreatedAt))
	return out
}

// ---- handlers ----

// hUserEmbyStorageBindings 对齐 GET /api/user/emby/storage-bindings。
func (s *Server) hUserEmbyStorageBindings(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	rows, err := s.pool.Query(ctx,
		`SELECT `+bindingCols+` FROM user_storage_bindings
		 WHERE user_id = $1 ORDER BY id ASC`, user.ID)
	if err != nil {
		s.log.Error("storage bindings list failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer rows.Close()
	bindings := []any{}
	for rows.Next() {
		b, err := scanBinding(rows)
		if err != nil {
			s.log.Error("storage bindings scan failed", "error", err)
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		bindings = append(bindings, serializeBinding(b))
	}
	if err := rows.Err(); err != nil {
		s.log.Error("storage bindings rows failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("bindings", bindings)
	writeJSON(w, http.StatusOK, out)
}

var mountTypeToBindingProvider = map[string]string{
	"drive": "drive", "gdrive": "drive", "google": "drive",
	"googledrive": "drive", "google_drive": "drive",
	"115": "pan115", "pan115": "pan115",
	"quark": "quark",
}

// hUserEmbyStorageBindingProviders 对齐 GET
// /api/user/emby/storage-bindings/providers
// （user_bindings.list_binding_providers）。
func (s *Server) hUserEmbyStorageBindingProviders(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT mount_type FROM storage_mounts
		 WHERE is_enabled IS NOT FALSE`)
	if err != nil {
		s.log.Error("binding providers failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	found := map[string]bool{}
	for rows.Next() {
		var raw *string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			s.log.Error("binding providers scan failed", "error", err)
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
		if mapped, ok := mountTypeToBindingProvider[strings.ToLower(strings.TrimSpace(strPtrVal(raw)))]; ok {
			found[mapped] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.log.Error("binding providers rows failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	for _, v := range strings.Split(os.Getenv("BYOS_EXTRA_BINDING_PROVIDERS"), ",") {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "drive" || v == "pan115" || v == "quark" {
			found[v] = true
		}
	}
	// 已下线 provider 永不出现；drive 绑定开关已收敛为常量关，
	// drive 同样永不出现（drive_binding_enabled() 恒 False）。
	delete(found, "pan115")
	delete(found, "quark")
	delete(found, "drive")
	providers := []any{}
	for _, p := range []string{"drive", "pan115", "quark"} {
		if found[p] {
			providers = append(providers, p)
		}
	}
	out := newPyObj()
	out.Set("providers", providers)
	writeJSON(w, http.StatusOK, out)
}

// hUserEmbyStorageBindingDelete 对齐 DELETE
// /api/user/emby/storage-bindings/{binding_id}：删绑定行 + 其
// 凭据行（单事务；先删绑定行再删凭据行，对齐 Python 的
// flush 顺序修正）。外部收回副作用不移植（见文件头注）。
func (s *Server) hUserEmbyStorageBindingDelete(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	bindingID, ok := pathInt64(params["binding_id"])
	if !ok {
		// FastAPI 的 int 路径参数解析失败 → 422。
		writeFieldErrors(w, []fieldError{{
			typ: "int_parsing", loc: []any{"path", "binding_id"},
			msg:   "Input should be a valid integer, unable to parse string as an integer",
			input: params["binding_id"],
		}})
		return
	}
	binding, err := s.bindingByIDForUser(ctx, user.ID, bindingID)
	if err != nil {
		s.log.Error("binding delete lookup failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if binding == nil {
		writeDetail(w, http.StatusNotFound, "绑定不存在或不属于当前用户。")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.log.Error("binding delete tx failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`DELETE FROM user_storage_bindings WHERE id = $1`, binding.ID); err != nil {
		s.log.Error("binding delete failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	if binding.CredentialID != nil {
		if _, err := tx.Exec(ctx,
			`DELETE FROM mount_credentials WHERE id = $1`,
			*binding.CredentialID); err != nil {
			s.log.Error("binding credential delete failed", "error", err)
			writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		s.log.Error("binding delete commit failed", "error", err)
		writeDetail(w, http.StatusInternalServerError, "服务器内部错误")
		return
	}
	out := newPyObj()
	out.Set("success", true)
	writeJSON(w, http.StatusOK, out)
}

// pathInt64 解析 FastAPI 的 int 路径参数（十进制整数，可带
// 符号与首尾空白，对齐 pydantic 的宽松 int 解析）。
func pathInt64(raw string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return n, err == nil
}

// hUserEmbyStorageBindingVerify 对齐 POST
// /api/user/emby/storage-bindings/{binding_id}/verify。
func (s *Server) hUserEmbyStorageBindingVerify(w http.ResponseWriter, r *http.Request, params map[string]string) {
	user := s.requireEmbyUser(w, r)
	if user == nil {
		return
	}
	ctx := r.Context()
	bindingID, ok := pathInt64(params["binding_id"])
	if !ok {
		writeFieldErrors(w, []fieldError{{
			typ: "int_parsing", loc: []any{"path", "binding_id"},
			msg:   "Input should be a valid integer, unable to parse string as an integer",
			input: params["binding_id"],
		}})
		return
	}
	binding, berr := s.verifyBinding(ctx, user.ID, bindingID)
	if berr != nil {
		writeDetail(w, bindingErrorStatus(berr.kind), berr.message)
		return
	}
	writeJSON(w, http.StatusOK, serializeBinding(binding))
}

// verifyBinding 对齐 user_bindings.verify_binding。
func (s *Server) verifyBinding(ctx context.Context, userID, bindingID int64) (*bindingRow, *bindingError) {
	binding, err := s.bindingByIDForUser(ctx, userID, bindingID)
	if err != nil {
		return nil, &bindingError{"transient", "绑定校验失败，请稍后再试。"}
	}
	if binding == nil {
		return nil, &bindingError{"not_found", "绑定不存在或不属于当前用户。"}
	}
	if binding.Provider == "pan115" || binding.Provider == "quark" {
		return nil, &bindingError{"unsupported", "该网盘已下线，请改绑 Google Drive。"}
	}
	if binding.Provider == "drive" {
		return s.refreshDriveBinding(ctx, userID, binding)
	}
	return nil, &bindingError{"unsupported", "该 provider 不支持重验。"}
}

// ---- Drive 令牌编解码 ----

type driveToken struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    int64
	Scope        *string
}

// encodeDriveToken 对齐 drive_oauth.encode_drive_token。
func encodeDriveToken(access, refresh string, expiresAt int64, scope *string) string {
	obj := newPyObj()
	obj.Set("access_token", access)
	obj.Set("refresh_token", refresh)
	obj.Set("expires_at", expiresAt)
	obj.Set("token_type", "Bearer")
	obj.Set("scope", scope)
	raw, _ := marshalJSONValue(obj)
	return string(raw)
}

// decodeDriveToken 对齐 drive_oauth.decode_drive_token。
func decodeDriveToken(text string) (*driveToken, *bindingError) {
	v, jerr := ParsePyJSON([]byte(text))
	if jerr != nil {
		return nil, &bindingError{"auth_error", "Drive 凭据格式损坏，请重新绑定。"}
	}
	obj, ok := v.(*PyObj)
	if !ok {
		return nil, &bindingError{"auth_error", "Drive 凭据格式损坏，请重新绑定。"}
	}
	tok := &driveToken{}
	accessVal, _ := obj.Get("access_token")
	switch t := accessVal.(type) {
	case string:
		tok.AccessToken = t
	case nil:
	default:
		tok.AccessToken = PyStr(t)
	}
	if tok.AccessToken == "" {
		return nil, &bindingError{"auth_error", "Drive 凭据缺少 access_token，请重新绑定。"}
	}
	if rv, ok := obj.Get("refresh_token"); ok {
		if text2, ok := rv.(string); ok {
			tok.RefreshToken = text2
		}
	}
	if ev, ok := obj.Get("expires_at"); ok {
		if n, ok := pyIntLoose(ev); ok {
			tok.ExpiresAt = n
		}
	}
	if sv, ok := obj.Get("scope"); ok {
		if text2, ok := sv.(string); ok {
			tok.Scope = &text2
		}
	}
	return tok, nil
}

// ---- 凭据行 ----

type mountCredentialRow struct {
	ID             int64
	Scope          string
	OwnerUserID    *int64
	Sealed         string
	Status         string
	LastVerifiedAt *time.Time
	LastErrorKind  *string
}

// credentialOf 对齐 user_bindings._credential_of。
func (s *Server) credentialOf(ctx context.Context, b *bindingRow) (*mountCredentialRow, *bindingError) {
	if b.CredentialID == nil {
		return nil, &bindingError{"transient", "绑定凭据行缺失，请重新绑定。"}
	}
	cred := &mountCredentialRow{}
	var scope, sealed, status *string
	err := s.pool.QueryRow(ctx,
		`SELECT id, scope, owner_user_id, sealed_credential, status,
			last_verified_at, last_error_kind
		 FROM mount_credentials WHERE id = $1`, *b.CredentialID).
		Scan(&cred.ID, &scope, &cred.OwnerUserID, &sealed, &status,
			&cred.LastVerifiedAt, &cred.LastErrorKind)
	if err != nil {
		return nil, &bindingError{"transient", "绑定凭据行缺失，请重新绑定。"}
	}
	cred.Scope = strPtrVal(scope)
	cred.Sealed = strPtrVal(sealed)
	cred.Status = strPtrVal(status)
	if cred.Scope != "user" || cred.OwnerUserID == nil || *cred.OwnerUserID != b.UserID {
		return nil, &bindingError{"transient", "绑定凭据归属异常，请重新绑定。"}
	}
	return cred, nil
}

// driveCredentialOf 对齐 drive_oauth._drive_credential_of。
func (s *Server) driveCredentialOf(ctx context.Context, b *bindingRow) (*mountCredentialRow, *driveToken, *bindingError) {
	cred, berr := s.credentialOf(ctx, b)
	if berr != nil {
		return nil, nil, berr
	}
	plain, err := unsealSecret(cred.Sealed, s.secretTrimmed())
	if err != nil {
		return nil, nil, &bindingError{"auth_error",
			"Drive 凭据已失效（密钥轮换后旧密文解不开），请重新绑定。"}
	}
	if plain == "" {
		return nil, nil, &bindingError{"auth_error", "Drive 凭据为空，请重新绑定。"}
	}
	tok, berr := decodeDriveToken(plain)
	if berr != nil {
		return nil, nil, berr
	}
	return cred, tok, nil
}

// markBindingFailed 对齐 user_bindings._mark_failed：绑定行 +
// 凭据行同步落失败态（凭据行缺失/归属异常按 _credential_of
// 口径抛 transient）。
func (s *Server) markBindingFailed(ctx context.Context, b *bindingRow, kind string) *bindingError {
	status, ok := errorKindToStatus[kind]
	if !ok {
		return nil
	}
	cred, berr := s.credentialOf(ctx, b)
	if berr != nil {
		return berr
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE user_storage_bindings SET status = $1, last_error_kind = $2
		 WHERE id = $3`, status, kind, b.ID); err != nil {
		return &bindingError{"transient", "绑定状态保存失败，请稍后再试。"}
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE mount_credentials SET status = $1, last_error_kind = $2
		 WHERE id = $3`, status, kind, cred.ID); err != nil {
		return &bindingError{"transient", "绑定状态保存失败，请稍后再试。"}
	}
	b.Status = status
	k := kind
	b.LastErrorKind = &k
	return nil
}

// applyRefreshFailure 对齐 drive_oauth._apply_refresh_failure：
// 仅 expired / auth_error 落行（分享收回钩子不移植，见文件头
// 注）；返回落态后的绑定行。
func (s *Server) applyRefreshFailure(ctx context.Context, b *bindingRow, kind string) (*bindingRow, *bindingError) {
	if kind == "expired" || kind == "auth_error" {
		if berr := s.markBindingFailed(ctx, b, kind); berr != nil {
			return nil, berr
		}
	}
	fresh, err := s.bindingByIDForUser(ctx, b.UserID, b.ID)
	if err != nil || fresh == nil {
		return b, nil
	}
	return fresh, nil
}

// storeRefreshedToken 对齐 drive_oauth._store_refreshed_token。
func (s *Server) storeRefreshedToken(ctx context.Context, b *bindingRow, cred *mountCredentialRow, fresh *driveToken) error {
	var oldScope *string
	if plain, err := unsealSecret(cred.Sealed, s.secretTrimmed()); err == nil {
		if old, berr := decodeDriveToken(plain); berr == nil {
			oldScope = old.Scope
		}
	}
	sealed, err := sealSecret(
		encodeDriveToken(fresh.AccessToken, fresh.RefreshToken, fresh.ExpiresAt, oldScope),
		s.secretTrimmed())
	if err != nil {
		return err
	}
	now := nowNaive()
	if _, err := s.pool.Exec(ctx,
		`UPDATE mount_credentials
		 SET sealed_credential = $1, status = 'active',
		     last_verified_at = $2, last_error_kind = NULL
		 WHERE id = $3`, sealed, now, cred.ID); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE user_storage_bindings
		 SET status = 'active', last_verified_at = $1, last_error_kind = NULL
		 WHERE id = $2`, now, b.ID); err != nil {
		return err
	}
	return nil
}

// ---- Google HTTP（刷新 / 验活） ----

var driveHTTPClient = &http.Client{Timeout: 30 * time.Second}

const driveTokenURL = "https://oauth2.googleapis.com/token"
const driveAboutURL = "https://www.googleapis.com/drive/v3/about"

// classifyHTTPFailure 对齐 drive_oauth._classify_http_failure：
// 返回 "" 表示一过性失败（None）。
func classifyHTTPFailure(status int, body []byte) string {
	text := ""
	errorCode := ""
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err == nil && parsed != nil {
		switch errVal := parsed["error"].(type) {
		case map[string]any:
			errorCode, _ = errVal["message"].(string)
			text = errorCode
			if list, ok := errVal["errors"].([]any); ok {
				for _, d := range list {
					if dm, ok := d.(map[string]any); ok {
						if reason, ok := dm["reason"].(string); ok {
							text += " " + reason
						}
					}
				}
			}
		case string:
			errorCode = errVal
			text = errVal
		}
	} else {
		text = string(body)
	}
	lowered := strings.ToLower(text)
	if errorCode == "invalid_grant" || strings.Contains(lowered, "invalid_grant") {
		return "expired"
	}
	if status == 429 || strings.Contains(strings.ReplaceAll(lowered, " ", ""), "ratelimitexceeded") {
		return "throttled"
	}
	if errorCode == "invalid_client" || errorCode == "unauthorized_client" {
		return "auth_error"
	}
	if status == 401 {
		return "expired"
	}
	if status == 403 {
		return "auth_error"
	}
	return ""
}

// refreshAccessToken 对齐 drive_oauth.refresh_access_token。
func refreshAccessToken(ctx context.Context, refreshToken, client string) (*driveToken, *bindingError) {
	form := neturl.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {oauthClientID(client)},
		"client_secret": {oauthClientSecret(client)},
		"refresh_token": {refreshToken},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		driveTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, &bindingError{"transient",
			fmt.Sprintf("刷新令牌时网络失败（可重试）：%v", err)}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := driveHTTPClient.Do(req)
	if err != nil {
		return nil, &bindingError{"transient",
			fmt.Sprintf("刷新令牌时网络失败（可重试）：%v", err)}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		kind := classifyHTTPFailure(resp.StatusCode, body)
		if kind == "" {
			return nil, &bindingError{"transient",
				fmt.Sprintf("刷新令牌时上游失败（可重试）：HTTP %d", resp.StatusCode)}
		}
		return nil, &bindingError{kind, userBindingErrorMessage(kind, "")}
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil || parsed == nil {
		return nil, &bindingError{"transient", "刷新令牌返回非 JSON（可重试）。"}
	}
	access, _ := parsed["access_token"].(string)
	access = strings.TrimSpace(access)
	if access == "" {
		return nil, &bindingError{"auth_error", "刷新令牌未返回 access_token。"}
	}
	newRefresh, _ := parsed["refresh_token"].(string)
	newRefresh = strings.TrimSpace(newRefresh)
	if newRefresh == "" {
		newRefresh = refreshToken
	}
	expiresIn := int64(3600)
	if v, ok := parsed["expires_in"].(float64); ok && v != 0 {
		expiresIn = int64(v)
	}
	return &driveToken{
		AccessToken:  access,
		RefreshToken: newRefresh,
		ExpiresAt:    time.Now().Unix() + expiresIn,
	}, nil
}

// checkDriveLiveness 对齐 drive_oauth.check_drive_liveness。
func checkDriveLiveness(ctx context.Context, accessToken string) *bindingError {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		driveAboutURL+"?fields=user", nil)
	if err != nil {
		return &bindingError{"transient",
			fmt.Sprintf("验活时网络失败（可重试）：%v", err)}
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := driveHTTPClient.Do(req)
	if err != nil {
		return &bindingError{"transient",
			fmt.Sprintf("验活时网络失败（可重试）：%v", err)}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		kind := classifyHTTPFailure(resp.StatusCode, body)
		if kind == "" {
			return &bindingError{"transient",
				fmt.Sprintf("验活时上游失败（可重试）：HTTP %d", resp.StatusCode)}
		}
		return &bindingError{kind, userBindingErrorMessage(kind, "")}
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return &bindingError{"transient", "验活返回非 JSON（可重试）。"}
	}
	return nil
}

// refreshDriveBinding 对齐 drive_oauth.refresh_drive_binding。
func (s *Server) refreshDriveBinding(ctx context.Context, userID int64, binding *bindingRow) (*bindingRow, *bindingError) {
	if binding.Provider != "drive" {
		return nil, &bindingError{"unsupported", "该 provider 不走 Drive 重验。"}
	}
	cred, tok, berr := s.driveCredentialOf(ctx, binding)
	if berr != nil {
		if berr.kind == "auth_error" {
			return s.applyRefreshFailure(ctx, binding, "auth_error")
		}
		return nil, berr
	}
	if tok.RefreshToken == "" {
		return s.applyRefreshFailure(ctx, binding, "expired")
	}
	client := normalizeOAuthClient(strPtrVal(binding.OAuthClient))
	fresh, berr := refreshAccessToken(ctx, tok.RefreshToken, client)
	if berr != nil {
		if berr.kind == "expired" || berr.kind == "auth_error" {
			return s.applyRefreshFailure(ctx, binding, berr.kind)
		}
		return nil, berr
	}
	if berr := checkDriveLiveness(ctx, fresh.AccessToken); berr != nil {
		if berr.kind == "expired" || berr.kind == "auth_error" {
			return s.applyRefreshFailure(ctx, binding, berr.kind)
		}
		return nil, berr
	}
	if err := s.storeRefreshedToken(ctx, binding, cred, fresh); err != nil {
		return nil, &bindingError{"transient", "绑定状态保存失败，请稍后再试。"}
	}
	freshRow, err := s.bindingByIDForUser(ctx, userID, binding.ID)
	if err != nil || freshRow == nil {
		return binding, nil
	}
	return freshRow, nil
}
