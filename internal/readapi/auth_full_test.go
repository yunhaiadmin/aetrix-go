package readapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

func TestParseEmbyAuthorizationPy(t *testing.T) {
	got := ParseEmbyAuthorizationPy(`MediaBrowser Client="Infuse", Device="iPhone 15", DeviceId="dev-1", Version="8.0"`)
	want := map[string]string{
		"Client": "Infuse", "Device": "iPhone 15", "DeviceId": "dev-1", "Version": "8.0",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("key %s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
	// 大小写敏感：小写 client 不写进 "Client"。
	got = ParseEmbyAuthorizationPy(`client="x", Token="t"`)
	if _, ok := got["Client"]; ok {
		t.Error("小写 client 不应命中 Client 键")
	}
	if got["Token"] != "t" {
		t.Errorf("Token = %q, want t", got["Token"])
	}
	// 值 strip('"')：首尾全部引号字符都剥。
	got = ParseEmbyAuthorizationPy(`Token=""abc""`)
	if got["Token"] != "abc" {
		t.Errorf("Token = %q, want abc", got["Token"])
	}
	// 任意段 key 含空格都剥方案前缀（不只首段）。
	got = ParseEmbyAuthorizationPy(`MediaBrowser Client="a", Other Thing="b"`)
	if got["Thing"] != "b" {
		t.Errorf("Thing = %q, want b", got["Thing"])
	}
	// 无等号段跳过；空头回空表。
	got = ParseEmbyAuthorizationPy(`garbage, Client="c"`)
	if len(got) != 1 || got["Client"] != "c" {
		t.Errorf("got %v", got)
	}
	if len(ParseEmbyAuthorizationPy("")) != 0 {
		t.Error("空头应回空表")
	}
}

func TestHTTPBearerCredentials(t *testing.T) {
	cases := []struct {
		header string
		want   string
		ok     bool
	}{
		{"Bearer abc", "abc", true},
		{"bearer abc", "abc", true},
		{"BEARER abc", "abc", true},
		{"Bearer  abc  ", "abc", true},
		{"Bearer a b", "a b", true},
		{"Bearer", "", false},
		{"Bearer ", "", false},
		{"Basic abc", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		if c.header != "" {
			r.Header.Set("Authorization", c.header)
		}
		got, ok := httpBearerCredentials(r)
		if got != c.want || ok != c.ok {
			t.Errorf("header %q: got (%q, %v), want (%q, %v)", c.header, got, ok, c.want, c.ok)
		}
	}
}

func TestTokenFromRequest(t *testing.T) {
	mk := func(mut func(r *http.Request)) (string, bool) {
		r := httptest.NewRequest("GET", "/?api_key=querykey", nil)
		mut(r)
		return tokenFromRequest(r)
	}
	// X-Emby-Token 优先且 strip。
	if v, ok := mk(func(r *http.Request) { r.Header.Set("X-Emby-Token", "  abc  ") }); v != "abc" || !ok {
		t.Errorf("X-Emby-Token: (%q, %v)", v, ok)
	}
	// X-Emby-Token 只有空白 → 候选已定（strip 后为空），不看后面。
	if v, ok := mk(func(r *http.Request) { r.Header.Set("X-Emby-Token", " ") }); v != "" || !ok {
		t.Errorf("blank X-Emby-Token: (%q, %v), want (\"\", true)", v, ok)
	}
	// X-Emby-Token 空串 → 落 X-MediaBrowser-Token。
	if v, ok := mk(func(r *http.Request) {
		r.Header.Set("X-Emby-Token", "")
		r.Header.Set("X-MediaBrowser-Token", "mb")
	}); v != "mb" || !ok {
		t.Errorf("mediabrowser: (%q, %v)", v, ok)
	}
	// X-Emby-Authorization 的 Token 字段（大小写敏感）。
	if v, ok := mk(func(r *http.Request) {
		r.Header.Set("X-Emby-Authorization", `MediaBrowser Client="x", Token="tok123"`)
	}); v != "tok123" || !ok {
		t.Errorf("authz token: (%q, %v)", v, ok)
	}
	if v, ok := mk(func(r *http.Request) {
		r.Header.Set("X-Emby-Authorization", `MediaBrowser token="abc"`)
	}); v != "querykey" || !ok {
		// 小写 token 不认 → 落 Bearer 检查（不匹配）→ api_key。
		t.Errorf("lowercase token: (%q, %v), want (querykey, true)", v, ok)
	}
	// Authorization Bearer 回落。
	if v, ok := mk(func(r *http.Request) { r.Header.Set("Authorization", "Bearer xyz") }); v != "xyz" || !ok {
		t.Errorf("bearer fallback: (%q, %v)", v, ok)
	}
	// "Bearer " 后为空 → 候选已定为空，不落 api_key。
	r := httptest.NewRequest("GET", "/?api_key=querykey", nil)
	r.Header.Set("Authorization", "Bearer ")
	if v, ok := tokenFromRequest(r); v != "" || !ok {
		t.Errorf("empty bearer: (%q, %v), want (\"\", true)", v, ok)
	}
	// 只有 api_key。
	if v, ok := mk(func(r *http.Request) {}); v != "querykey" || !ok {
		t.Errorf("api_key: (%q, %v)", v, ok)
	}
	// 全无凭据。
	r2 := httptest.NewRequest("GET", "/", nil)
	if v, ok := tokenFromRequest(r2); ok || v != "" {
		t.Errorf("none: (%q, %v), want (\"\", false)", v, ok)
	}
}

const testJWTSecret = "test-secret-key-0123456789abcdef-long"

func newJWTTestServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("SECRET_KEY", testJWTSecret)
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return New(nil, cfg)
}

func signJWT(t *testing.T, secret string, payload map[string]any) string {
	t.Helper()
	hdr, _ := json.Marshal(map[string]any{"alg": "HS256", "typ": "JWT"})
	body, _ := json.Marshal(payload)
	enc := func(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
	msg := enc(hdr) + "." + enc(body)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(msg))
	return msg + "." + enc(mac.Sum(nil))
}

func TestJWTDecodeAndResolve(t *testing.T) {
	s := newJWTTestServer(t)
	now := time.Now().Unix()
	good := signJWT(t, testJWTSecret, map[string]any{
		"sub": "42", "type": "access", "exp": now + 600, "tv": 0,
	})
	if uid, ok := s.resolveJWTUserID(good); !ok || uid != 42 {
		t.Errorf("resolveJWTUserID(good) = (%d, %v), want (42, true)", uid, ok)
	}
	// 过期。
	expired := signJWT(t, testJWTSecret, map[string]any{
		"sub": "42", "type": "access", "exp": now - 10,
	})
	if _, ok := s.resolveJWTUserID(expired); ok {
		t.Error("过期 token 不应解出 uid")
	}
	// 类型不符。
	refresh := signJWT(t, testJWTSecret, map[string]any{
		"sub": "42", "type": "refresh", "exp": now + 600,
	})
	if _, ok := s.resolveJWTUserID(refresh); ok {
		t.Error("refresh 类型不应被 access 口径接受")
	}
	// 错密钥。
	bad := signJWT(t, "another-secret-key-0123456789abcdef", map[string]any{
		"sub": "42", "type": "access", "exp": now + 600,
	})
	if _, ok := s.resolveJWTUserID(bad); ok {
		t.Error("错密钥签名不应通过")
	}
	// sub 为浮点 → int() 向零截断。
	floatSub := signJWT(t, testJWTSecret, map[string]any{
		"sub": 7.9, "type": "access", "exp": now + 600,
	})
	if uid, ok := s.resolveJWTUserID(floatSub); !ok || uid != 7 {
		t.Errorf("float sub = (%d, %v), want (7, true)", uid, ok)
	}
	// sub 非法串。
	badSub := signJWT(t, testJWTSecret, map[string]any{
		"sub": "abc", "type": "access", "exp": now + 600,
	})
	if _, ok := s.resolveJWTUserID(badSub); ok {
		t.Error("sub=abc 不应解出 uid")
	}
	// 无 exp 的 token：jose 口径下可解（只在 exp 存在时校验）。
	noExp := signJWT(t, testJWTSecret, map[string]any{"sub": "9", "type": "access"})
	if uid, ok := s.resolveJWTUserID(noExp); !ok || uid != 9 {
		t.Errorf("no-exp = (%d, %v), want (9, true)", uid, ok)
	}
}

func TestEnforceTokenFreshnessTV(t *testing.T) {
	s := newJWTTestServer(t)
	user := &fullUser{TokenVersion: 3}
	user.ID = 1
	// payload 为空。
	if herr := s.enforceTokenFreshness(context.Background(), nil, user); herr == nil || herr.Status != 401 || herr.Detail != "无效或已过期的凭证" {
		t.Errorf("nil payload: %+v", herr)
	}
	// tv 一致（无 jti/fid 不查库）。
	if herr := s.enforceTokenFreshness(context.Background(), map[string]any{"tv": json.Number("3")}, user); herr != nil {
		t.Errorf("tv match: %+v", herr)
	}
	// tv 缺失 = 0，与用户 tv=3 不符。
	if herr := s.enforceTokenFreshness(context.Background(), map[string]any{}, user); herr == nil || herr.Detail != "密码已变更，请重新登录" {
		t.Errorf("tv missing: %+v", herr)
	}
	// tv 假值（空串）折叠为 0。
	if herr := s.enforceTokenFreshness(context.Background(), map[string]any{"tv": ""}, user); herr == nil || herr.Detail != "密码已变更，请重新登录" {
		t.Errorf("tv empty str: %+v", herr)
	}
	// tv 真值非法串 → 500（Python int() 未捕获）。
	if herr := s.enforceTokenFreshness(context.Background(), map[string]any{"tv": "x"}, user); herr == nil || herr.Status != 500 {
		t.Errorf("tv bad str: %+v", herr)
	}
	// tv 字符串数字可转。
	user2 := &fullUser{TokenVersion: 2}
	if herr := s.enforceTokenFreshness(context.Background(), map[string]any{"tv": "2"}, user2); herr != nil {
		t.Errorf("tv str num: %+v", herr)
	}
}

func TestClientIPFull(t *testing.T) {
	s := newJWTTestServer(t)
	mk := func(remote, xff, real string) string {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		if real != "" {
			r.Header.Set("X-Real-IP", real)
		}
		return s.clientIPFull(r)
	}
	// 公网直连：转发头不采信。
	if got := mk("8.8.8.8:1234", "1.1.1.1", ""); got != "8.8.8.8" {
		t.Errorf("public peer: %q", got)
	}
	// 127.0.0.1 对端：uvicorn 中间件先把 client.host 改成 XFF 首项。
	if got := mk("127.0.0.1:1234", "203.0.113.9, 10.0.0.1", ""); got != "203.0.113.9" {
		t.Errorf("loopback xff: %q", got)
	}
	// XFF 首项非法且无 X-Real-IP → 回落直连对端（不再原样返回
	// 非法串；旧 uvicorn 改写口径已退役，见 webauth.ClientIP）。
	if got := mk("127.0.0.1:1234", "unknown", ""); got != "127.0.0.1" {
		t.Errorf("loopback bad xff: %q", got)
	}
	// Cloudflare 链形态：XFF=真实IP, 边缘IP，X-Real-IP=真实IP
	// （tls-bridge 以 CF-Connecting-IP 还原后内层透传）→ 真实 IP，
	// 不得记边缘 IP。
	if got := mk("127.0.0.1:1234", "203.0.113.9, 172.68.1.1", "203.0.113.9"); got != "203.0.113.9" {
		t.Errorf("cf chain: %q", got)
	}
	// X-Real-IP 优先于可伪造的 XFF 首项。
	if got := mk("127.0.0.1:1234", "198.51.100.99, 172.68.1.1", "203.0.113.9"); got != "203.0.113.9" {
		t.Errorf("real-ip priority: %q", got)
	}
	// 内网对端（非 127）：走 get_client_ip 的可信分支取 XFF 首个合法 IP。
	if got := mk("10.1.2.3:80", "198.51.100.7", ""); got != "198.51.100.7" {
		t.Errorf("infra xff: %q", got)
	}
	// XFF 首项非法 → X-Real-IP。
	if got := mk("10.1.2.3:80", "bad-ip", "198.51.100.8"); got != "198.51.100.8" {
		t.Errorf("infra real-ip: %q", got)
	}
	// 无转发头 → 直连。
	if got := mk("10.1.2.3:80", "", ""); got != "10.1.2.3" {
		t.Errorf("infra direct: %q", got)
	}
}
