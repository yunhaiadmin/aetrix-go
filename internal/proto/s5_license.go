// s5_license.go —— 软件授权闸（license_client.ensure_playback_
// allowed 的 S5 执法面移植）。生产 env AETRIX_LICENSE_ENFORCE 关
// （第一行返回、零行为）；开时走本地缓存令牌评估（不联网）：
// 无码 no_code → 无域名 no_domain → 无令牌 not_activated（或服务
// 端撤销结论）→ 验签 invalid_token → 绑定核对 binding_mismatch →
// 撤销结论 → 到期/宽限 expired。拒绝一律 403＋BLOCK_MESSAGES 文案。
// 评估带 30 秒进程内缓存，缓存键与 Python 同构（码/域名/令牌
// 载荷/last_result/last_checked），键变即重评。
package proto

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const licenseDefaultPubkeyB64 = "3dn939gNHaoWyqWNcaA8/ZY2jWJTrqjCspIHLthKt+o="
const licenseBlockFallback = "软件授权校验未通过，暂时不能播放；请管理员在管理后台「系统设置 → 软件授权」处理"

var licenseBlockMessages = map[string]string{
	"no_code":          "软件授权未激活：请管理员在管理后台「系统设置 → 软件授权」填入授权码后重试",
	"no_domain":        "软件授权未激活：请管理员在管理后台「系统设置 → 软件授权」填入绑定域名后重试",
	"not_activated":    "软件授权尚未完成激活：请管理员在管理后台「系统设置 → 软件授权」点「立即校验」，或稍后再试",
	"disabled":         "本机软件授权已被停用，暂时不能播放；请联系授权提供方处理",
	"not_found":        "授权码不存在或已被删除，暂时不能播放；请管理员在管理后台核对授权码",
	"expired":          "本机软件授权已到期并超过宽限期，暂时不能播放；续费后请管理员在管理后台点「立即校验」",
	"binding_mismatch": "本机授权绑定信息不匹配（域名或机器已变更），暂时不能播放；请联系授权提供方重置绑定后重新校验",
	"invalid_token":    "本机授权凭证校验未通过，暂时不能播放；请管理员在管理后台「系统设置 → 软件授权」点「立即校验」",
}

var licenseRevokeReasons = map[string]bool{"disabled": true, "not_found": true}

func licenseEnforced() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AETRIX_LICENSE_ENFORCE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// licenseConfig 读 license_* 配置（store.get_value 口径的直查版：
// 值语义一致，热缓存差异见 s5_gate.go 文件头说明）。
func (s *Server) licenseConfig(ctx context.Context, key string) string {
	v, _ := s.gateConfigValue(ctx, key)
	return v
}

func licenseNormalizeDomain(raw string) string {
	d := strings.ToLower(strings.TrimSpace(raw))
	d = regexp.MustCompile(`^https?://`).ReplaceAllString(d, "")
	if i := strings.Index(d, "/"); i >= 0 {
		d = d[:i]
	}
	if i := strings.Index(d, "?"); i >= 0 {
		d = d[:i]
	}
	if i := strings.Index(d, ":"); i >= 0 {
		d = d[:i]
	}
	return strings.TrimRight(d, ".")
}

func (s *Server) licenseConfiguredCode(ctx context.Context) string {
	if v := strings.TrimSpace(s.licenseConfig(ctx, "license_code")); v != "" {
		return strings.ToUpper(v)
	}
	return strings.ToUpper(strings.TrimSpace(os.Getenv("AETRIX_LICENSE_CODE")))
}

func (s *Server) licenseConfiguredDomain(ctx context.Context) string {
	if v := strings.TrimSpace(s.licenseConfig(ctx, "license_domain")); v != "" {
		return licenseNormalizeDomain(v)
	}
	return licenseNormalizeDomain(os.Getenv("AETRIX_LICENSE_DOMAIN"))
}

// licenseToken 是缓存令牌的解析结果（license_token 配置行的 JSON）。
type licenseToken struct {
	payload   map[string]any
	signature string
	raw       string // payload 的 canonical 序列化（缓存键用）
}

func (s *Server) licenseLoadToken(ctx context.Context) *licenseToken {
	raw := s.licenseConfig(ctx, "license_token")
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var data map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&data); err != nil {
		return nil
	}
	payload, ok := data["license"].(map[string]any)
	sig, _ := data["signature"].(string)
	if !ok || sig == "" {
		return nil
	}
	return &licenseToken{payload: payload, signature: sig,
		raw: string(canonicalJSON(payload))}
}

// canonicalJSON 对齐 signing_util.canonical_bytes：sort_keys＋紧凑
// 分隔符＋ensure_ascii=False 的 UTF-8 JSON。
func canonicalJSON(v any) []byte {
	var buf bytes.Buffer
	writeCanonicalJSON(&buf, v)
	return buf.Bytes()
}

func writeCanonicalJSON(buf *bytes.Buffer, v any) {
	switch t := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		buf.WriteString(strconv.FormatBool(t))
	case json.Number:
		buf.WriteString(t.String())
	case float64:
		buf.WriteString(strconv.FormatFloat(t, 'g', -1, 64))
	case string:
		writeCanonicalString(buf, t)
	case []any:
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeCanonicalJSON(buf, e)
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeCanonicalString(buf, k)
			buf.WriteByte(':')
			writeCanonicalJSON(buf, t[k])
		}
		buf.WriteByte('}')
	default:
		b, _ := json.Marshal(t)
		buf.Write(b)
	}
}

// writeCanonicalString 对齐 Python json.dumps(ensure_ascii=False)
// 的字符串转义：仅转义引号、反斜杠与控制字符（\n \r \t \b \f 及
// \u00XX），非 ASCII 原样输出。
func writeCanonicalString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString("\\\"")
		case '\\':
			buf.WriteString("\\\\")
		case '\n':
			buf.WriteString("\\n")
		case '\r':
			buf.WriteString("\\r")
		case '\t':
			buf.WriteString("\\t")
		case '\b':
			buf.WriteString("\\b")
		case '\f':
			buf.WriteString("\\f")
		default:
			if r < 0x20 {
				buf.WriteString("\\u")
				const hexd = "0123456789abcdef"
				buf.WriteByte(hexd[(r>>12)&0xf])
				buf.WriteByte(hexd[(r>>8)&0xf])
				buf.WriteByte(hexd[(r>>4)&0xf])
				buf.WriteByte(hexd[r&0xf])
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
}

func licenseVerifySignature(payload map[string]any, signatureB64 string) bool {
	pubB64 := strings.TrimSpace(os.Getenv("AETRIX_LICENSE_PUBKEY"))
	if pubB64 == "" {
		pubB64 = licenseDefaultPubkeyB64
	}
	pub, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return false
	}
	sig, err := base64.StdEncoding.DecodeString(signatureB64)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(pub), canonicalJSON(payload), sig)
}

func licenseParseISO(raw any) *time.Time {
	str, _ := raw.(string)
	str = strings.TrimSpace(str)
	if str == "" {
		return nil
	}
	for _, layout := range []string{
		time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, str); err == nil {
			return &t
		}
	}
	return nil
}

func licensePayloadStr(payload map[string]any, key string) string {
	v, _ := payload[key].(string)
	return v
}

// licenseState 是评估结论（闸门只消费 allowed/reason）。
type licenseState struct {
	allowed bool
	reason  string
}

type licenseCacheEntry struct {
	key   string
	at    time.Time
	state licenseState
}

var licenseCacheMu sync.Mutex
var licenseCache licenseCacheEntry

// licenseEvaluate 对齐 license_client.evaluate（带 30 秒缓存）。
func (s *Server) licenseEvaluate(ctx context.Context) licenseState {
	if !licenseEnforced() {
		return licenseState{allowed: true}
	}
	code := s.licenseConfiguredCode(ctx)
	domain := s.licenseConfiguredDomain(ctx)
	tok := s.licenseLoadToken(ctx)
	lastResult := s.licenseConfig(ctx, "license_last_result")
	lastChecked := s.licenseConfig(ctx, "license_last_checked_at")
	payloadRaw := ""
	if tok != nil {
		payloadRaw = tok.raw
	}
	cacheKey := code + "\x00" + domain + "\x00" + payloadRaw + "\x00" +
		lastResult + "\x00" + lastChecked
	now := time.Now()
	licenseCacheMu.Lock()
	if licenseCache.key == cacheKey &&
		now.Sub(licenseCache.at) < 30*time.Second {
		st := licenseCache.state
		licenseCacheMu.Unlock()
		return st
	}
	licenseCacheMu.Unlock()
	st := s.licenseEvaluateFresh(ctx, code, domain, tok, lastResult, lastChecked)
	licenseCacheMu.Lock()
	licenseCache = licenseCacheEntry{key: cacheKey, at: now, state: st}
	licenseCacheMu.Unlock()
	return st
}

// licenseEvaluateFresh 对齐 license_client._evaluate_fresh。
func (s *Server) licenseEvaluateFresh(ctx context.Context, code, domain string, tok *licenseToken, lastResult, lastChecked string) licenseState {
	blocked := func(reason string) licenseState {
		return licenseState{allowed: false, reason: reason}
	}
	if code == "" {
		return blocked("no_code")
	}
	if domain == "" {
		return blocked("no_domain")
	}
	if tok == nil {
		if licenseRevokeReasons[lastResult] {
			return blocked(lastResult)
		}
		return blocked("not_activated")
	}
	payload := tok.payload
	if !licenseVerifySignature(payload, tok.signature) {
		return blocked("invalid_token")
	}
	fp := s.licenseConfig(ctx, "license_fingerprint")
	fpSHA := ""
	if fp != "" {
		sum := sha256.Sum256([]byte(fp))
		fpSHA = hex.EncodeToString(sum[:])
	}
	if strings.ToUpper(licensePayloadStr(payload, "code")) != code ||
		licenseNormalizeDomain(licensePayloadStr(payload, "domain")) != domain ||
		(fp != "" && licensePayloadStr(payload, "fp_sha256") != fpSHA) {
		return blocked("binding_mismatch")
	}
	issuedAt := licenseParseISO(payload["issued_at"])
	lastCheckedAt := licenseParseISO(lastChecked)
	if licenseRevokeReasons[lastResult] && lastCheckedAt != nil &&
		issuedAt != nil && !lastCheckedAt.Before(*issuedAt) {
		return blocked(lastResult)
	}
	expiresAt := licenseParseISO(payload["expires_at"])
	if expiresAt == nil {
		return blocked("invalid_token")
	}
	graceDays := int64(7)
	if g, ok := payload["grace_days"].(json.Number); ok {
		if n, err := g.Int64(); err == nil && n >= 0 {
			graceDays = n
		}
	}
	now := time.Now().UTC()
	if !now.After(*expiresAt) {
		return licenseState{allowed: true}
	}
	if !now.After(expiresAt.Add(time.Duration(graceDays) * 24 * time.Hour)) {
		return licenseState{allowed: true}
	}
	return blocked("expired")
}

// licenseEnsurePlaybackAllowed 对齐 license_client.ensure_playback_
// allowed：enforce 关恒放行；开时不通过 → 403＋文案。
func (s *Server) licenseEnsurePlaybackAllowed(ctx context.Context) *gateError {
	if !licenseEnforced() {
		return nil
	}
	st := s.licenseEvaluate(ctx)
	if st.allowed {
		return nil
	}
	msg := licenseBlockMessages[st.reason]
	if msg == "" {
		msg = licenseBlockFallback
	}
	return &gateError{http.StatusForbidden, msg}
}
