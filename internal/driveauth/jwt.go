package driveauth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// tokenURLDefault 是 drive_changes.TOKEN_URL。
const tokenURLDefault = "https://oauth2.googleapis.com/token"

// driveScope 是 drive_changes.DRIVE_SCOPE。
const driveScope = "https://www.googleapis.com/auth/drive"

// tokenTTLSeconds 对应 drive_auth._TOKEN_TTL_SECONDS（55 分钟）。
const tokenTTLSeconds = 55 * 60

// tokenMinRemainSeconds 对应 drive_auth._TOKEN_MIN_REMAIN_SECONDS。
const tokenMinRemainSeconds = 120

// saJSON 是 SA 文件的 JSON 形态（只取消费字段）。
type saJSON struct {
	ClientEmail  string `json:"client_email"`
	PrivateKey   string `json:"private_key"`
	PrivateKeyID string `json:"private_key_id"`
	ProjectID    string `json:"project_id"`
}

// parseSAJSON 解析 SA 文件内容；非对象/解析失败回 ok=false。
func parseSAJSON(data []byte) (SA, bool) {
	var raw saJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return SA{}, false
	}
	return SA{
		ClientEmail:  raw.ClientEmail,
		PrivateKey:   raw.PrivateKey,
		PrivateKeyID: raw.PrivateKeyID,
		ProjectID:    raw.ProjectID,
	}, true
}

// b64url 对应 drive_changes._b64url（urlsafe、无填充）。
func b64url(data []byte) string {
	return base64.RawURLEncoding.EncodeToString(data)
}

// jwtHeader 是断言头（字段序与 Python json.dumps 的插入序一致）。
type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

// jwtClaims 是断言 claims（字段序同 Python dict 插入序：
// iss/scope/aud/iat/exp）。
type jwtClaims struct {
	Iss   string `json:"iss"`
	Scope string `json:"scope"`
	Aud   string `json:"aud"`
	Iat   int64  `json:"iat"`
	Exp   int64  `json:"exp"`
}

// marshalCompact 等价 Python json.dumps(separators=(",", ":"))：
// 紧凑、无 HTML 转义。
func marshalCompact(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// parseRSAPrivateKey 解析 PEM 私钥（PKCS8 优先、PKCS1 兜底，与
// cryptography.load_pem_private_key 的消费口径一致；只接受 RSA）。
func parseRSAPrivateKey(pemText string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("driveauth: private_key is not PEM")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("driveauth: private_key is not RSA")
		}
		return rsaKey, nil
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	return nil, errors.New("driveauth: private_key parse failed")
}

// buildAssertion 组装 JWT 断言（RS256 签名），对应
// drive_changes._sa_access_token 的断言构造段。
func buildAssertion(sa *SA, now time.Time) (string, error) {
	key, err := parseRSAPrivateKey(sa.PrivateKey)
	if err != nil {
		return "", err
	}
	headerJSON, err := marshalCompact(jwtHeader{Alg: "RS256", Typ: "JWT"})
	if err != nil {
		return "", err
	}
	claimsJSON, err := marshalCompact(jwtClaims{
		Iss:   sa.ClientEmail,
		Scope: driveScope,
		Aud:   tokenURLDefault,
		Iat:   now.Unix(),
		Exp:   now.Unix() + 3600,
	})
	if err != nil {
		return "", err
	}
	signingInput := b64url(headerJSON) + "." + b64url(claimsJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + b64url(sig), nil
}

// tokenResponse 是 token 端点响应（access_token/expires_in）。
type tokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

// exchangeAssertion 把断言 POST 到 token 端点换 access_token
// （grant_type=jwt-bearer、超时 30s、非 2xx 即失败），对应
// _sa_access_token 的 httpx.post 段。
func (p *Pool) exchangeAssertion(ctx context.Context, assertion string) (string, int, error) {
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
		p.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Errorf("driveauth: token endpoint HTTP %d", resp.StatusCode)
	}
	var tr tokenResponse
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", 0, err
	}
	expiresIn := tr.ExpiresIn
	if expiresIn == 0 {
		expiresIn = 3600
	}
	return tr.AccessToken, expiresIn, nil
}

// MintSAToken 对应 drive_changes._sa_access_token：先经单套缓存查
// （剩余寿命 > minRemaining 才命中），未命中才 JWT 换取并写回单套
// 缓存（store_sa_token 口径：到期 = now + expires_in）。失败回
// 空串（Python 回 None 并记 warning），永不抛。
func (p *Pool) MintSAToken(ctx context.Context, sa *SA, minRemaining float64) string {
	if sa == nil || sa.ClientEmail == "" {
		return ""
	}
	if cached, ok := p.GetCachedToken(sa.ClientEmail, minRemaining); ok {
		return cached
	}
	if sa.PrivateKey == "" {
		return ""
	}
	assertion, err := buildAssertion(sa, p.cfg.WallNow())
	if err != nil {
		p.log.Warn("driveauth: SA assertion build failed", "sa", SALogID(sa.ClientEmail), "error", err)
		return ""
	}
	token, expiresIn, err := p.exchangeAssertion(ctx, assertion)
	if err != nil {
		p.log.Warn("driveauth: SA token exchange failed", "sa", SALogID(sa.ClientEmail), "error", err)
		return ""
	}
	if token != "" {
		p.StoreToken(sa.ClientEmail, token, float64(expiresIn))
		return token
	}
	return ""
}
