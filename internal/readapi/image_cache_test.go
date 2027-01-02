package readapi

// 图片缓存头与 format 钉死回归（2026-12-29 图片加载慢治本）：
//   - 公开库条目图（匿名访客经 anonImageGate 本就能取到）响应
//     Cache-Control: private, max-age=86400，不进 Cloudflare 边缘缓存（2027-01-02 用户亲定）；
//     受限库条目图、人物图、厂牌 Logo 保持 private，只进浏览器私有缓存。
//   - 请求显式带非空 format 参数（如 format=webp / format=jpg）时输出
//     格式与 Accept 无关：不再发 Vary: Accept，让 CDN 放心缓存；
//     未传 format（或 format= 空串）时随 Accept 协商，必须发 Vary: Accept
//     防 CDN 把 webp/jpg 两种格式串缓存。
//   - 304 条件响应同样带 Vary 与 Cache-Control。

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

func TestImagePolicy(t *testing.T) {
	cases := []struct {
		public, pinned bool
		wantCC, wantV  string
	}{
		{true, true, imgCacheControlPrivate, ""},
		{true, false, imgCacheControlPrivate, "Accept"},
		{false, true, imgCacheControlPrivate, ""},
		{false, false, imgCacheControlPrivate, "Accept"},
	}
	for _, c := range cases {
		got := imagePolicy(c.public, c.pinned)
		if got.cacheControl != c.wantCC || got.vary != c.wantV {
			t.Errorf("imagePolicy(%v,%v) = %+v, want cc=%q vary=%q",
				c.public, c.pinned, got, c.wantCC, c.wantV)
		}
	}
}

// serveSized 两条路径（变体 serveThumbnail / 原图 serveImage）都必须
// 原样带上传入的缓存策略。
func TestServeSizedCarriesCachePolicy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("EMBY_IMAGE_DIR", dir)
	s := testServer(t)
	src := writeCoverImage(t, dir, "ab/abcdef0123456789abcdef0123456789abcdef01.jpg", 800, 1200)

	// 变体路径：公开 + 显式 format → private 且无 Vary。
	resp, herr := s.serveSized(src, dimPtr(320), nil, "webp", imagePolicy(true, true))
	if herr != nil {
		t.Fatalf("serveSized variant: %v", herr)
	}
	if resp.filePath != "" {
		t.Fatalf("expected variant cache path, got filePath=%q", resp.filePath)
	}
	if resp.cacheControl != imgCacheControlPrivate || resp.vary != "" {
		t.Errorf("variant policy = cc %q vary %q, want private + empty",
			resp.cacheControl, resp.vary)
	}

	// 变体路径：公开 + 未传 format → private + Vary: Accept。
	resp, herr = s.serveSized(src, dimPtr(320), nil, "jpg", imagePolicy(true, false))
	if herr != nil {
		t.Fatalf("serveSized variant unpinned: %v", herr)
	}
	if resp.cacheControl != imgCacheControlPrivate || resp.vary != "Accept" {
		t.Errorf("variant unpinned = cc %q vary %q, want private + Accept",
			resp.cacheControl, resp.vary)
	}

	// 原图回退路径（不缩图 → serveImage）：同样带策略。
	resp, herr = s.serveSized(src, nil, nil, "jpg", imagePolicy(false, true))
	if herr != nil {
		t.Fatalf("serveSized original: %v", herr)
	}
	if resp.filePath == "" {
		t.Fatalf("expected original file path, got cache path")
	}
	if resp.cacheControl != imgCacheControlPrivate || resp.vary != "" {
		t.Errorf("original policy = cc %q vary %q, want private + empty",
			resp.cacheControl, resp.vary)
	}
}

// emitImage 的 200 与 304 都要带 Vary；304 还要透传 Cache-Control。
func TestEmitImageVaryOn200And304(t *testing.T) {
	s := testServer(t)
	resp := &imgResp{
		status: 200, contentType: "image/jpeg", etag: `"1-3"`,
		cacheControl: imgCacheControlPrivate, vary: "Accept", body: []byte("abc"),
	}
	req := httptest.NewRequest(http.MethodGet, "/emby/Items/x/Images/Primary", nil)
	rec := httptest.NewRecorder()
	s.emitImage(rec, req, resp)
	if rec.Code != 200 {
		t.Fatalf("200 status = %d", rec.Code)
	}
	if got := rec.Header().Get("Vary"); got != "Accept" {
		t.Errorf("200 Vary = %q, want Accept", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("200 Cache-Control = %q, want private", got)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/emby/Items/x/Images/Primary", nil)
	req2.Header.Set("If-None-Match", `"1-3"`)
	rec2 := httptest.NewRecorder()
	s.emitImage(rec2, req2, resp)
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("304 status = %d", rec2.Code)
	}
	if got := rec2.Header().Get("Vary"); got != "Accept" {
		t.Errorf("304 Vary = %q, want Accept", got)
	}
	if got := rec2.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("304 Cache-Control = %q, want private", got)
	}
}

// ---- 真库集成用例（MB_TEST_DATABASE_URL 门控） ----

const imageCacheLibrariesDDL = `
CREATE TABLE emby_libraries (
	id bigint PRIMARY KEY, guid text, name text, collection_type text,
	is_enabled boolean, is_virtual boolean DEFAULT false, platform text,
	kind text DEFAULT 'normal', cover_path text, cover_template text,
	cover_title text, cover_subtitle text, item_count bigint,
	sort_order bigint DEFAULT 0, merge_same boolean, enable_merge boolean DEFAULT false,
	created_at timestamptz);
`

func imageCacheServer(t *testing.T) *Server {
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

	ddl := `
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS emby_libraries;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
INSERT INTO system_configs (key, value) VALUES
	('library_scope_default_enabled', '1'),
	('library_scope_default_libraries', '[10]'),
	('library_scope_user_overrides', '{}');
` + imageCacheLibrariesDDL + `
INSERT INTO emby_libraries (id, guid, name, is_enabled, kind) VALUES
	(10, 'lib-open', '公开库', true, 'normal'),
	(20, 'lib-restricted', '受限库', true, 'normal');
` + latestTestItemsDDL + `;`
	if _, err := pool.Exec(ctx, ddl); err != nil {
		t.Fatalf("setup schema: %v", err)
	}

	dir := t.TempDir()
	t.Setenv("EMBY_IMAGE_DIR", dir)
	p1 := writeCoverImage(t, dir, "ab/abcdef0123456789abcdef0123456789abcdef01.jpg", 800, 1200)
	p2 := writeCoverImage(t, dir, "cd/abcdef0123456789abcdef0123456789abcdef02.jpg", 800, 1200)
	if _, err := pool.Exec(ctx, `
INSERT INTO emby_items
	(id, guid, library_id, item_type, name, sort_name, poster_path, primary_image_url, has_identity)
VALUES
	(100, 'g-open', 10, 'movie', '开放电影', '开放电影', $1, NULL, true),
	(200, 'g-restricted', 20, 'movie', '受限电影', '受限电影', $2, NULL, true),
	(300, 'g-open-remote', 10, 'movie', '远程图电影', '远程图电影', NULL, 'http://1.2.3.4/poster.jpg', true)`,
		p1, p2); err != nil {
		t.Fatalf("insert items: %v", err)
	}

	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	s := New(pool, cfg)
	remoteJPEG := jpegBytes(t, 800, 600)
	s.proxyClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/jpeg"}},
			Body:       io.NopCloser(bytes.NewReader(remoteJPEG)),
		}, nil
	})}
	return s
}

func TestItemImageCacheHeadersAndFormatPin(t *testing.T) {
	s := imageCacheServer(t)
	staff := &User{ID: 1, IsStaff: true}

	get := func(t *testing.T, target, accept string, user *User) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		if user == nil {
			s.handleItemImage(rec, req, map[string]string{"id": itemGUIDFromTarget(target), "type": "Primary"})
			return rec
		}
		resp, herr := s.itemImageImpl(req, map[string]string{"id": itemGUIDFromTarget(target), "type": "Primary"}, user)
		if herr != nil {
			t.Fatalf("itemImageImpl: %+v", herr)
		}
		s.emitImage(rec, req, resp)
		return rec
	}

	// ① 公开库 + 显式 format=webp（Accept 故意送 jpeg）：输出钉死 webp，
	//    不发 Vary，Cache-Control 为 private。
	rec := get(t, "/emby/Items/g-open-remote/Images/Primary?maxWidth=320&format=webp", "image/jpeg", nil)
	if rec.Code != 200 {
		t.Fatalf("format=webp status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "image/webp" {
		t.Errorf("format=webp Content-Type = %q, want image/webp（不受 Accept 影响）", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("format=webp Cache-Control = %q, want private", got)
	}
	if got := rec.Header().Get("Vary"); got != "" {
		t.Errorf("format=webp Vary = %q, want 空（格式已钉死）", got)
	}

	// ② 显式 format=jpg + Accept: image/webp：输出钉死 jpeg，不发 Vary。
	rec = get(t, "/emby/Items/g-open-remote/Images/Primary?maxWidth=320&format=jpg", "image/webp", nil)
	if rec.Code != 200 {
		t.Fatalf("format=jpg status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "image/jpeg" {
		t.Errorf("format=jpg Content-Type = %q, want image/jpeg（不受 Accept 影响）", got)
	}
	if got := rec.Header().Get("Vary"); got != "" {
		t.Errorf("format=jpg Vary = %q, want 空", got)
	}

	// ③ 不传 format + Accept: image/webp：协商 webp，必须发 Vary: Accept。
	rec = get(t, "/emby/Items/g-open-remote/Images/Primary?maxWidth=320", "image/webp", nil)
	if rec.Code != 200 {
		t.Fatalf("no format status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "image/webp" {
		t.Errorf("no format Content-Type = %q, want image/webp", got)
	}
	if got := rec.Header().Get("Vary"); got != "Accept" {
		t.Errorf("no format Vary = %q, want Accept", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("no format Cache-Control = %q, want private", got)
	}

	// ④ format= 空串等同未传：仍依赖 Accept → Vary: Accept。
	rec = get(t, "/emby/Items/g-open-remote/Images/Primary?maxWidth=320&format=", "image/jpeg", nil)
	if got := rec.Header().Get("Vary"); got != "Accept" {
		t.Errorf("empty format Vary = %q, want Accept", got)
	}

	// ⑤ 带凭据（api_key 已发）访问公开库：仍按 private 给（图片一律不进共享缓存）。
	rec = get(t, "/emby/Items/g-open/Images/Primary?maxWidth=320&format=webp", "", staff)
	if rec.Code != 200 {
		t.Fatalf("public authed status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("public authed Cache-Control = %q, want private", got)
	}
	if got := rec.Header().Get("Vary"); got != "" {
		t.Errorf("public authed format pinned Vary = %q, want 空", got)
	}

	// ⑥ 受限库（不在公开库名单）：即使已登录也必须 private，不进 CDN。
	rec = get(t, "/emby/Items/g-restricted/Images/Primary?maxWidth=320&format=webp", "", staff)
	if rec.Code != 200 {
		t.Fatalf("restricted authed status = %d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("restricted Cache-Control = %q, want private", got)
	}

	// ⑦ 304 条件请求同样带回 Vary: Accept 与 private Cache-Control。
	first := get(t, "/emby/Items/g-open/Images/Primary?maxWidth=320", "image/jpeg", nil)
	if first.Code != 200 {
		t.Fatalf("public local status = %d body=%s", first.Code, first.Body.String())
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("public local missing ETag")
	}
	req := httptest.NewRequest(http.MethodGet, "/emby/Items/g-open/Images/Primary?maxWidth=320", nil)
	req.Header.Set("Accept", "image/jpeg")
	req.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	s.handleItemImage(rec, req, map[string]string{"id": "g-open", "type": "Primary"})
	if rec.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want 304", rec.Code)
	}
	if got := rec.Header().Get("Vary"); got != "Accept" {
		t.Errorf("304 Vary = %q, want Accept", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != imgCacheControlPrivate {
		t.Errorf("304 Cache-Control = %q, want private", got)
	}
}

// itemGUIDFromTarget 从 /emby/Items/{id}/Images/... 抓出 {id}。
func itemGUIDFromTarget(target string) string {
	const pre = "/emby/Items/"
	rest := strings.TrimPrefix(target, pre)
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[:i]
	}
	return rest
}

// TestImagePolicyNeverPublic 守卫（2027-01-02 用户亲定「图片不要 CF
// 边缘缓存了」）：图片响应一律 private，公开/受限、format 钉死与否
// 都不许再发 public 进共享缓存；浏览器本地缓存 max-age 保留。
func TestImagePolicyNeverPublic(t *testing.T) {
	for _, public := range []bool{true, false} {
		for _, pinned := range []bool{true, false} {
			got := imagePolicy(public, pinned)
			if got.cacheControl != "private, max-age=86400" {
				t.Errorf("imagePolicy(public=%v, pinned=%v) = %q, want private, max-age=86400",
					public, pinned, got.cacheControl)
			}
		}
	}
}
