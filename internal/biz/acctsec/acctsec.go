package acctsec

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/pyjson"
	"github.com/yunhaiadmin/aetrix-go/internal/biz/webauthn"
	"github.com/yunhaiadmin/aetrix-go/internal/fernet"
	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// Deps 是账号安全域对 biz 宿主的显式依赖（连接池 / 日志 / JWT 密钥 /
// 登录滑窗限流，以及当前用户与 JWT 解码两个回调）。
type Deps struct {
	Pool    *pgxpool.Pool
	Log     *slog.Logger
	Secret  []byte
	Limiter *webauth.SlidingLimiter

	// CurrentUser 对齐 biz currentFullUser（JWT 当前用户）。
	CurrentUser func(ctx context.Context, r *http.Request) (*User, *httpx.HTTPError)
	// UserByID 对齐 biz fullUserByID（/platform/me 回读归属账号）。
	UserByID func(ctx context.Context, id int64) (*User, error)
	// JWTDecode 对齐 biz jwtDecode(token, expectedType)。
	JWTDecode func(token, expectedType string) map[string]any
}

// User 是账号安全域需要的最小用户视图（biz *fullUser 适配而来）。
type User struct {
	ID           int64
	Username     string
	Email        string
	PasswordHash string
	IsActive     bool
	CreatedAt    *time.Time
}

// Service 是账号安全域（TOTP / Passkey / 平台 API Key / 重验证令牌）。
type Service struct {
	deps Deps
}

// New 构造账号安全服务。
func New(deps Deps) *Service {
	if deps.Log == nil {
		deps.Log = slog.Default()
	}
	return &Service{deps: deps}
}

// 本文件是 services/account_security.py 的服务层移植：TOTP
// （Fernet 密封）、WebAuthn challenge 令牌、rp_context、
// passkey 注册/认证服务、平台 API Key。端点在 security_api.go。

// Error 是服务层 ValueError 的等价物：Error() 即 Python str(exc)
// 原文，端点层直接作 detail。
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func acctSecErr(format string, args ...any) error {
	return &Error{Msg: fmt.Sprintf(format, args...)}
}

// secretTrimmed 是 SECRET_KEY 的 os.environ 原文 strip 后形态
// （challenge key 与 platform pepper 的共同口径；与 JWT 的
// SECRET_KEY 同源）。
func (s *Service) SecretTrimmed() string {
	return strings.TrimSpace(string(s.deps.Secret))
}

// ---- 密封（secret_sealing：fernet-v1: 前缀） ----

func SealSecret(plaintext, secretKey string) (string, error) {
	digest := sha256.Sum256([]byte(secretKey))
	token, err := fernet.Encrypt(digest[:], []byte(plaintext))
	if err != nil {
		return "", err
	}
	return "fernet-v1:" + token, nil
}

func UnsealSecret(stored, secretKey string) (string, error) {
	if !strings.HasPrefix(stored, "fernet-v1:") {
		return "", acctSecErr("不支持的密钥密封格式")
	}
	digest := sha256.Sum256([]byte(secretKey))
	plain, err := fernet.Decrypt(digest[:], strings.TrimPrefix(stored, "fernet-v1:"))
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// ---- account_security 版 _config_int（行不存在/value 为
// None → 默认；否则 int(str(value).strip())，失败回默认——
// 与 devices 版不同：空串走 int() 失败回默认，同结局） ----

func (s *Service) configIntAcctSec(ctx context.Context, key string, def int64) int64 {
	var raw *string
	err := s.deps.Pool.QueryRow(ctx,
		`SELECT value FROM system_configs WHERE key = $1`, key).Scan(&raw)
	if err != nil || raw == nil {
		return def
	}
	n, ok := webauth.PyIntFromString(strings.TrimSpace(*raw))
	if !ok {
		return def
	}
	return n
}

func (s *Service) PasskeyMaxPerUser(ctx context.Context) int64 {
	n := s.configIntAcctSec(ctx, "passkey_max_per_user", 5)
	if n < 1 {
		return 1
	}
	return n
}

func (s *Service) platformAPIKeyValidityDays(ctx context.Context) int64 {
	n := s.configIntAcctSec(ctx, "platform_api_key_validity_days", 365)
	if n < 1 {
		return 1
	}
	return n
}

// ---- TOTP ----

type totpRow struct {
	id              int64
	userID          int64
	secretSealed    string
	enabled         bool
	lastUsedCounter *int64
	confirmedAt     *time.Time
}

const totpCols = `id, user_id, secret_sealed, enabled, last_used_counter, confirmed_at`

func scanTOTP(row pgx.Row) (*totpRow, error) {
	var t totpRow
	err := row.Scan(&t.id, &t.userID, &t.secretSealed, &t.enabled,
		&t.lastUsedCounter, &t.confirmedAt)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *Service) totpRowFor(ctx context.Context, userID int64) (*totpRow, error) {
	t, err := scanTOTP(s.deps.Pool.QueryRow(ctx,
		`SELECT `+totpCols+` FROM user_totp WHERE user_id = $1`, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return t, err
}

// HotpCode 计算 HOTP（HMAC-SHA1 动态截断，%10^6 补零 6 位）。
func HotpCode(secretBytes []byte, counter uint64) string {
	mac := hmac.New(sha1.New, secretBytes)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	binCode := (uint32(sum[offset])&0x7f)<<24 |
		(uint32(sum[offset+1])&0xff)<<16 |
		(uint32(sum[offset+2])&0xff)<<8 |
		(uint32(sum[offset+3]) & 0xff)
	return fmt.Sprintf("%06d", binCode%1000000)
}

// MatchTOTPCounter 对齐 _match_totp_counter：码 strip 后须
// len==6 且全数字（Unicode 数字对 ASCII 码恒失配，结局等价
// 于 ASCII 检查）；候选 (now-1, now, now+1)，跳过 <=
// last_used_counter（None 与 0 都按 -1）。
func MatchTOTPCounter(secret, code string, lastUsed *int64) (int64, bool) {
	code = strings.TrimSpace(code)
	if len([]rune(code)) != 6 {
		return 0, false
	}
	secretBytes, err := base32.StdEncoding.WithPadding(base32.NoPadding).
		DecodeString(strings.ToUpper(secret))
	if err != nil {
		// pyotp 的 base32 解码失败在 totp 构造时不抛、比较恒
		// 不命中（实际 secret 由 random_base32 生成恒合法）。
		return 0, false
	}
	after := int64(-1)
	if lastUsed != nil && *lastUsed != 0 {
		after = *lastUsed
	}
	nowCounter := time.Now().Unix() / 30
	for _, delta := range []int64{-1, 0, 1} {
		counter := nowCounter + delta
		if counter <= after {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(HotpCode(secretBytes, uint64(counter))), []byte(code)) == 1 {
			return counter, true
		}
	}
	return 0, false
}

// totpEnabledFor 对齐 totp_enabled_for（读密封失败响亮抛错 →
// 上层 500，忠实移植）。
func (s *Service) TotpEnabledFor(ctx context.Context, userID int64) (bool, error) {
	row, err := s.totpRowFor(ctx, userID)
	if err != nil {
		return false, err
	}
	return row != nil && row.enabled, nil
}

func (s *Service) totpStartSetup(ctx context.Context, user *User) (string, string, error) {
	row, err := s.totpRowFor(ctx, user.ID)
	if err != nil {
		return "", "", err
	}
	if row != nil && row.enabled {
		return "", "", acctSecErr("动态验证码已启用，请先关闭再重新设置")
	}
	// pyotp random_base32：32 字符 A-Z2-7。
	raw := make([]byte, 20)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw)
	sealed, err := SealSecret(secret, s.SecretTrimmed())
	if err != nil {
		return "", "", err
	}
	now := nowNaive()
	if row == nil {
		_, err = s.deps.Pool.Exec(ctx,
			`INSERT INTO user_totp (user_id, secret_sealed, enabled, last_used_counter,
				confirmed_at, created_at, updated_at)
			 VALUES ($1, $2, false, NULL, NULL, $3, $3)`,
			user.ID, sealed, now)
	} else {
		_, err = s.deps.Pool.Exec(ctx,
			`UPDATE user_totp SET secret_sealed = $2, enabled = false,
				last_used_counter = NULL, confirmed_at = NULL, updated_at = $3
			 WHERE id = $1`, row.id, sealed, now)
	}
	if err != nil {
		return "", "", err
	}
	uri := "otpauth://totp/Aetrix:" + user.Username +
		"?secret=" + secret + "&issuer=Aetrix"
	return secret, uri, nil
}

func (s *Service) totpConfirmEnable(ctx context.Context, userID int64, code string) (bool, error) {
	row, err := s.totpRowFor(ctx, userID)
	if err != nil {
		return false, err
	}
	if row == nil || row.enabled {
		return false, nil
	}
	secret, err := UnsealSecret(row.secretSealed, s.SecretTrimmed())
	if err != nil {
		return false, err
	}
	counter, ok := MatchTOTPCounter(secret, code, row.lastUsedCounter)
	if !ok {
		return false, nil
	}
	now := nowNaive()
	_, err = s.deps.Pool.Exec(ctx,
		`UPDATE user_totp SET enabled = true, confirmed_at = $2,
			last_used_counter = $3, updated_at = $2 WHERE id = $1`,
		row.id, now, counter)
	return err == nil, err
}

func (s *Service) TotpVerifyLogin(ctx context.Context, userID int64, code string) (bool, error) {
	row, err := s.totpRowFor(ctx, userID)
	if err != nil {
		return false, err
	}
	if row == nil || !row.enabled {
		return false, nil
	}
	secret, err := UnsealSecret(row.secretSealed, s.SecretTrimmed())
	if err != nil {
		return false, err
	}
	counter, ok := MatchTOTPCounter(secret, code, row.lastUsedCounter)
	if !ok {
		return false, nil
	}
	_, err = s.deps.Pool.Exec(ctx,
		`UPDATE user_totp SET last_used_counter = $2, updated_at = $3 WHERE id = $1`,
		row.id, counter, nowNaive())
	return err == nil, err
}

func (s *Service) totpDisable(ctx context.Context, userID int64) error {
	_, err := s.deps.Pool.Exec(ctx, `DELETE FROM user_totp WHERE user_id = $1`, userID)
	return err
}

// ---- WebAuthn challenge 令牌 ----

const challengeTTLSeconds = 300

func (s *Service) challengeKey() []byte {
	mac := hmac.New(sha256.New, []byte(s.SecretTrimmed()))
	mac.Write([]byte("aetrix-webauthn-challenge"))
	return mac.Sum(nil)
}

func (s *Service) issueChallenge(purpose string, userID int64, challenge []byte) string {
	payload := pyjson.New()
	payload.Set("p", purpose)
	payload.Set("u", pyjson.Num{Raw: fmt.Sprintf("%d", userID)})
	payload.Set("c", webauthn.Base64URLEncode(challenge))
	payload.Set("exp", pyjson.Num{Raw: fmt.Sprintf("%d", time.Now().Unix()+challengeTTLSeconds)})
	body, _ := payload.MarshalJSON()
	mac := hmac.New(sha256.New, s.challengeKey())
	mac.Write(body)
	return webauthn.Base64URLEncode(body) + "." + webauthn.Base64URLEncode(mac.Sum(nil))
}

// parseChallenge 对齐 _parse_challenge：错误文案逐条复刻
// （binascii/JSON 底层细节文案不逐字，统一归「格式不对」，
// 见 §14）。
func (s *Service) parseChallenge(token, purpose string, userID int64) ([]byte, error) {
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 {
		return nil, acctSecErr("not enough values to unpack (expected 2, got 1)")
	}
	body, err := webauthn.Base64URLDecode(parts[0])
	if err != nil {
		return nil, acctSecErr("challenge 令牌格式不对")
	}
	sig, err := webauthn.Base64URLDecode(parts[1])
	if err != nil {
		return nil, acctSecErr("challenge 令牌格式不对")
	}
	mac := hmac.New(sha256.New, s.challengeKey())
	mac.Write(body)
	if subtle.ConstantTimeCompare(sig, mac.Sum(nil)) != 1 {
		return nil, acctSecErr("challenge 令牌签名不对")
	}
	v, jerr := pyjson.Parse(body)
	if jerr != nil {
		return nil, acctSecErr("challenge 令牌格式不对")
	}
	payload, ok := v.(*pyjson.Obj)
	if !ok {
		return nil, acctSecErr("challenge 令牌格式不对")
	}
	pRaw, _ := payload.Vals["p"].(string)
	uRaw := payload.Vals["u"]
	var uVal int64 = -1
	if uRaw != nil {
		if n, ok := pyNumToInt64Loose(uRaw); ok {
			uVal = n
		} else {
			// int(payload.get("u")) 不可转 → ValueError 冒泡。
			return nil, acctSecErr("challenge 令牌格式不对")
		}
	}
	if pRaw != purpose || uVal != userID {
		return nil, acctSecErr("challenge 令牌用途或用户不匹配")
	}
	expRaw := payload.Vals["exp"]
	expVal, expOK := pyNumToInt64Loose(expRaw)
	if expRaw == nil {
		return nil, acctSecErr("challenge 令牌格式不对")
	}
	if !expOK {
		return nil, acctSecErr("challenge 令牌格式不对")
	}
	if expVal < time.Now().Unix() {
		return nil, acctSecErr("challenge 已过期，请重试")
	}
	cRaw, _ := payload.Vals["c"].(string)
	challenge, derr := webauthn.Base64URLDecode(cRaw)
	if derr != nil {
		return nil, acctSecErr("challenge 令牌格式不对")
	}
	return challenge, nil
}

// pyNumToInt64Loose 模拟 int(x) 的宽松转换（pyjson.Num 取 Raw 做
// int() 口径、字符串走 int()、bool 走 1/0）。
func pyNumToInt64Loose(v any) (int64, bool) {
	switch t := v.(type) {
	case pyjson.Num:
		if n, ok := webauth.PyIntFromString(strings.TrimSpace(t.Raw)); ok {
			return n, true
		}
		// int(1.5) 截断口径：Raw 含小数点时按 float 截断。
		if f, ferr := ParsePyFloat(t.Raw); ferr == nil {
			return int64(f), true
		}
		return 0, false
	case string:
		n, ok := webauth.PyIntFromString(strings.TrimSpace(t))
		if !ok {
			return 0, false
		}
		return n, true
	case bool:
		if t {
			return 1, true
		}
		return 0, true
	case nil:
		return 0, false
	}
	return 0, false
}

func ParsePyFloat(raw string) (float64, error) {
	return strconv.ParseFloat(strings.TrimSpace(raw), 64)
}

// nowNaive 是本包的 naive now（与 webauth.NowWall 同实现：
// 本地墙钟分量按 UTC 标记，对齐 Python datetime.now() 落库
// 口径）。
func nowNaive() time.Time { return webauth.NowWall() }

// ---- rp_context ----

// rpContext 对齐 rp_context：Origin 头优先（urlsplit 的
// hostname 小写），否则请求 URL。
func rpContext(r *http.Request) (string, string) {
	origin := r.Header.Get("Origin")
	if origin != "" {
		if u, err := url.Parse(origin); err == nil && u.Hostname() != "" {
			return strings.ToLower(u.Hostname()), origin
		}
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	hostname := host
	if h, _, err := splitHostPortLoose(host); err == nil {
		hostname = h
	}
	if hostname == "" {
		hostname = "localhost"
	}
	return hostname, scheme + "://" + host
}

func splitHostPortLoose(hostport string) (string, string, error) {
	if i := strings.LastIndex(hostport, ":"); i >= 0 {
		return hostport[:i], hostport[i+1:], nil
	}
	return hostport, "", nil
}

// ---- passkey ----

type Passkey struct {
	id           int64
	userID       int64
	credentialID string
	publicKey    string
	signCount    int64
	transports   *string
	deviceName   *string
	createdAt    *time.Time
	lastUsedAt   *time.Time
}

const passkeyCols = `id, user_id, credential_id, public_key, sign_count, transports, device_name, created_at, last_used_at`

func scanPasskey(row pgx.Row) (*Passkey, error) {
	var p Passkey
	err := row.Scan(&p.id, &p.userID, &p.credentialID, &p.publicKey,
		&p.signCount, &p.transports, &p.deviceName, &p.createdAt, &p.lastUsedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (s *Service) ListPasskeys(ctx context.Context, userID int64) ([]*Passkey, error) {
	rows, err := s.deps.Pool.Query(ctx,
		`SELECT `+passkeyCols+` FROM user_passkeys WHERE user_id = $1 ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Passkey
	for rows.Next() {
		p, err := scanPasskey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Service) passkeyByCredentialID(ctx context.Context, credentialID string) (*Passkey, error) {
	p, err := scanPasskey(s.deps.Pool.QueryRow(ctx,
		`SELECT `+passkeyCols+` FROM user_passkeys WHERE credential_id = $1`, credentialID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

func passkeyOut(p *Passkey) *pyjson.Obj {
	o := pyjson.New()
	o.Set("id", pyjson.Num{Raw: itoa64(p.id)})
	o.Set("device_name", StrOrNil(p.deviceName))
	o.Set("transports", StrOrNil(p.transports))
	o.Set("created_at", IsoOrNil(p.createdAt))
	o.Set("last_used_at", IsoOrNil(p.lastUsedAt))
	return o
}

func StrOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func IsoOrNil(t *time.Time) any {
	if t == nil {
		return nil
	}
	return pyISO(*t)
}

func itoa64(n int64) string {
	return fmt.Sprintf("%d", n)
}

// randomChallenge 对齐 generate_challenge：64 字节随机。
func randomChallenge() ([]byte, error) {
	b := make([]byte, 64)
	_, err := rand.Read(b)
	return b, err
}

// registrationOptions 对齐 generate_registration_options 的
// options_to_json_dict 输出键序。
func registrationOptionsObj(rpID string, user *User, challenge []byte, existing []*Passkey) *pyjson.Obj {
	rp := pyjson.New()
	rp.Set("name", "Aetrix")
	rp.Set("id", rpID)
	userObj := pyjson.New()
	userObj.Set("id", webauthn.Base64URLEncode([]byte(fmt.Sprintf("%d", user.ID))))
	userObj.Set("name", user.Username)
	userObj.Set("displayName", user.Username)
	params := []any{}
	for _, alg := range []int64{-8, -7, -257} {
		p := pyjson.New()
		p.Set("type", "public-key")
		p.Set("alg", pyjson.Num{Raw: itoa64(alg)})
		params = append(params, p)
	}
	exclude := []any{}
	for _, pk := range existing {
		e := pyjson.New()
		e.Set("id", pk.credentialID)
		e.Set("type", "public-key")
		exclude = append(exclude, e)
	}
	authSel := pyjson.New()
	authSel.Set("residentKey", "preferred")
	authSel.Set("requireResidentKey", false)
	authSel.Set("userVerification", "preferred")
	o := pyjson.New()
	o.Set("rp", rp)
	o.Set("user", userObj)
	o.Set("challenge", webauthn.Base64URLEncode(challenge))
	o.Set("pubKeyCredParams", params)
	o.Set("timeout", pyjson.Num{Raw: "60000"})
	o.Set("excludeCredentials", exclude)
	o.Set("authenticatorSelection", authSel)
	o.Set("attestation", "none")
	return o
}

func authenticationOptionsObj(rpID string, challenge []byte, passkeys []*Passkey) *pyjson.Obj {
	allow := []any{}
	for _, pk := range passkeys {
		e := pyjson.New()
		e.Set("id", pk.credentialID)
		e.Set("type", "public-key")
		allow = append(allow, e)
	}
	o := pyjson.New()
	o.Set("challenge", webauthn.Base64URLEncode(challenge))
	o.Set("timeout", pyjson.Num{Raw: "60000"})
	o.Set("rpId", rpID)
	o.Set("allowCredentials", allow)
	o.Set("userVerification", "preferred")
	return o
}

// passkeyRegistrationOptions 是服务层 registration_options。
func (s *Service) passkeyRegistrationOptions(ctx context.Context, r *http.Request, user *User) (*pyjson.Obj, string, error) {
	existing, err := s.ListPasskeys(ctx, user.ID)
	if err != nil {
		return nil, "", err
	}
	rpID, origin := rpContext(r)
	_ = origin
	challenge, err := randomChallenge()
	if err != nil {
		return nil, "", err
	}
	options := registrationOptionsObj(rpID, user, challenge, existing)
	return options, s.issueChallenge("register", user.ID, challenge), nil
}

// passkeyVerifyAndStore 对齐 verify_and_store_registration。
func (s *Service) passkeyVerifyAndStore(ctx context.Context, r *http.Request, user *User, credential *pyjson.Obj, challengeToken string, deviceName *string) (*Passkey, error) {
	maxCount := s.PasskeyMaxPerUser(ctx)
	existing, err := s.ListPasskeys(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	if int64(len(existing)) >= maxCount {
		return nil, acctSecErr("Passkey 数量已达上限（%d 枚）", maxCount)
	}
	expectedChallenge, err := s.parseChallenge(challengeToken, "register", user.ID)
	if err != nil {
		return nil, err
	}
	rpID, origin := rpContext(r)
	verified, err := webauthn.VerifyRegistration(credential, expectedChallenge, rpID, origin)
	if err != nil {
		return nil, acctSecErr("Passkey 注册校验未通过，请重试")
	}
	credentialIDB64 := webauthn.Base64URLEncode(verified.CredentialID)
	if dup, err := s.passkeyByCredentialID(ctx, credentialIDB64); err != nil {
		return nil, err
	} else if dup != nil {
		return nil, acctSecErr("这枚 Passkey 已经绑定过了")
	}
	// transports 从原始 credential 的 response.transports 取。
	var transports *string
	if credParsed, perr := webauthn.ParseCredentialJSON(credential, true); perr == nil && credParsed.HasTransports && len(credParsed.Transports) > 0 {
		joined := truncRunes(strings.Join(credParsed.Transports, ","), 255)
		transports = &joined
	}
	var deviceNameVal *string
	if deviceName != nil {
		name := truncRunes(strings.TrimSpace(*deviceName), 100)
		if name != "" {
			deviceNameVal = &name
		}
	}
	now := nowNaive()
	var id int64
	err = s.deps.Pool.QueryRow(ctx,
		`INSERT INTO user_passkeys (user_id, credential_id, public_key, sign_count,
			transports, device_name, created_at, last_used_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, NULL) RETURNING id`,
		user.ID, credentialIDB64, webauthn.Base64URLEncode(verified.PublicKeyBytes),
		int64(verified.SignCount), transports, deviceNameVal, now).Scan(&id)
	if err != nil {
		return nil, err
	}
	return s.passkeyByID(ctx, id)
}

func (s *Service) passkeyByID(ctx context.Context, id int64) (*Passkey, error) {
	p, err := scanPasskey(s.deps.Pool.QueryRow(ctx,
		`SELECT `+passkeyCols+` FROM user_passkeys WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// passkeyAuthenticationOptions 是服务层 authentication_options（登录用途）。
func (s *Service) PasskeyAuthenticationOptions(ctx context.Context, r *http.Request, user *User) (*pyjson.Obj, string, error) {
	return s.PasskeyAuthenticationOptionsFor(ctx, r, user, "auth")
}

// passkeyAuthenticationOptionsFor 同上，但 challenge 用途可指定
// （reauth：重验证断言，与登录断言分用途、不可混用）。
func (s *Service) PasskeyAuthenticationOptionsFor(ctx context.Context, r *http.Request, user *User, purpose string) (*pyjson.Obj, string, error) {
	passkeys, err := s.ListPasskeys(ctx, user.ID)
	if err != nil {
		return nil, "", err
	}
	if len(passkeys) == 0 {
		return nil, "", acctSecErr("该账号尚未绑定 Passkey")
	}
	rpID, _ := rpContext(r)
	challenge, err := randomChallenge()
	if err != nil {
		return nil, "", err
	}
	options := authenticationOptionsObj(rpID, challenge, passkeys)
	return options, s.issueChallenge(purpose, user.ID, challenge), nil
}

// passkeyVerifyLoginAssertion 对齐 verify_login_assertion。
func (s *Service) PasskeyVerifyLoginAssertion(ctx context.Context, r *http.Request, user *User, credential *pyjson.Obj, challengeToken string) error {
	return s.passkeyVerifyAssertion(ctx, r, user, credential, challengeToken, "auth")
}

// passkeyVerifyAssertion 同上，但 challenge 用途可指定
// （reauth：重验证断言，与登录断言分用途、不可混用）。
func (s *Service) passkeyVerifyAssertion(ctx context.Context, r *http.Request, user *User, credential *pyjson.Obj, challengeToken, purpose string) error {
	credIDRaw, _ := credential.Vals["id"].(string)
	row, err := s.passkeyByCredentialID(ctx, credIDRaw)
	if err != nil {
		return err
	}
	if row == nil || row.userID != user.ID {
		return acctSecErr("这枚 Passkey 不属于该账号")
	}
	expectedChallenge, err := s.parseChallenge(challengeToken, purpose, user.ID)
	if err != nil {
		return err
	}
	rpID, origin := rpContext(r)
	pubKeyBytes, err := webauthn.Base64URLDecode(row.publicKey)
	if err != nil {
		return acctSecErr("Passkey 校验未通过，请重试")
	}
	newCount, err := webauthn.VerifyAuthentication(credential, expectedChallenge, rpID, origin, pubKeyBytes, row.signCount)
	if err != nil {
		return acctSecErr("Passkey 校验未通过，请重试")
	}
	now := nowNaive()
	_, err = s.deps.Pool.Exec(ctx,
		`UPDATE user_passkeys SET sign_count = $2, last_used_at = $3 WHERE id = $1`,
		row.id, int64(newCount), now)
	return err
}

// ---- Passkey 重验证 token ----

// reauthTokenTTL 是 Passkey 重验证 token 有效期（5 分钟）。
const reauthTokenTTL = 5 * time.Minute

// currentAccessFid 取当前请求 access token 的 fid（会话绑定用；
// 无 Bearer 或无 fid 时为空串）。
func (s *Service) CurrentAccessFid(r *http.Request) string {
	token, ok := bearerToken(r)
	if !ok {
		return ""
	}
	payload := s.deps.JWTDecode(token, "access")
	if payload == nil {
		return ""
	}
	fid, _ := payload["fid"].(string)
	return fid
}

// ensureUserReauthTokens 幂等建 Passkey 重验证 token 表（2026-12-09
// 账号安全收尾：服务端验签替代前端布尔断言）。存档见
// deploy/migrations/20261209_user_reauth_tokens.sql，两处须同步。
func (s *Service) EnsureUserReauthTokens(ctx context.Context) error {
	_, err := s.deps.Pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS user_reauth_tokens (
		id bigserial PRIMARY KEY, user_id bigint NOT NULL,
		token_hash text NOT NULL, session_fid text NOT NULL DEFAULT '',
		created_at timestamp, expires_at timestamp, used_at timestamp)`)
	if err != nil {
		return err
	}
	_, err = s.deps.Pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS idx_user_reauth_tokens_hash
		ON user_reauth_tokens (user_id, token_hash)`)
	return err
}

// issueReauthToken 发短期单次重验证 token：32 字节随机明文只返回
// 一次，库里只存 SHA-256 哈希（password_reset_tokens 同口径）；
// 绑定用户＋当前会话 fid；发新 token 时作废该用户旧未用 token。
func (s *Service) IssueReauthToken(ctx context.Context, userID int64, fid string) (string, error) {
	raw, err := TokenURLSafe(32)
	if err != nil {
		return "", err
	}
	now := nowNaive()
	tx, err := s.deps.Pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		`UPDATE user_reauth_tokens SET used_at = $2
		 WHERE user_id = $1 AND used_at IS NULL`, userID, now); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO user_reauth_tokens (user_id, token_hash, session_fid, created_at, expires_at, used_at)
		 VALUES ($1, $2, $3, $4, $5, NULL)`,
		userID, sha256Hex(raw), fid, now, now.Add(reauthTokenTTL)); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return raw, nil
}

// consumeReauthToken 核销单次重验证 token：用户＋会话 fid 须一致、
// 未过期、未用过；核销成功才返回 true（UPDATE 的 used_at IS NULL
// 条件保证单次，失败的核销不消耗 token——过期/错用户/错会话的
// 行原样留在库里供审计，used_at 仍为空）。
func (s *Service) ConsumeReauthToken(ctx context.Context, userID int64, fid, raw string) (bool, error) {
	now := nowNaive()
	var id int64
	var expiresAt time.Time
	var storedFid string
	err := s.deps.Pool.QueryRow(ctx,
		`SELECT id, expires_at, session_fid FROM user_reauth_tokens
		  WHERE user_id = $1 AND token_hash = $2 AND used_at IS NULL`,
		userID, sha256Hex(raw)).Scan(&id, &expiresAt, &storedFid)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if storedFid != fid || !expiresAt.After(now) {
		return false, nil
	}
	tag, err := s.deps.Pool.Exec(ctx,
		`UPDATE user_reauth_tokens SET used_at = $2 WHERE id = $1 AND used_at IS NULL`,
		id, now)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// ---- 平台 API Key ----

type PlatformKey struct {
	ID         int64
	UserID     int64
	KeyID      string
	KeyHash    string
	Name       string
	ExpiresAt  *time.Time
	IsActive   bool
	LastUsedAt *time.Time
	CreatedAt  *time.Time
}

const platformKeyCols = `id, user_id, key_id, key_hash, name, expires_at, is_active, last_used_at, created_at`

func scanPlatformKey(row pgx.Row) (*PlatformKey, error) {
	var k PlatformKey
	err := row.Scan(&k.ID, &k.UserID, &k.KeyID, &k.KeyHash, &k.Name,
		&k.ExpiresAt, &k.IsActive, &k.LastUsedAt, &k.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &k, nil
}

func (s *Service) platformPepper() string {
	if env := strings.TrimSpace(os.Getenv("PLATFORM_API_KEY_PEPPER")); env != "" {
		return env
	}
	secret := s.SecretTrimmed()
	if secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("aetrix-platform-api-key"))
	return hex.EncodeToString(mac.Sum(nil))
}

func platformKeyHash(plaintext, pepper string) string {
	sum := sha256.Sum256([]byte(plaintext + pepper))
	return hex.EncodeToString(sum[:])
}

// tokenURLSafe 对齐 secrets.token_urlsafe(n)：n 字节随机 →
// base64url 无填充文本。
func TokenURLSafe(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (s *Service) hasStrongFactor(ctx context.Context, userID int64) (bool, error) {
	if ok, err := s.TotpEnabledFor(ctx, userID); err != nil {
		return false, err
	} else if ok {
		return true, nil
	}
	keys, err := s.ListPasskeys(ctx, userID)
	if err != nil {
		return false, err
	}
	return len(keys) > 0, nil
}

var errNoStrongFactor = acctSecErr("请先绑定动态验证码或 Passkey，再创建 API Key。")

// createPlatformAPIKey 对齐 create_platform_api_key：返回
// (行, 明文)；无强因子回 errNoStrongFactor（端点转 403 的
// PermissionError 形态）。
func (s *Service) CreatePlatformAPIKey(ctx context.Context, userID int64, name string) (*PlatformKey, string, error) {
	strong, err := s.hasStrongFactor(ctx, userID)
	if err != nil {
		return nil, "", err
	}
	if !strong {
		return nil, "", errNoStrongFactor
	}
	pepper := s.platformPepper()
	var plaintext string
	for attempt := 0; attempt < 5; attempt++ {
		tok, err := TokenURLSafe(36)
		if err != nil {
			return nil, "", err
		}
		plaintext = "pak_" + tok
		keyID := plaintext[:12]
		var exists bool
		err = s.deps.Pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM user_platform_api_keys WHERE key_id = $1)`,
			keyID).Scan(&exists)
		if err != nil {
			return nil, "", err
		}
		if !exists {
			break
		}
	}
	name = truncRunes(strings.TrimSpace(name), 64)
	if name == "" {
		name = "未命名"
	}
	now := nowNaive()
	expires := now.AddDate(0, 0, int(s.platformAPIKeyValidityDays(ctx)))
	var id int64
	err = s.deps.Pool.QueryRow(ctx,
		`INSERT INTO user_platform_api_keys (user_id, key_id, key_hash, name,
			expires_at, is_active, last_used_at, created_at)
		 VALUES ($1, $2, $3, $4, $5, true, NULL, $6) RETURNING id`,
		userID, plaintext[:12], platformKeyHash(plaintext, pepper), name,
		expires, now).Scan(&id)
	if err != nil {
		return nil, "", err
	}
	row, err := scanPlatformKey(s.deps.Pool.QueryRow(ctx,
		`SELECT `+platformKeyCols+` FROM user_platform_api_keys WHERE id = $1`, id))
	if err != nil {
		return nil, "", err
	}
	return row, plaintext, nil
}

func (s *Service) ListPlatformAPIKeys(ctx context.Context, userID int64) ([]*PlatformKey, error) {
	rows, err := s.deps.Pool.Query(ctx,
		`SELECT `+platformKeyCols+` FROM user_platform_api_keys
		 WHERE user_id = $1 ORDER BY id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PlatformKey
	for rows.Next() {
		k, err := scanPlatformKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// revokePlatformAPIKey 对齐 revoke_platform_api_key（软删）。
func (s *Service) RevokePlatformAPIKey(ctx context.Context, userID, keyRowID int64) (bool, error) {
	tag, err := s.deps.Pool.Exec(ctx,
		`UPDATE user_platform_api_keys SET is_active = false
		 WHERE id = $1 AND user_id = $2`, keyRowID, userID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// verifyPlatformAPIKey 对齐 verify_platform_api_key。
func (s *Service) VerifyPlatformAPIKey(ctx context.Context, plaintext string) (*PlatformKey, error) {
	plaintext = strings.TrimSpace(plaintext)
	if !strings.HasPrefix(plaintext, "pak_") {
		return nil, nil
	}
	keyID := plaintext
	if len(plaintext) > 12 {
		keyID = plaintext[:12]
	} else {
		// Python: plaintext[:12] 对短串安全（切片不报错），
		// key_id 即全文。
		keyID = plaintext
	}
	rows, err := s.deps.Pool.Query(ctx,
		`SELECT `+platformKeyCols+` FROM user_platform_api_keys
		 WHERE key_id = $1 AND is_active = true`, keyID)
	if err != nil {
		return nil, err
	}
	var candidates []*PlatformKey
	for rows.Next() {
		k, err := scanPlatformKey(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	want := platformKeyHash(plaintext, s.platformPepper())
	var matched *PlatformKey
	for _, k := range candidates {
		if subtle.ConstantTimeCompare([]byte(k.KeyHash), []byte(want)) == 1 {
			matched = k
			break
		}
	}
	if matched == nil {
		return nil, nil
	}
	now := nowNaive()
	if matched.ExpiresAt != nil && matched.ExpiresAt.Before(now) {
		return nil, nil
	}
	if _, err := s.deps.Pool.Exec(ctx,
		`UPDATE user_platform_api_keys SET last_used_at = $2 WHERE id = $1`,
		matched.ID, now); err != nil {
		s.deps.Log.Error("biz: platform api key touch failed", "err", err)
	}
	matched.LastUsedAt = &now
	return matched, nil
}

func platformKeyOut(k *PlatformKey) *pyjson.Obj {
	o := pyjson.New()
	o.Set("id", pyjson.Num{Raw: itoa64(k.ID)})
	o.Set("key_id", k.KeyID)
	o.Set("name", k.Name)
	o.Set("is_active", k.IsActive)
	o.Set("created_at", IsoOrNil(k.CreatedAt))
	o.Set("expires_at", IsoOrNil(k.ExpiresAt))
	o.Set("last_used_at", IsoOrNil(k.LastUsedAt))
	return o
}
