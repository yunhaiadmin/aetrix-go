package biz

// 网页播放器客户端失败上报（POST /api/user/player/client-error）单测：
// 鉴权（头 / body.token / 无凭证 / 禁用 / 伪造）、合法上报 204 与结构化
// slog 日志字段、白名单 + 截断 + 日志注入清洗、限流 429 + Retry-After。
// 需要登录态校验的用例走 MB_TEST_DATABASE_URL 门控（与仓内真库用例同
// harness，CI 逐包独立库）；纯鉴权/方法/请求体形状用例不依赖数据库
// （不触库的用例用内存里的最小 Server，带校验器但不带连接池）。

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

const (
	playerErrTestSecret = "player-client-error-test-secret"
	playerErrTestPath   = "/api/user/player/client-error"
)

func playerErrTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `
		DROP TABLE IF EXISTS revoked_jwt, revoked_token_families, web_users CASCADE;
		CREATE TABLE web_users (
			id bigint PRIMARY KEY,
			username varchar(50) NOT NULL,
			is_active boolean, is_staff boolean, admin_role varchar(20),
			token_version bigint NOT NULL DEFAULT 0,
			telegram_id bigint, tg_notify_seek boolean NOT NULL DEFAULT true);
		CREATE TABLE revoked_jwt (jti varchar(64) PRIMARY KEY);
		CREATE TABLE revoked_token_families (fid text PRIMARY KEY);
		INSERT INTO web_users (id, username, is_active, is_staff, token_version) VALUES
			(1, 'u1', true, false, 0),
			(2, 'u2', true, false, 0),
			(3, 'u3', false, false, 0);
	`)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	return pool
}

// playerErrTestServer 装配真实 biz Server（New）并挂一个逐条收集的 JSON 日志
// （LevelDebug：任何级别的日志行都会落进 buf，顺手断言「只打了一条 Warn」）。
func playerErrTestServer(t *testing.T, pool *pgxpool.Pool) (*Server, func() []map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	s := New(pool, logger, playerErrTestSecret)
	readLogs := func() []map[string]any {
		out := []map[string]any{}
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err == nil {
				out = append(out, m)
			}
		}
		return out
	}
	return s, readLogs
}

// playerErrNoDBServer 是只带 JWT 校验器与限流器的最小 Server（不接库）：
// 只覆盖「鉴权/请求体形状」阶段就结束的路径，不会走到 userByID。
func playerErrNoDBServer() *Server {
	secret := []byte("player-client-error-no-db-secret")
	s := &Server{
		log:        slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		secret:     secret,
		limiter:    webauth.NewSlidingLimiter(),
		revokedJTI: newRevokedSet(),
		revokedFam: newRevokedSet(),
	}
	s.validator = &webauth.Validator{
		Secret:     secret,
		Log:        s.log,
		RevokedJTI: s.revokedJTI,
		RevokedFam: s.revokedFam,
	}
	return s
}

func playerErrToken(uid int64) string {
	return webauth.CreateAccessToken([]byte(playerErrTestSecret), uid, nil, 0, "", 120)
}

// postPlayerClientError 走完整 Handler()（含路由挂载与全局横切）发一条上报。
func postPlayerClientError(t *testing.T, s *Server, body string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", playerErrTestPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "TestUA/1.0 (iPhone; iOS 18)")
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestPlayerClientErrorRouteRequiresAuthWithoutDB(t *testing.T) {
	// 无凭证 → 401（不触库）；顺带钉住路由已挂载、非 GET 方法口径。
	s := playerErrNoDBServer()

	rec := postPlayerClientError(t, s, `{"pipeline":"remux","event":"remux_fallback","reason":"x"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no credential status = %d, want 401", rec.Code)
	}

	// 只有 body.token 但为空白 → 401
	rec = postPlayerClientError(t, s, `{"pipeline":"remux","event":"media_error","token":"  "}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("blank body token status = %d, want 401", rec.Code)
	}

	// 伪造 JWT（签名不对）→ 401
	rec = postPlayerClientError(t, s, `{"pipeline":"remux","event":"media_error","token":"forged.token.value"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("forged token status = %d, want 401", rec.Code)
	}

	// 方法不许 → 405 + Allow
	req := httptest.NewRequest("GET", playerErrTestPath, nil)
	mrec := httptest.NewRecorder()
	s.Handler().ServeHTTP(mrec, req)
	if mrec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", mrec.Code)
	}
	if allow := mrec.Header().Get("Allow"); allow != "POST" {
		t.Fatalf("Allow = %q, want POST", allow)
	}
}

func TestPlayerClientErrorBodyShapeWithoutDB(t *testing.T) {
	// 请求体形状（非 JSON / 非对象 / 尾随垃圾 / 超长 / 空体）在鉴权前被拦成 400。
	s := playerErrNoDBServer()
	for name, body := range map[string]string{
		"empty":     ``,
		"not json":  `not-json`,
		"array":     `[1,2,3]`,
		"null":      `null`,
		"trailing":  `{"pipeline":"remux"} {"x":1}`,
		"too large": `{"pipeline":"remux","event":"media_error","reason":"` + strings.Repeat("a", playerErrMaxBodyBytes) + `"}`,
	} {
		rec := postPlayerClientError(t, s, body, nil)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, rec.Code)
		}
	}
}

func TestPlayerClientErrorValidHeaderAuthLogsStructuredLine(t *testing.T) {
	pool := playerErrTestPool(t)
	s, readLogs := playerErrTestServer(t, pool)

	body := `{"itemId":"421577","mediaSourceId":"ms-9","pipeline":"remux","event":"remux_fallback",` +
		`"reason":"起播超时（30s）","elapsedMs":30012,"appVersion":"abc123def","extra":"ignored-field"}`
	rec := postPlayerClientError(t, s, body, http.Header{
		"Authorization": []string{"Bearer " + playerErrToken(1)},
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204（body=%s）", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("204 must have empty body, got %q", rec.Body.String())
	}

	logs := readLogs()
	if len(logs) != 1 {
		t.Fatalf("expected exactly 1 log line, got %d: %v", len(logs), logs)
	}
	m := logs[0]
	if m["msg"] != playerErrLogMessage {
		t.Fatalf("msg = %v, want %s", m["msg"], playerErrLogMessage)
	}
	if m["level"] != "WARN" {
		t.Errorf("level = %v, want WARN", m["level"])
	}
	want := map[string]any{
		"user_id":         float64(1),
		"item_id":         "421577",
		"media_source_id": "ms-9",
		"pipeline":        "remux",
		"event":           "remux_fallback",
		"reason":          "起播超时（30s）",
		"elapsed_ms":      float64(30012),
		"ua":              "TestUA/1.0 (iPhone; iOS 18)",
		"app_version":     "abc123def",
		"ip":              "192.0.2.1",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("log field %s = %#v, want %#v", k, m[k], v)
		}
	}
	if _, ok := m["extra"]; ok {
		t.Errorf("unknown field leaked into log: %v", m["extra"])
	}
	if _, ok := m["token"]; ok {
		t.Errorf("token must never be logged")
	}
}

func TestPlayerClientErrorBeaconBodyTokenAuth(t *testing.T) {
	pool := playerErrTestPool(t)
	s, readLogs := playerErrTestServer(t, pool)

	// sendBeacon 路：无 Authorization 头，body.token 带门户 access JWT。
	tok := playerErrToken(2)
	body := `{"token":"` + tok + `","itemId":"88","pipeline":"softdecode",` +
		`"event":"media_error","reason":"解封装失败","elapsedMs":1200}`
	rec := postPlayerClientError(t, s, body, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("beacon token status = %d, want 204（body=%s）", rec.Code, rec.Body.String())
	}
	logs := readLogs()
	if len(logs) != 1 || logs[0]["msg"] != playerErrLogMessage {
		t.Fatalf("logs = %v", logs)
	}
	if logs[0]["user_id"] != float64(2) {
		t.Errorf("user_id = %v, want 2", logs[0]["user_id"])
	}
	raw, _ := json.Marshal(logs[0])
	if strings.Contains(string(raw), tok) {
		t.Errorf("token leaked into raw log: %s", raw)
	}

	// 被禁用的用户（id=3, is_active=false）→ 403
	body3 := `{"token":"` + playerErrToken(3) + `","pipeline":"native","event":"start_timeout"}`
	rec3 := postPlayerClientError(t, s, body3, nil)
	if rec3.Code != http.StatusForbidden {
		t.Fatalf("inactive user status = %d, want 403", rec3.Code)
	}
	// 403 不应产生日志
	if got := readLogs(); len(got) != 1 {
		t.Fatalf("inactive user must not log, got %v", got)
	}
}

func TestPlayerClientErrorWhitelistTruncationAndSanitize(t *testing.T) {
	pool := playerErrTestPool(t)
	s, readLogs := playerErrTestServer(t, pool)

	longID := strings.Repeat("i", 200)
	longReason := "第一行\n伪造日志行\t\u2028" + strings.Repeat("长", 400)
	longApp := strings.Repeat("v", 100)
	body, _ := json.Marshal(map[string]any{
		"itemId":        longID,
		"mediaSourceId": 12345, // 数字字面按文本收
		"pipeline":      "audio_transcode",
		"event":         "wasm_load_fail",
		"reason":        longReason,
		"elapsedMs":     -5,
		"appVersion":    longApp,
		"ua":            "ClientSuppliedUA/9.9 " + strings.Repeat("u", 300),
		"token":         playerErrToken(1),
		"evil":          map[string]any{"a": 1},
	})
	rec := postPlayerClientError(t, s, string(body), http.Header{
		"Authorization": []string{"Bearer " + playerErrToken(1)},
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204（body=%s）", rec.Code, rec.Body.String())
	}
	logs := readLogs()
	if len(logs) != 1 {
		t.Fatalf("logs = %v", logs)
	}
	m := logs[0]
	if got := len([]rune(m["item_id"].(string))); got != playerErrMaxIDRunes {
		t.Errorf("item_id runes = %d, want %d", got, playerErrMaxIDRunes)
	}
	if m["media_source_id"] != "12345" {
		t.Errorf("numeric mediaSourceId = %v, want \"12345\"", m["media_source_id"])
	}
	if got := len([]rune(m["reason"].(string))); got != playerErrMaxReasonRunes {
		t.Errorf("reason runes = %d, want %d", got, playerErrMaxReasonRunes)
	}
	if strings.ContainsAny(m["reason"].(string), "\n\r\t\u2028") {
		t.Errorf("reason still carries control chars: %q", m["reason"])
	}
	if !strings.HasPrefix(m["reason"].(string), "第一行 伪造日志行") {
		t.Errorf("reason prefix = %q", m["reason"])
	}
	if m["elapsed_ms"] != float64(0) {
		t.Errorf("negative elapsed_ms clamp = %v, want 0", m["elapsed_ms"])
	}
	if got := len([]rune(m["app_version"].(string))); got != playerErrMaxAppVerRunes {
		t.Errorf("app_version runes = %d, want %d", got, playerErrMaxAppVerRunes)
	}
	// ua 优先服务端请求头，客户端超长 ua 不入日志
	if m["ua"] != "TestUA/1.0 (iPhone; iOS 18)" {
		t.Errorf("ua = %q, want server header", m["ua"])
	}
	if _, ok := m["evil"]; ok {
		t.Errorf("non-whitelisted field leaked")
	}

	// 超大 elapsedMs 夹到 1h；缺省 ua 头时回落 body.ua 并截断
	s2, readLogs2 := playerErrTestServer(t, pool)
	body2 := `{"pipeline":"native","event":"stall_timeout","elapsedMs":999999999,"ua":"` + strings.Repeat("b", 300) + `","token":"` + playerErrToken(1) + `"}`
	req := httptest.NewRequest("POST", playerErrTestPath, strings.NewReader(body2))
	req.Header.Set("Content-Type", "application/json")
	// 注意：httptest.NewRequest 默认带 Go-http-client UA，这里显式清空才走到 body.ua 回落
	req.Header.Set("User-Agent", "")
	rec2 := httptest.NewRecorder()
	s2.Handler().ServeHTTP(rec2, req)
	if rec2.Code != http.StatusNoContent {
		t.Fatalf("clamp status = %d, want 204", rec2.Code)
	}
	logs2 := readLogs2()
	if len(logs2) != 1 {
		t.Fatalf("logs2 = %v", logs2)
	}
	if logs2[0]["elapsed_ms"] != float64(playerErrMaxElapsedMs) {
		t.Errorf("elapsed_ms clamp = %v, want %d", logs2[0]["elapsed_ms"], playerErrMaxElapsedMs)
	}
	if got := len([]rune(logs2[0]["ua"].(string))); got != playerErrMaxUARunes {
		t.Errorf("body ua runes = %d, want %d", got, playerErrMaxUARunes)
	}
}

func TestPlayerClientErrorRejectsInvalidWhitelistedFields(t *testing.T) {
	pool := playerErrTestPool(t)
	s, readLogs := playerErrTestServer(t, pool)
	auth := http.Header{"Authorization": []string{"Bearer " + playerErrToken(1)}}

	cases := map[string]string{
		"bad pipeline":        `{"pipeline":"transcode","event":"media_error"}`,
		"missing pipeline":    `{"event":"media_error"}`,
		"bad event":           `{"pipeline":"remux","event":"oops"}`,
		"missing event":       `{"pipeline":"remux"}`,
		"non-string pipeline": `{"pipeline":3,"event":"media_error"}`,
		"non-string reason":   `{"pipeline":"remux","event":"media_error","reason":{"a":1}}`,
		"non-string itemId":   `{"pipeline":"remux","event":"media_error","itemId":["x"]}`,
		"string elapsedMs":    `{"pipeline":"remux","event":"media_error","elapsedMs":"12"}`,
	}
	for name, body := range cases {
		rec := postPlayerClientError(t, s, body, auth)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, rec.Code)
		}
	}
	if logs := readLogs(); len(logs) != 0 {
		t.Fatalf("invalid requests must not log, got %v", logs)
	}
}

func TestPlayerClientErrorRateLimitPerUser(t *testing.T) {
	pool := playerErrTestPool(t)
	s, _ := playerErrTestServer(t, pool)
	auth := http.Header{"Authorization": []string{"Bearer " + playerErrToken(1)}}
	body := `{"pipeline":"remux","event":"remux_fallback","reason":"限流测试"}`

	for i := 0; i < playerErrRatePerUser; i++ {
		rec := postPlayerClientError(t, s, body, auth)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("request #%d status = %d, want 204", i+1, rec.Code)
		}
	}
	rec := postPlayerClientError(t, s, body, auth)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over-limit status = %d, want 429", rec.Code)
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" || ra == "0" {
		t.Errorf("Retry-After = %q, want positive seconds", ra)
	}
}

func TestPlayerClientErrorRateLimitPerIP(t *testing.T) {
	pool := playerErrTestPool(t)
	s, readLogs := playerErrTestServer(t, pool)

	// 先把测试请求来源 IP（httptest 默认 192.0.2.1）的 IP 桶用别的用户号
	// 占满 30 条（用户号 1000+ 不在库里，只走内部限流函数，不落日志）。
	for i := 0; i < playerErrRatePerIP; i++ {
		if ok, _ := s.playerErrRateAllow(1000+int64(i), "192.0.2.1"); !ok {
			t.Fatalf("ip bucket rejected early at #%d", i+1)
		}
	}
	// 真实用户 1 的用户桶是空的，但同 IP 桶已满 → 429 + Retry-After。
	auth := http.Header{"Authorization": []string{"Bearer " + playerErrToken(1)}}
	rec := postPlayerClientError(t, s, `{"pipeline":"remux","event":"media_error","reason":"同 IP 限流"}`, auth)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("ip bucket over-limit status = %d, want 429", rec.Code)
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" || ra == "0" {
		t.Errorf("Retry-After = %q, want positive seconds", ra)
	}
	if logs := readLogs(); len(logs) != 0 {
		t.Fatalf("rate-limited request must not log, got %v", logs)
	}

	// 另一个 IP（内部口径）不受影响。
	if ok, retry := s.playerErrRateAllow(1, "203.0.113.7"); !ok || retry != 0 {
		t.Fatalf("different ip allow = (%v,%d), want (true,0)", ok, retry)
	}
}
