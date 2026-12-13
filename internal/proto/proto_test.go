package proto

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

// 本文件的分桶向量由 Python hashlib 独立算出（与 cedar 侧 _bucket
// 同数学），钉死 Go 实现不漂移：
//   md5("go_proto:static:/System/Info")[:8] % 100 = 50
//   md5("go_proto:static:/System/Ping")[:8] % 100 = 70
//   md5("go_proto:static:1")[:8] % 100            = 65
//   md5("go_proto:reads:1")[:8] % 100             = 16
//   md5("go_proto:auth:42")[:8] % 100             = 64

func TestBucketVectors(t *testing.T) {
	if got := BucketForPath("/System/Info"); got != 50 {
		t.Fatalf("BucketForPath(/System/Info) = %d, want 50", got)
	}
	if got := BucketForPath("/System/Ping"); got != 70 {
		t.Fatalf("BucketForPath(/System/Ping) = %d, want 70", got)
	}
	if got := BucketForUser(SliceStatic, 1); got != 65 {
		t.Fatalf("BucketForUser(static,1) = %d, want 65", got)
	}
	if got := BucketForUser(SliceReads, 1); got != 16 {
		t.Fatalf("BucketForUser(reads,1) = %d, want 16", got)
	}
	if got := BucketForUser(SliceAuth, 42); got != 64 {
		t.Fatalf("BucketForUser(auth,42) = %d, want 64", got)
	}
}

func TestGrayAllows(t *testing.T) {
	off := GrayConfig{Enabled: false, Percent: 100, Allowlist: map[int64]bool{1: true}}
	if off.AllowsUser(SliceReads, 1) || off.AllowsPath("/System/Info") {
		t.Fatal("总开关关时一律不放行")
	}
	g := GrayConfig{Enabled: true, Percent: 0, Allowlist: map[int64]bool{7: true}}
	if !g.AllowsUser(SliceReads, 7) {
		t.Fatal("白名单命中应直接放行")
	}
	if g.AllowsUser(SliceReads, 1) { // 分桶 16 >= 0
		t.Fatal("percent=0 且不在白名单不应放行")
	}
	g.Percent = 17
	if !g.AllowsUser(SliceReads, 1) { // 分桶 16 < 17
		t.Fatal("分桶 16 < percent 17 应放行")
	}
	g.BySlice = map[Slice]int{SliceReads: 16}
	if g.AllowsUser(SliceReads, 1) { // 片键覆盖：16 < 16 为否
		t.Fatal("片键覆盖应优先于全局百分比")
	}
	p := GrayConfig{Enabled: true, Percent: 51}
	if !p.AllowsPath("/System/Info") { // 分桶 50 < 51
		t.Fatal("路径分桶 50 < 51 应放行")
	}
	p.Percent = 50
	if p.AllowsPath("/System/Info") {
		t.Fatal("路径分桶 50 < 50 为否")
	}
}

// newTestServer 建一个不连库的 Server：只测不触 DB 的静态面与
// 路由形状（触 DB 的端点由 tools/proto-parity 对拍覆盖）。
func newTestServer(t *testing.T) *Server {
	t.Helper()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return New(nil, cfg)
}

func doReq(s *Server, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func TestStaticEndpoints(t *testing.T) {
	s := newTestServer(t)
	cases := []struct {
		method, path, wantCT, wantBody string
	}{
		{"GET", "/emby/System/Ping", "text/plain; charset=utf-8", "Emby Server"},
		{"POST", "/System/Ping", "text/plain; charset=utf-8", "Emby Server"},
		{"GET", "/emby/system/ping", "text/plain; charset=utf-8", "Emby Server"},
		{"GET", "/System/Ping/", "text/plain; charset=utf-8", "Emby Server"}, // 去尾斜杠口径
		{"GET", "/emby", "application/json", `{"ProductName":"Emby Server","Version":"4.8.0.0","Id":"aetrix-emby-server"}`},
		{"GET", "/emby/branding/config", "application/json", `{"LoginDisclaimer":"","CustomCss":"","SplashscreenEnabled":false}`},
		{"GET", "/Branding/Configuration", "application/json", `{"LoginDisclaimer":"","CustomCss":"","SplashscreenEnabled":false}`},
		{"GET", "/Branding/Css", "text/css; charset=utf-8", ``},
		{"GET", "/emby/Branding/Css", "text/css; charset=utf-8", ``},
		{"GET", "/System/Ext/ServerDomains", "application/json", `[]`},
		{"GET", "/LiveTV/Channels", "application/json", `{"Items":[],"TotalRecordCount":0,"StartIndex":0}`},
		{"GET", "/Localization/Culture", "application/json", `[{"Name":"Chinese (Simplified)","TwoLetterISOLanguageName":"zh","ThreeLetterISOLanguageName":"chi"},{"Name":"English","TwoLetterISOLanguageName":"en","ThreeLetterISOLanguageName":"eng"}]`},
		{"GET", "/Localization/countries", "application/json", `[{"Name":"China","TwoLetterISOLanguageName":"cn","ThreeLetterISOLanguageName":"CHN"}]`},
		{"GET", "/Web/DefaultRoutingMap", "application/json", `{"Routes":[]}`},
		{"GET", "/MediaBackup/Status", "application/json", `{"Status":"Disabled"}`},
		{"GET", "/swagger.json", "application/json", `{"swagger":"2.0","info":{"title":"Emby","version":"4.8.0.0"},"paths":{}}`},
		{"GET", "/quickconnect/info", "application/json", `{"Available":false,"State":"Unavailable"}`},
		{"GET", "/Users/Public", "application/json", `[]`},
	}
	for _, c := range cases {
		rec := doReq(s, c.method, c.path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s: status = %d, want 200 (body %s)", c.method, c.path, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); ct != c.wantCT {
			t.Fatalf("%s %s: Content-Type = %q, want %q", c.method, c.path, ct, c.wantCT)
		}
		if body := rec.Body.String(); body != c.wantBody {
			t.Fatalf("%s %s: body = %s, want %s", c.method, c.path, body, c.wantBody)
		}
	}
}

func TestRouteShapes(t *testing.T) {
	s := newTestServer(t)
	// 未知路径 → FastAPI 形状 404。
	rec := doReq(s, "GET", "/No/Such/Path")
	if rec.Code != http.StatusNotFound || rec.Body.String() != `{"detail":"Not Found"}` {
		t.Fatalf("404 shape: %d %s", rec.Code, rec.Body.String())
	}
	// 方法不允许 → FastAPI 形状 405。
	rec = doReq(s, "POST", "/System/Info")
	if rec.Code != http.StatusMethodNotAllowed || rec.Body.String() != `{"detail":"Method Not Allowed"}` {
		t.Fatalf("405 shape: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(s, "DELETE", "/emby/System/Ping")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE ping: %d, want 405", rec.Code)
	}
	// DV-37：HEAD 对全部 GET 路由回 405（FastAPI 0.162/Starlette
	// 1.10 口径）——静态面、GET+POST 混合面、登录面、流面各取代表，
	// 方法检查先于鉴权，无凭据亦 405。
	for _, p := range []string{
		"/System/Info", "/emby/System/Ping", "/Users/AuthenticateByName",
		"/Users/Me", "/Users/2/Policy", "/Items/x/IntroMarkers",
		"/DisplayPreferences/users", "/Sessions",
		"/emby/Videos/abc/stream", "/Items/abc/File",
	} {
		rec = doReq(s, "HEAD", p)
		if rec.Code != http.StatusMethodNotAllowed || rec.Body.String() != `{"detail":"Method Not Allowed"}` {
			t.Fatalf("HEAD %s: %d %s, want 405 Method Not Allowed", p, rec.Code, rec.Body.String())
		}
	}
	// 需鉴权端点无凭据 → 401 {"detail":"Invalid access token"}
	// （无候选令牌时不触 DB）。
	for _, p := range []string{"/System/Endpoint", "/Plugins", "/Branding/Logo", "/Users/Me", "/api/danmu/abc", "/Users/2/Policy"} {
		rec = doReq(s, "GET", p)
		if rec.Code != http.StatusUnauthorized || rec.Body.String() != `{"detail":"Invalid access token"}` {
			t.Fatalf("GET %s: %d %s, want 401 Invalid access token", p, rec.Code, rec.Body.String())
		}
	}
}

func TestPolicyDTOGolden(t *testing.T) {
	got, err := json.Marshal(newPolicyDTO(true, true))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"IsAdministrator":true,"IsHidden":false,"IsDisabled":false,"EnableCollectionManagement":false,"EnableSubtitleManagement":false,"EnableLyricManagement":false,"EnableContentDeletion":true,"EnableContentDeletionFromFolders":[],"EnableContentDownloading":true,"EnableMediaPlayback":true,"EnableAudioPlaybackTranscoding":true,"EnableVideoPlaybackTranscoding":false,"EnablePlaybackRemuxing":true,"ForceRemoteSourceTranscoding":false,"EnableSyncTranscoding":true,"EnableMediaConversion":true,"EnableAllDevices":true,"EnabledDevices":[],"EnableAllFolders":true,"EnabledFolders":[],"EnableAllChannels":true,"EnabledChannels":[],"EnableUserPreferenceAccess":true,"EnableRemoteControlOfOtherUsers":false,"EnableSharedDeviceControl":true,"EnableRemoteAccess":true,"EnableLiveTvManagement":true,"EnableLiveTvAccess":true,"EnablePublicSharing":false,"BlockUnratedItems":[],"BlockedTags":[],"AllowedTags":[],"BlockedMediaFolders":[],"BlockedChannels":[],"AccessSchedules":[],"InvalidLoginAttemptCount":0,"LoginAttemptsBeforeLockout":10,"MaxActiveSessions":0,"RemoteClientBitrateLimit":0,"AuthenticationProviderId":"Emby","PasswordResetProviderId":"Emby","SyncPlayAccess":"CreateAndJoinGroups","SimultaneousStreamLimit":3}`
	if string(got) != want {
		t.Fatalf("policy golden mismatch:\n got %s\nwant %s", got, want)
	}
}

func TestLogoFallbackBytes(t *testing.T) {
	// 与 Python _LOGO_FALLBACK_PNG_B64 逐字节一致。
	want, err := base64.StdEncoding.DecodeString(
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk" +
			"+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	if err != nil {
		t.Fatal(err)
	}
	if len(logoFallbackPNG) != len(want) || string(logoFallbackPNG) != string(want) {
		t.Fatal("logo fallback PNG bytes differ from Python constant")
	}
	if !strings.HasPrefix(string(logoFallbackPNG), "\x89PNG") {
		t.Fatal("logo fallback is not a PNG")
	}
}

func TestDanmuXML(t *testing.T) {
	if emptyDanmuXML != `<?xml version="1.0" encoding="utf-8"?><i></i>` {
		t.Fatalf("danmu xml = %q", emptyDanmuXML)
	}
}
