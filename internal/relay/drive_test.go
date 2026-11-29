package relay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// fakeTokens 是脚本化 TokenSource：按队列发令牌，记录失效/冷却调用。
type fakeTokens struct {
	mu         sync.Mutex
	queue      []string
	err        error
	unauth     []string
	cooldowns  []int
	tokenCalls int
}

func (f *fakeTokens) Token(_ string, _ bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenCalls++
	if f.err != nil {
		return "", f.err
	}
	if len(f.queue) == 0 {
		return "", nil
	}
	tok := f.queue[0]
	f.queue = f.queue[1:]
	return tok, nil
}

func (f *fakeTokens) EmailForToken(token string) string {
	if token == "" {
		return ""
	}
	return token + "@sa.example"
}

func (f *fakeTokens) NoteUnauthorized(_, token string) {
	f.mu.Lock()
	f.unauth = append(f.unauth, token)
	f.mu.Unlock()
}

func (f *fakeTokens) NoteCooldown(_ string, _ string, status int) {
	f.mu.Lock()
	f.cooldowns = append(f.cooldowns, status)
	f.mu.Unlock()
}

// driveStub 按 Authorization 令牌决定行为的上游桩。
type driveStub struct {
	srv     *httptest.Server
	hits    atomic.Int64
	byToken sync.Map // token -> hits
}

func newDriveStub(t *testing.T) *driveStub {
	t.Helper()
	ds := &driveStub{}
	data := stubBytes(stubTotal)
	ds.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ds.hits.Add(1)
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		c, _ := ds.byToken.LoadOrStore(token, &atomic.Int64{})
		c.(*atomic.Int64).Add(1)
		switch token {
		case "bad403":
			w.WriteHeader(403)
			return
		case "bad401":
			w.WriteHeader(401)
			return
		case "quota":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("<html>downloadquotaexceeded - try later</html>"))
			return
		}
		// good / 其余：range 桩行为
		w.Header().Set("Content-Type", "video/mp4")
		rg := r.Header.Get("Range")
		if rg == "" {
			w.Header().Set("Content-Length", "3670016")
			w.WriteHeader(200)
			_, _ = w.Write(data)
			return
		}
		start, end, ok := ParseRange(rg, int64(len(data)))
		if !ok {
			w.WriteHeader(416)
			return
		}
		w.Header().Set("Content-Range", "bytes "+itoa(start)+"-"+itoa(end)+"/3670016")
		w.WriteHeader(206)
		_, _ = w.Write(data[start : end+1])
	}))
	t.Cleanup(ds.srv.Close)
	return ds
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

func driveRelay(t *testing.T, ds *driveStub, tokens TokenSource, mutate func(*Config)) *Relay {
	t.Helper()
	cfg := Config{
		HotCacheEnabled:        false, // failover 测试不掺缓存
		HotCacheDir:            t.TempDir(),
		HotCachePartialEnabled: true,
		PrefetchFetchBytes:     SegmentSize,
		PrefetchConcurrency:    2,
		MountMaxConns:          8, MountKeepalive: 4,
		DriveMaxConns: 8, DriveKeepalive: 4,
		KeepaliveExpiry: 30000000000, ConnectTimeout: 5000000000,
		ReadTimeout: 30000000000, PoolTimeout: 10000000000,
		FinalURLCacheTTL: 120000000000,
		BreakerThreshold: 3, BreakerCooldown: 15000000000,
		SAFailoverMaxAttempts: 3,
		DefaultUA:             "test-ua",
		DriveUsercontentBase:  ds.srv.URL,
		DriveAPIBase:          ds.srv.URL,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return NewRelay(cfg, NewHotCache(cfg, nil), tokens)
}

func doDrive(t *testing.T, rl *Relay, args DriveArgs) (*httptest.ResponseRecorder, error) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/relay/drive", nil)
	rec := httptest.NewRecorder()
	err := rl.ServeDrive(context.Background(), rec, req, args)
	return rec, err
}

func TestDriveFailover403(t *testing.T) {
	ds := newDriveStub(t)
	ft := &fakeTokens{queue: []string{"bad403", "good"}}
	rl := driveRelay(t, ds, ft, nil)
	rec, err := doDrive(t, rl, DriveArgs{DriveID: "d1", FileID: "f1", MediaType: "video/mp4", RotateOnQuota: true})
	if err != nil {
		t.Fatalf("failover: %v", err)
	}
	if rec.Code != 200 || rec.Body.Len() != stubTotal {
		t.Fatalf("status/len = %d/%d", rec.Code, rec.Body.Len())
	}
	if len(ft.cooldowns) != 1 || ft.cooldowns[0] != 403 {
		t.Errorf("cooldowns = %v, want [403]", ft.cooldowns)
	}
}

func TestDriveFailover401(t *testing.T) {
	ds := newDriveStub(t)
	ft := &fakeTokens{queue: []string{"bad401", "good"}}
	rl := driveRelay(t, ds, ft, nil)
	_, err := doDrive(t, rl, DriveArgs{DriveID: "d1", FileID: "f1", MediaType: "video/mp4", RotateOnQuota: true})
	if err != nil {
		t.Fatalf("failover401: %v", err)
	}
	if len(ft.unauth) != 1 || ft.unauth[0] != "bad401" {
		t.Errorf("unauth = %v", ft.unauth)
	}
	if len(ft.cooldowns) != 0 {
		t.Errorf("401 must not note cooldown, got %v", ft.cooldowns)
	}
}

func TestDriveFailoverExhausted(t *testing.T) {
	ds := newDriveStub(t)
	ft := &fakeTokens{queue: []string{"bad403", "bad403", "bad403"}}
	rl := driveRelay(t, ds, ft, nil)
	_, err := doDrive(t, rl, DriveArgs{DriveID: "d1", FileID: "f1", MediaType: "video/mp4", MaxAttempts: 2, RotateOnQuota: true})
	assertRelayError(t, err, 403, "源站返回 403")
	// 第 1 次失败记冷却、第 2 次（末次）原样抛、不记。
	if len(ft.cooldowns) != 1 {
		t.Errorf("cooldowns = %v, want exactly 1", ft.cooldowns)
	}
}

func TestDriveQuotaRotation(t *testing.T) {
	ds := newDriveStub(t)
	ft := &fakeTokens{queue: []string{"quota", "good"}}
	rl := driveRelay(t, ds, ft, nil)
	rec, err := doDrive(t, rl, DriveArgs{DriveID: "d1", FileID: "f1", MediaType: "video/mp4", RotateOnQuota: true})
	if err != nil {
		t.Fatalf("quota rotate: %v", err)
	}
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if len(ft.cooldowns) != 1 || ft.cooldowns[0] != 429 {
		t.Errorf("quota cooldowns = %v, want [429]", ft.cooldowns)
	}
}

func TestDriveQuotaNoRotate(t *testing.T) {
	ds := newDriveStub(t)
	ft := &fakeTokens{queue: []string{"quota", "good"}}
	rl := driveRelay(t, ds, ft, nil)
	_, err := doDrive(t, rl, DriveArgs{DriveID: "d1", FileID: "f1", MediaType: "video/mp4", RotateOnQuota: false})
	var qe *QuotaPageError
	if !errors.As(err, &qe) {
		t.Fatalf("want QuotaPageError, got %v", err)
	}
	if len(ft.cooldowns) != 0 {
		t.Errorf("no-rotate quota must not note cooldown: %v", ft.cooldowns)
	}
}

func TestDriveCredentialFailure(t *testing.T) {
	ds := newDriveStub(t)
	ft := &fakeTokens{err: errors.New("no SA available")}
	rl := driveRelay(t, ds, ft, nil)
	_, err := doDrive(t, rl, DriveArgs{DriveID: "d1", FileID: "f1", MediaType: "video/mp4"})
	assertRelayError(t, err, 503, "Drive 凭据不可用")
}

func TestDriveBYOSSingleAttempt(t *testing.T) {
	ds := newDriveStub(t)
	ft := &fakeTokens{err: errors.New("must not be called")}
	rl := driveRelay(t, ds, ft, nil)
	_, err := doDrive(t, rl, DriveArgs{
		DriveID: "d1", FileID: "f1", MediaType: "video/mp4", AccessToken: "bad403",
	})
	assertRelayError(t, err, 403, "源站返回 403")
	if ft.tokenCalls != 0 {
		t.Error("BYOS must not consult TokenSource")
	}
	c, _ := ds.byToken.Load("bad403")
	if c.(*atomic.Int64).Load() != 1 {
		t.Error("BYOS must try exactly once")
	}
}

func TestDrive404NoFailover(t *testing.T) {
	// 404 不换号：上游对 good 令牌也回 404 时一次就抛。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
	}))
	defer srv.Close()
	ds := &driveStub{srv: srv}
	ft := &fakeTokens{queue: []string{"good", "good", "good"}}
	rl := driveRelay(t, ds, ft, nil)
	_, err := doDrive(t, rl, DriveArgs{DriveID: "d1", FileID: "f1", MediaType: "video/mp4"})
	assertRelayError(t, err, 404, "源站返回 404")
	if ft.tokenCalls != 1 {
		t.Errorf("404 must not fail over, token calls = %d", ft.tokenCalls)
	}
}

func TestFinalURLCache(t *testing.T) {
	var apiHits, finalHits atomic.Int64
	var finalAuth atomic.Value
	final := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		finalHits.Add(1)
		finalAuth.Store(r.Header.Get("Authorization"))
		if r.URL.Query().Get("dead") == "1" {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("final-bytes"))
	}))
	defer final.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		w.Header().Set("Location", final.URL+"/file?sig=x")
		w.WriteHeader(302)
	}))
	defer api.Close()

	ds := &driveStub{srv: api}
	ft := &fakeTokens{queue: []string{"good", "good", "good", "good", "good", "good"}}
	rl := driveRelay(t, ds, ft, func(c *Config) {
		c.DriveUsercontentBase = api.URL
		c.DriveAPIBase = api.URL
		c.MediaURLAllowlist = []string{"127.0.0.1"}
	})
	args := DriveArgs{DriveID: "d1", FileID: "f1", MediaType: "video/mp4", RotateOnQuota: true}

	rec, err := doDrive(t, rl, args)
	if err != nil || rec.Body.String() != "final-bytes" {
		t.Fatalf("first: err=%v body=%q", err, rec.Body.String())
	}
	if apiHits.Load() != 1 || finalHits.Load() != 1 {
		t.Fatalf("hits api=%d final=%d", apiHits.Load(), finalHits.Load())
	}
	// 第二次：直打缓存终点（API 不再被问），且不带 Authorization。
	rec, err = doDrive(t, rl, args)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if apiHits.Load() != 1 {
		t.Error("second request should skip the API redirect")
	}
	if got := finalAuth.Load(); got != "" {
		t.Errorf("cached-final request carried Authorization: %v", got)
	}
	_ = rec
	_ = final
}

func TestDriveBreakerOpens(t *testing.T) {
	ds := newDriveStub(t)
	ft := &fakeTokens{queue: []string{"good", "good", "good", "good"}}
	rl := driveRelay(t, ds, ft, func(c *Config) {
		c.BreakerThreshold = 2
	})
	// 上游不可达：把 API 基址指向死端口。
	rl.cfg.DriveAPIBase = "http://127.0.0.1:1"
	rl.cfg.DriveUsercontentBase = "http://127.0.0.1:1"
	args := DriveArgs{DriveID: "d1", FileID: "f1", MediaType: "video/mp4"}
	_, err := doDrive(t, rl, args)
	assertRelayError(t, err, 502, "源站不可达")
	if rl.breaker.open() {
		t.Fatal("breaker should still be closed after 1 failure (threshold 2)")
	}
	_, err = doDrive(t, rl, args)
	assertRelayError(t, err, 502, "源站不可达")
	if !rl.breaker.open() {
		t.Fatal("breaker should be open after 2 transport failures")
	}
}

func TestDriveURLBuilders(t *testing.T) {
	cfg := Config{
		DriveUsercontentBase: "https://drive.usercontent.google.com",
		DriveAPIBase:         "https://www.googleapis.com",
	}
	u := cfg.DriveUsercontentDownloadURL("FILEID")
	if u != "https://drive.usercontent.google.com/download?id=FILEID&export=download&confirm=t" {
		t.Errorf("usercontent url = %s", u)
	}
	m := cfg.DriveAPIMediaURL(u)
	if m != "https://www.googleapis.com/drive/v3/files/FILEID?alt=media&supportsAllDrives=true" {
		t.Errorf("api media url = %s", m)
	}
	legacy := cfg.DriveAPIMediaURL("https://drive.google.com/uc?id=FILEID&export=download")
	if legacy != "https://www.googleapis.com/drive/v3/files/FILEID?alt=media" {
		t.Errorf("legacy uc url = %s", legacy)
	}
	other := cfg.DriveAPIMediaURL("https://example.com/x?id=FILEID")
	if other != "https://example.com/x?id=FILEID" {
		t.Errorf("unrelated url changed: %s", other)
	}
}
