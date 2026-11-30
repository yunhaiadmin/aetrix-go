package driveauth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock 是可推进的注入时钟（Now 基准）。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// testPool 建一个确定性 Pool：RandFloat=0（抖动取下限）、
// RandIntN=0（轮换步长恒 1）、冷却基数 600/抖动 300。
func testPool(saDir string, clock *fakeClock) *Pool {
	cfg := Config{
		SADir:             saDir,
		RcloneConf:        filepath.Join(saDir, "no-such-rclone.conf"),
		FallbackSADir:     filepath.Join(saDir, "no-such-fallback"),
		TokenURL:          tokenURLDefault,
		CooldownBaseSec:   600,
		CooldownJitterSec: 300,
		RandFloat:         func() float64 { return 0 },
		RandIntN:          func(n int) int { return 0 },
	}
	if clock != nil {
		cfg.Now = clock.Now
	}
	return New(cfg)
}

// writeSA 在 dir 下写一个 SA JSON 文件（私钥可为空占位——发现/选号
// 只要求 client_email 与 private_key 非空）。
func writeSA(t *testing.T, dir, name, email string) {
	t.Helper()
	body := fmt.Sprintf(`{"client_email": %q, "private_key": "placeholder", "private_key_id": "kid-%s"}`, email, name)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoveryAndAllSAs(t *testing.T) {
	dir := t.TempDir()
	writeSA(t, dir, "b.json", "b@sa.example")
	writeSA(t, dir, "a.json", "a@sa.example")
	writeSA(t, dir, "dup.json", "a@sa.example") // 同邮箱重复 → 去重
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sa")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSA(t, sub, "c.json", "c@sa.example")

	p := testPool(dir, nil)
	files := p.DiscoverSAFiles()
	if len(files) != 5 { // a, b, dup, broken + sa/c
		t.Fatalf("files = %v", files)
	}
	sas := p.AllSAs()
	if len(sas) != 3 {
		t.Fatalf("AllSAs = %d, want 3 (dedupe by email)", len(sas))
	}
	if p.SACount() != 5 {
		t.Fatalf("SACount = %d", p.SACount())
	}
}

func TestTokenCacheBoundaries(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	p := testPool(t.TempDir(), clock)
	if !p.StoreToken("a@sa.example", "tok-a", 3300) {
		t.Fatal("StoreToken failed")
	}
	if tok, ok := p.GetCachedToken("a@sa.example", 120); !ok || tok != "tok-a" {
		t.Fatalf("get = %q %v", tok, ok)
	}
	clock.Advance(3179 * time.Second) // 剩余 121s > 120 → 命中
	if _, ok := p.GetCachedToken("a@sa.example", 120); !ok {
		t.Fatal("should hit with 121s remaining")
	}
	clock.Advance(1 * time.Second) // 剩余恰 120s → now+120 !< expire → 未命中
	if _, ok := p.GetCachedToken("a@sa.example", 120); ok {
		t.Fatal("should miss with exactly 120s remaining")
	}
	if p.EmailForToken("tok-a") != "a@sa.example" {
		t.Fatal("EmailForToken mismatch")
	}
	if !p.InvalidateTokenByValue("tok-a") {
		t.Fatal("InvalidateTokenByValue failed")
	}
	if p.EmailForToken("tok-a") != "" {
		t.Fatal("token still resolvable after invalidate")
	}
	if p.InvalidateTokenByValue("tok-a") {
		t.Fatal("second invalidate should be false")
	}
	p.StoreToken("a@sa.example", "tok-b", 3300)
	if !p.InvalidateTokenByEmail("a@sa.example") || p.InvalidateTokenByEmail("a@sa.example") {
		t.Fatal("InvalidateTokenByEmail semantics wrong")
	}
	if p.StoreToken("", "x", 10) || p.StoreToken("a@sa.example", "", 10) || p.StoreToken("a@sa.example", "x", 0) {
		t.Fatal("StoreToken accepted invalid input")
	}
}

func TestQuotaFailureTable(t *testing.T) {
	i403, i429, i500 := 403, 429, 500
	cases := []struct {
		status *int
		detail string
		want   bool
	}{
		{&i429, "", true},
		{&i429, "anything", true},
		{&i403, "", true}, // 无文本可查的 403 按可换号失败
		{&i403, "userRateLimitExceeded", true},
		{&i403, "some downloadQuotaExceeded error", true},
		{&i403, "insufficientFilePermissions", false},
		{&i500, "", false},
		{&i500, "quotaExceeded", true}, // 文本命中优先于状态
		{nil, "", false},
	}
	for i, c := range cases {
		if got := IsQuotaFailure(c.status, c.detail); got != c.want {
			t.Fatalf("case %d: IsQuotaFailure = %v, want %v", i, got, c.want)
		}
	}
}

func TestCooldownPickAndFallback(t *testing.T) {
	dir := t.TempDir()
	writeSA(t, dir, "1.json", "a@sa.example")
	writeSA(t, dir, "2.json", "b@sa.example")
	writeSA(t, dir, "3.json", "c@sa.example")
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	p := testPool(dir, clock)

	st := 403
	if !p.NoteCooldown("b@sa.example", &st, "userRateLimitExceeded") {
		t.Fatal("NoteCooldown should register")
	}
	if p.NoteCooldown("b@sa.example", &st, "insufficientFilePermissions") {
		t.Fatal("non-quota failure must not register cooldown")
	}
	if !p.InCooldown("b@sa.example") {
		t.Fatal("b should be cooling")
	}
	// b、c 冷却时，无论轮换起点在哪都只能选到 a。
	p.NoteCooldown("c@sa.example", &st, "")
	for i := 0; i < 3; i++ {
		if sa := p.pickSA(); sa == nil || sa.ClientEmail != "a@sa.example" {
			t.Fatalf("pick = %v, want a", sa)
		}
	}
	// 全部冷却 → 回落第一个可用 SA（不许无号可用）。
	p.NoteCooldown("a@sa.example", &st, "")
	if sa := p.pickSA(); sa == nil {
		t.Fatal("all-cooling fallback returned nil")
	}
	// 冷却到期（600s 基数 + 0 抖动）后恢复可选。
	clock.Advance(601 * time.Second)
	if p.InCooldown("a@sa.example") {
		t.Fatal("cooldown should have expired")
	}
}

func TestAffinityStickinessAndCooldownBreak(t *testing.T) {
	dir := t.TempDir()
	writeSA(t, dir, "1.json", "a@sa.example")
	writeSA(t, dir, "2.json", "b@sa.example")
	writeSA(t, dir, "3.json", "c@sa.example")
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	p := testPool(dir, clock)

	first := p.affinityPick("file-xyz")
	if first == nil {
		t.Fatal("affinity pick nil")
	}
	for i := 0; i < 3; i++ {
		if sa := p.affinityPick("file-xyz"); sa == nil || sa.ClientEmail != first.ClientEmail {
			t.Fatalf("affinity not sticky: %v vs %v", sa, first)
		}
	}
	st := 429
	p.NoteCooldown(first.ClientEmail, &st, "")
	if sa := p.affinityPick("file-xyz"); sa == nil || sa.ClientEmail == first.ClientEmail {
		t.Fatalf("cooled affinity SA still picked: %v", sa)
	}
	// 亲和过期（TTL 90+0）后重新选号。
	clock.Advance(91 * time.Second)
	if sa := p.affinityPick("file-xyz"); sa == nil {
		t.Fatal("affinity pick after TTL expiry returned nil")
	}
}

func TestRotationStartSequence(t *testing.T) {
	p := testPool(t.TempDir(), nil)
	want := []int{0, 1, 2, 0, 1, 2}
	for i, w := range want {
		if got := p.RotationStart(3); got != w {
			t.Fatalf("step %d: RotationStart = %d, want %d", i, got, w)
		}
	}
}

// rsaSA 生成带真实 RSA 私钥的 SA（铸币测试用）。
func rsaSA(t *testing.T, email string) SA {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemText := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	return SA{ClientEmail: email, PrivateKey: pemText, PrivateKeyID: "kid"}
}

// tokenEndpoint 是假 OAuth 端点：计数并按序发 token。
func tokenEndpoint(calls *atomic.Int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"access_token": "tok-%d", "expires_in": 3600}`, n)
	}))
}

func TestMintBearerFlowAndPremint(t *testing.T) {
	var calls atomic.Int64
	srv := tokenEndpoint(&calls)
	defer srv.Close()

	dir := t.TempDir()
	sa := rsaSA(t, "mint@sa.example")
	body := fmt.Sprintf(`{"client_email": %q, "private_key": %q, "private_key_id": "kid"}`, sa.ClientEmail, sa.PrivateKey)
	if err := os.WriteFile(filepath.Join(dir, "sa.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		SADir:             dir,
		RcloneConf:        filepath.Join(dir, "none.conf"),
		FallbackSADir:     filepath.Join(dir, "none"),
		TokenURL:          srv.URL,
		CooldownBaseSec:   600,
		CooldownJitterSec: 300,
		RandFloat:         func() float64 { return 0 },
		RandIntN:          func(n int) int { return 0 },
	}
	p := New(cfg)
	ctx := context.Background()

	tok := p.GetBearerToken(ctx, "file-1")
	if tok != "tok-1" || calls.Load() != 1 {
		t.Fatalf("first bearer = %q calls=%d", tok, calls.Load())
	}
	// 缓存命中：不再打端点。
	if tok := p.GetBearerToken(ctx, "file-2"); tok != "tok-1" || calls.Load() != 1 {
		t.Fatalf("cached bearer = %q calls=%d", tok, calls.Load())
	}
	// 401 按值失效后换新 token。
	if !p.NoteUnauthorized("https://drive.usercontent.google.com/download?id=x", "Bearer tok-1") {
		t.Fatal("NoteUnauthorized should invalidate")
	}
	if p.NoteUnauthorized("https://example.com/x", "Bearer tok-1") {
		t.Fatal("non-drive URL must not invalidate")
	}
	if tok := p.GetBearerToken(ctx, "file-1"); tok != "tok-2" || calls.Load() != 2 {
		t.Fatalf("refreshed bearer = %q calls=%d", tok, calls.Load())
	}
	if p.EmailForToken("tok-2") != "mint@sa.example" {
		t.Fatal("EmailForToken after refresh mismatch")
	}
	// Headers：Drive 域名带 Bearer，非 Drive 域名为空。
	h := p.Headers(ctx, "https://www.googleapis.com/drive/v3/files/x?alt=media", "")
	if h["Authorization"] != "Bearer tok-2" {
		t.Fatalf("Headers = %v", h)
	}
	if h := p.Headers(ctx, "https://example.com/x", ""); len(h) != 0 {
		t.Fatalf("non-drive Headers = %v", h)
	}
	// Premint：缓存已有效 → 全 ok 且不再打端点。
	res := p.Premint(ctx, 2, 0)
	if res.Total != 1 || res.OK != 1 || res.Failed != 0 || calls.Load() != 2 {
		t.Fatalf("premint = %+v calls=%d", res, calls.Load())
	}
	// 失效后 premint 重新铸币。
	p.InvalidateTokenByEmail("mint@sa.example")
	res = p.Premint(ctx, 2, 0)
	if res.OK != 1 || calls.Load() != 3 {
		t.Fatalf("premint after invalidate = %+v calls=%d", res, calls.Load())
	}
}

func TestAPIGetBehaviors(t *testing.T) {
	var flaky429, quota403 atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"files": []}`)
	})
	mux.HandleFunc("/401", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
	})
	mux.HandleFunc("/flaky429", func(w http.ResponseWriter, r *http.Request) {
		if flaky429.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(429)
			return
		}
		fmt.Fprint(w, `{"ok": true}`)
	})
	mux.HandleFunc("/quota403", func(w http.ResponseWriter, r *http.Request) {
		if quota403.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(403)
			fmt.Fprint(w, `{"error": {"errors": [{"reason": "userRateLimitExceeded"}]}}`)
			return
		}
		fmt.Fprint(w, `{"ok": true}`)
	})
	mux.HandleFunc("/perm403", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		fmt.Fprint(w, `{"error": {"errors": [{"reason": "insufficientFilePermissions"}]}}`)
	})
	mux.HandleFunc("/unknown403", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(403)
		fmt.Fprint(w, `garbage`)
	})
	mux.HandleFunc("/404", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	newPool := func() *Pool {
		return New(Config{
			SADir:     t.TempDir(),
			TokenURL:  tokenURLDefault,
			RandFloat: func() float64 { return 0 },
			RandIntN:  func(n int) int { return 0 },
		})
	}
	ctx := context.Background()

	data, retries, err := newPool().APIGet(ctx, "tok", srv.URL+"/ok", nil)
	if err != nil || retries != 0 || data["files"] == nil {
		t.Fatalf("/ok: %v %d %v", data, retries, err)
	}
	if _, _, err := newPool().APIGet(ctx, "tok", srv.URL+"/401", nil); err == nil {
		t.Fatal("/401 should error")
	} else {
		var pe *PermissionError
		if !errors.As(err, &pe) {
			t.Fatalf("/401 error type %T", err)
		}
	}
	data, retries, err = newPool().APIGet(ctx, "tok", srv.URL+"/flaky429", nil)
	if err != nil || retries != 1 || data["ok"] != true {
		t.Fatalf("/flaky429: %v %d %v", data, retries, err)
	}
	data, retries, err = newPool().APIGet(ctx, "tok", srv.URL+"/quota403", nil)
	if err != nil || retries != 1 || data["ok"] != true {
		t.Fatalf("/quota403: %v %d %v", data, retries, err)
	}
	_, retries, err = newPool().APIGet(ctx, "tok", srv.URL+"/perm403", nil)
	var se *StatusError
	if err == nil || retries != 0 || !errors.As(err, &se) || se.Status != 403 {
		t.Fatalf("/perm403: retries=%d err=%v", retries, err)
	}
	_, retries, err = newPool().APIGet(ctx, "tok", srv.URL+"/unknown403", nil)
	if err == nil || retries != unknown403MaxRetries || !errors.As(err, &se) {
		t.Fatalf("/unknown403: retries=%d err=%v", retries, err)
	}
	_, _, err = newPool().APIGet(ctx, "tok", srv.URL+"/404", map[string]string{"driveId": "drv-9"})
	var nfe *NotFoundError
	if err == nil || !errors.As(err, &nfe) || nfe.DriveID != "drv-9" {
		t.Fatalf("/404: err=%v", err)
	}
}
