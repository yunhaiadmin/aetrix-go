package proto

// S7 · Drive OAuth 令牌口（drive_oauth.py）：绑定凭据解封、令牌
// 刷新与失败落态。BYOS 中继/usercopy 后路/副本公开自愈共用，
// 绝不回落 SA 池。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// driveOAuthError 对齐 DriveOAuthError（kind + message）。
type driveOAuthError struct {
	Kind    string
	Message string
}

func (e *driveOAuthError) Error() string { return e.Message }

// bindingPlainError 对齐 BindingError（DriveOAuthError 的父类）：
// video_stream 的 except 只接 DriveOAuthError，本类会穿透到 500。
type bindingPlainError struct {
	Kind    string
	Message string
}

func (e *bindingPlainError) Error() string { return e.Message }

var bindingErrorMessages = map[string]string{
	"auth_error":          "账号凭据不对，请重新绑定。",
	"expired":             "登录已过期，请重新绑定。",
	"throttled":           "账号被限制，请稍后再试或更换账号绑定。",
	"pan115_vip_required": "该 115 账号不是 VIP，115 绑定需要 VIP 账号，请开通后重新绑定。",
	"quark_vip_required":  "该夸克账号不是会员，夸克绑定需要会员账号（免费账号下载限速、容量有限，无法正常使用），请开通会员后重新绑定。",
	"provider_removed":    "该网盘绑定已下线，无法继续使用。",
}

func bindingErrorMessage(kind string) string {
	if m, ok := bindingErrorMessages[kind]; ok {
		return m
	}
	return "绑定不可用，请重新绑定。"
}

var errorKindToStatus = map[string]string{
	"auth_error": "invalid", "expired": "expired", "throttled": "invalid",
	"pan115_vip_required": "invalid", "quark_vip_required": "invalid",
	"provider_removed": "invalid",
}

type driveToken struct {
	AccessToken  string  `json:"access_token"`
	RefreshToken string  `json:"refresh_token"`
	ExpiresAt    int64   `json:"expires_at"`
	Scope        *string `json:"scope"`
	TokenType    string  `json:"token_type"`
}

func encodeDriveToken(access, refresh string, expiresAt int64, scope *string) string {
	m := map[string]any{
		"access_token":  access,
		"refresh_token": refresh,
		"expires_at":    expiresAt,
		"token_type":    "Bearer",
		"scope":         scope,
	}
	raw, _ := json.Marshal(m)
	return string(raw)
}

func decodeDriveToken(text string) (*driveToken, *driveOAuthError) {
	var tok driveToken
	if err := json.Unmarshal([]byte(text), &tok); err != nil {
		return nil, &driveOAuthError{"auth_error", "Drive 凭据格式损坏，请重新绑定。"}
	}
	if tok.AccessToken == "" {
		return nil, &driveOAuthError{"auth_error", "Drive 凭据缺少 access_token，请重新绑定。"}
	}
	return &tok, nil
}

// driveCredentialOf 对齐 _drive_credential_of：回 (凭据行 id, 令牌)。
func (s *Server) driveCredentialOf(ctx context.Context, b *byosBinding) (int64, *driveToken, error) {
	if b.CredentialID == nil {
		return 0, nil, &bindingPlainError{"transient", "绑定凭据行缺失，请重新绑定。"}
	}
	var scope, sealed string
	var ownerID *int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(scope,''), owner_user_id,
		COALESCE(sealed_credential,'') FROM mount_credentials WHERE id=$1`,
		*b.CredentialID).Scan(&scope, &ownerID, &sealed)
	if err != nil {
		return 0, nil, &bindingPlainError{"transient", "绑定凭据行缺失，请重新绑定。"}
	}
	if scope != "user" || ownerID == nil || *ownerID != b.UserID {
		return 0, nil, &bindingPlainError{"transient", "绑定凭据归属异常，请重新绑定。"}
	}
	plain, uerr := s.s7.creds.UnsealSecret(sealed)
	if uerr != nil {
		return 0, nil, &driveOAuthError{"auth_error",
			"Drive 凭据已失效（密钥轮换后旧密文解不开），请重新绑定。"}
	}
	if plain == "" {
		return 0, nil, &driveOAuthError{"auth_error", "Drive 凭据为空，请重新绑定。"}
	}
	tok, derr := decodeDriveToken(plain)
	if derr != nil {
		return 0, nil, derr
	}
	return *b.CredentialID, tok, nil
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

// normalizeOAuthClient 对齐 _normalize_client（未知值归一 primary）。
func normalizeOAuthClient(client string) string {
	switch strings.TrimSpace(client) {
	case "oauth2":
		return "oauth2"
	default:
		return "primary"
	}
}

// classifyHTTPFailure 对齐 _classify_http_failure：回 kind 或 ""（一过性）。
func classifyHTTPFailure(status int, body []byte) string {
	text := ""
	errorCode := ""
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err == nil {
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
	}
	combined := errorCode + " " + text
	if strings.Contains(combined, "invalid_grant") {
		return "expired"
	}
	if strings.Contains(combined, "invalid_client") ||
		strings.Contains(combined, "unauthorized_client") {
		return "auth_error"
	}
	if status == 429 || strings.Contains(text, "rateLimitExceeded") ||
		strings.Contains(text, "userRateLimitExceeded") {
		return "throttled"
	}
	if status == 401 {
		return "expired"
	}
	if status == 403 {
		return "auth_error"
	}
	return ""
}

// refreshAccessToken 对齐 refresh_access_token。
func refreshAccessToken(ctx context.Context, refreshToken, client string) (*driveToken, *driveOAuthError) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {oauthClientID(client)},
		"client_secret": {oauthClientSecret(client)},
		"refresh_token": {refreshToken},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, &driveOAuthError{"transient", fmt.Sprintf("刷新令牌时网络失败（可重试）：%v", err)}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	httpClient := &http.Client{Timeout: 30 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, &driveOAuthError{"transient", fmt.Sprintf("刷新令牌时网络失败（可重试）：%v", err)}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		kind := classifyHTTPFailure(resp.StatusCode, body)
		if kind == "" {
			return nil, &driveOAuthError{"transient",
				fmt.Sprintf("刷新令牌时上游失败（可重试）：HTTP %d", resp.StatusCode)}
		}
		return nil, &driveOAuthError{kind, bindingErrorMessage(kind)}
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, &driveOAuthError{"transient", "刷新令牌返回非 JSON（可重试）。"}
	}
	access, _ := parsed["access_token"].(string)
	access = strings.TrimSpace(access)
	if access == "" {
		return nil, &driveOAuthError{"auth_error", "刷新令牌未返回 access_token。"}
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

// markBindingFailed 对齐 ub._mark_failed（绑定行 + 凭据行同步落态）。
func (s *Server) markBindingFailed(ctx context.Context, b *byosBinding, kind string) {
	status, ok := errorKindToStatus[kind]
	if !ok {
		return
	}
	_, _ = s.pool.Exec(ctx, `UPDATE user_storage_bindings
		SET status=$2, last_error_kind=$3 WHERE id=$1`, b.ID, status, kind)
	if b.CredentialID != nil {
		_, _ = s.pool.Exec(ctx, `UPDATE mount_credentials
			SET status=$2, last_error_kind=$3 WHERE id=$1`, *b.CredentialID, status, kind)
	}
}

// applyRefreshFailure 对齐 _apply_refresh_failure：expired /
// auth_error 落行 + 收回分享钩子 + 待收回登记（DV-40 已补移植
// 两钩子，见 s7_share_revoke.go）；throttled 不落行不收回。
// 两钩子失败绝不影响落态（各自内部吞异常）。
func (s *Server) applyRefreshFailure(ctx context.Context, b *byosBinding, kind string) {
	if kind == "expired" || kind == "auth_error" {
		s.markBindingFailed(ctx, b, kind)
		s.revokeUserCopySharing(ctx, b.UserID, b, nil, false)
		s.markShareRevokePending(ctx, b.UserID)
	}
}

// storeRefreshedToken 对齐 _store_refreshed_token。
func (s *Server) storeRefreshedToken(ctx context.Context, b *byosBinding, credID int64, old *driveToken, fresh *driveToken) {
	sealed, err := s.s7.creds.SealSecret(encodeDriveToken(
		fresh.AccessToken, fresh.RefreshToken, fresh.ExpiresAt, old.Scope))
	if err != nil {
		return
	}
	_, _ = s.pool.Exec(ctx, `UPDATE mount_credentials
		SET sealed_credential=$2, status='active', last_verified_at=now(),
			last_error_kind=NULL WHERE id=$1`, credID, sealed)
	_, _ = s.pool.Exec(ctx, `UPDATE user_storage_bindings
		SET status='active', last_verified_at=now(), last_error_kind=NULL
		WHERE id=$1`, b.ID)
}

const oauthTokenRefreshMarginSec = 300

// getBindingDriveAccessToken 对齐 get_binding_drive_access_token。
func (s *Server) getBindingDriveAccessToken(ctx context.Context, b *byosBinding) (string, error) {
	return s.getBindingDriveAccessTokenForce(ctx, b, false)
}

func (s *Server) getBindingDriveAccessTokenForce(ctx context.Context, b *byosBinding, forceRefresh bool) (string, error) {
	credID, tok, err := s.driveCredentialOf(ctx, b)
	if err != nil {
		return "", err
	}
	if !forceRefresh && tok.ExpiresAt > time.Now().Unix()+oauthTokenRefreshMarginSec {
		return tok.AccessToken, nil
	}
	if tok.RefreshToken == "" {
		s.applyRefreshFailure(ctx, b, "expired")
		return "", &driveOAuthError{"expired", bindingErrorMessage("expired")}
	}
	fresh, rerr := refreshAccessToken(ctx, tok.RefreshToken, normalizeOAuthClient(b.OAuthClient))
	if rerr != nil {
		if rerr.Kind == "expired" || rerr.Kind == "auth_error" {
			s.applyRefreshFailure(ctx, b, rerr.Kind)
		} else if rerr.Kind == "throttled" {
			return "", &driveOAuthError{"transient", "刷新令牌时上游限流（可重试，凭据未改）。"}
		}
		return "", rerr
	}
	s.storeRefreshedToken(ctx, b, credID, tok, fresh)
	return fresh.AccessToken, nil
}

// getTokenForUser 对齐 get_token_for_user：最早 active 绑定。
func (s *Server) getTokenForUser(ctx context.Context, userID int64) (string, error) {
	var b byosBinding
	err := s.pool.QueryRow(ctx, `SELECT id, user_id, COALESCE(provider,''),
		COALESCE(status,''), credential_id, COALESCE(oauth_client,'')
		FROM user_storage_bindings
		WHERE user_id=$1 AND provider='drive' AND status='active'
		ORDER BY id LIMIT 1`, userID).
		Scan(&b.ID, &b.UserID, &b.Provider, &b.Status, &b.CredentialID, &b.OAuthClient)
	if err != nil {
		return "", &driveOAuthError{"not_found", "当前用户没有可用的 Drive 绑定。"}
	}
	return s.getBindingDriveAccessToken(ctx, &b)
}

// byosTokenErrorDetail 对齐 BYOS 分支的 DriveOAuthError 文案加工。
func byosTokenErrorDetail(exc *driveOAuthError) string {
	detail := exc.Message
	if detail == "" {
		detail = "Drive 绑定令牌不可用"
	}
	switch exc.Kind {
	case "expired", "auth_error":
		if !strings.Contains(detail, "重新绑定") {
			detail += "，请重新绑定。"
		}
	case "transient":
		if !strings.Contains(detail, "重试") {
			detail += "，可重试。"
		}
	default:
		detail = "Drive 绑定令牌不可用，请重新绑定。"
	}
	return detail
}

// strconvUnused 防未用导入（strconv 在本文件由 expires 解析间接使用
// 时保留）。
var _ = strconv.Itoa
