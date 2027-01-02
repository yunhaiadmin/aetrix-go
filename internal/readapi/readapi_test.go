package readapi

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"

	_ "golang.org/x/image/webp"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return New(nil, cfg)
}

func strptr(s string) *string { return &s }
func intptr(v int64) *int64   { return &v }

// ---- 图片协商（wants_webp） ----

func TestWantsWebp(t *testing.T) {
	cases := []struct {
		format, accept string
		want           bool
	}{
		{"webp", "", true},
		{" WebP ", "", true},
		{"jpg", "image/webp", false}, // format 非空时只认 webp 字面
		{"", "image/webp", true},
		{"", "text/html,image/webp;q=0.8", true},
		{"", "*/*", false},
		{"", "image/*", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := wantsWebp(c.format, c.accept); got != c.want {
			t.Errorf("wantsWebp(%q,%q) = %v, want %v", c.format, c.accept, got, c.want)
		}
	}
}

// ---- 尺寸钳制与档位吸附 ----

func TestClampDim(t *testing.T) {
	s := testServer(t)
	cases := []struct {
		raw  string
		want *int
	}{
		{"320", intptr2(320)},
		{" 42 ", intptr2(42)},
		{"0", nil},
		{"-5", nil},
		{"abc", nil},
		{"", nil},
		{"99999", intptr2(4096)},
	}
	for _, c := range cases {
		got := s.clampDim(c.raw)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("clampDim(%q) = %v, want %v", c.raw, got, c.want)
		}
	}
	if got := s.pickDim("x", "200"); got == nil || *got != 200 {
		t.Errorf("pickDim fallback = %v", got)
	}
}

func intptr2(v int) *int { return &v }

func TestSnapWidth(t *testing.T) {
	s := testServer(t)
	cases := map[int]int{100: 160, 200: 240, 320: 320, 387: 400, 400: 400, 500: 600, 641: 1280, 2000: 1280}
	for in, want := range cases {
		got := s.snapWidth(&in)
		if got == nil || *got != want {
			t.Errorf("snapWidth(%d) = %v, want %d", in, got, want)
		}
	}
}

// ---- 参数钳制（query_params） ----

func TestQlimitQstart(t *testing.T) {
	r := httptest.NewRequest("GET", "/x?Limit=99999&StartIndex=-3", nil)
	if got := qlimit(r, 100, 500); got != 500 {
		t.Errorf("qlimit hi = %d", got)
	}
	if got := qstart(r); got != 0 {
		t.Errorf("qstart floor = %d", got)
	}
	r2 := httptest.NewRequest("GET", "/x", nil)
	if got := qlimit(r2, 100, 500); got != 100 {
		t.Errorf("qlimit default = %d", got)
	}
	r3 := httptest.NewRequest("GET", "/x?Limit=abc&Limit=7", nil)
	if got := qlimit(r3, 100, 500); got != 100 {
		// Starlette 取首个值 "abc" → 回默认（与 Python 一致）。
		t.Errorf("qlimit first-value = %d", got)
	}
}

// ---- 去重键与归一化名 ----

func TestNormalizeName(t *testing.T) {
	cases := map[string]string{
		"Movie (2020)":   "movie2020",
		"Movie [2020":    "movie",
		"ＡＢＣ 123":        "abc123",
		"  Sp ace  ":     "space",
		"!!!":            "",
		"The.Movie.2020": "themovie2020",
	}
	for in, want := range cases {
		if got := normalizeName(in); got != want {
			t.Errorf("normalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDedupKey(t *testing.T) {
	lib := int64(3)
	withTmdb := &Item{ItemType: "movie", LibraryID: &lib, TmdbID: strptr(" 278 "), Name: strptr("X")}
	key, ok := dedupKey(withTmdb)
	if !ok || key != "lib3|movie|tmdb|278" {
		t.Errorf("dedupKey tmdb = %q,%v", key, ok)
	}
	year := int64(1994)
	byName := &Item{ItemType: "movie", LibraryID: &lib, Name: strptr("The Movie"), ProductionYear: &year}
	key, ok = dedupKey(byName)
	if !ok || key != "lib3|movie|name|themovie|1994" {
		t.Errorf("dedupKey name = %q,%v", key, ok)
	}
	ep := &Item{ItemType: "episode", LibraryID: &lib, TmdbID: strptr("1")}
	if _, ok := dedupKey(ep); ok {
		t.Errorf("dedupKey episode should not participate")
	}
}

// ---- 标题美化 ----

func TestBeautifyEpisodeTitle(t *testing.T) {
	ep3 := int64(3)
	got := beautifyEpisodeTitle("Season 1 S1", nil, &ep3, nil)
	if got != "第3集" {
		t.Errorf("garbage rebuild = %q", got)
	}
	got = beautifyEpisodeTitle("正常标题", nil, &ep3, nil)
	if got != "正常标题" {
		t.Errorf("normal passthrough = %q", got)
	}
	ep5 := int64(5)
	fp := "Show.Name.S01E05.The.Beginning.1080p.mkv"
	sn := "Show Name"
	got = beautifyEpisodeTitle("EP05", &fp, &ep5, &sn)
	if !strings.HasPrefix(got, "第5集") {
		t.Errorf("placeholder desc = %q", got)
	}
	/* 2026-12-08 移动端全量 pass 补遗10：HDSWEB 是版本标记（与 WEB-DL
	   同类），占位集名拼 desc 时必须 strip 掉，不许漏进「第2集 · HDSWEB」 */
	ep2 := int64(2)
	fpHDS := "疾风劲草.S01E02.HDSWEB.2160p.mkv"
	snJF := "疾风劲草"
	got = beautifyEpisodeTitle("第2集", &fpHDS, &ep2, &snJF)
	if got != "第2集" {
		t.Errorf("HDSWEB desc should be stripped, got %q", got)
	}
	if strings.Contains(got, "HDSWEB") {
		t.Errorf("HDSWEB leaked into display name: %q", got)
	}
}

// ---- 搜索打分 ----

func TestTitleScore(t *testing.T) {
	s := testServer(t)
	term := s.searchNormalize("流浪地球")
	if got := s.titleScore(term, s.searchNormalizeCompact("流浪地球"), "流浪地球"); got != 100 {
		t.Errorf("exact = %d", got)
	}
	if got := s.titleScore(term, "", "流浪地球2"); got != 90 {
		t.Errorf("prefix = %d", got)
	}
	if got := s.titleScore(term, "", "看流浪地球吧"); got != 70 {
		t.Errorf("contains = %d", got)
	}
	if got := s.titleScore(term, "", "无关标题"); got != 0 {
		t.Errorf("miss = %d", got)
	}
}

func TestSearchVariants(t *testing.T) {
	vs := testServer(t).searchVariants("流浪地球 2160p")
	found := false
	for _, v := range vs {
		if v == "流浪地球" {
			found = true
		}
	}
	if !found {
		t.Errorf("variants should contain noise-stripped core, got %v", vs)
	}
	if len(vs) > 6 {
		t.Errorf("variants capped at 6, got %d", len(vs))
	}
}

// ---- 条件请求 ----

func TestNotModified(t *testing.T) {
	resp := &imgResp{etag: `"123-456"`, lastModified: "Wed, 01 Jan 2025 00:00:00 GMT"}
	r := httptest.NewRequest("GET", "/x", nil)
	r.Header.Set("If-None-Match", `"123-456"`)
	if !notModified(r, resp) {
		t.Error("INM exact should match")
	}
	r2 := httptest.NewRequest("GET", "/x", nil)
	r2.Header.Set("If-None-Match", `W/"123-456"`)
	if !notModified(r2, resp) {
		t.Error("INM weak should match")
	}
	r3 := httptest.NewRequest("GET", "/x", nil)
	r3.Header.Set("If-None-Match", `"other"`)
	r3.Header.Set("If-Modified-Since", "Wed, 01 Jan 2025 00:00:00 GMT")
	if !notModified(r3, resp) {
		t.Error("INM miss should fall through to IMS")
	}
	r4 := httptest.NewRequest("GET", "/x", nil)
	r4.Header.Set("If-Modified-Since", "Tue, 31 Dec 2024 00:00:00 GMT")
	if notModified(r4, resp) {
		t.Error("IMS older than LM should not match")
	}
}

// ---- 限流器 ----

func TestIPLimiter(t *testing.T) {
	l := newIPLimiter()
	for i := 0; i < 3; i++ {
		if ok, _ := l.Check("k", 3, 60); !ok {
			t.Fatalf("hit %d should pass", i)
		}
	}
	if ok, _ := l.Check("k", 3, 60); ok {
		t.Error("4th hit should be limited")
	}
	if ok, _ := l.Check("other", 3, 60); !ok {
		t.Error("different key should pass")
	}
}

// ---- 出站校验 ----

func TestVerifyOutboundURL(t *testing.T) {
	blocked := []string{
		"http://127.0.0.1/x.jpg",
		"http://10.0.0.5/x.jpg",
		"http://[::1]/x.jpg",
		"ftp://example.com/x.jpg",
		"http://user:pass@8.8.8.8/x.jpg",
		"http:///x.jpg",
	}
	for _, u := range blocked {
		if err := verifyOutboundURL(context.Background(), u); err == nil {
			t.Errorf("verifyOutboundURL(%q) should block", u)
		}
	}
	if err := verifyOutboundURL(context.Background(), "http://8.8.8.8/x.jpg"); err != nil {
		t.Errorf("public literal should pass: %v", err)
	}
}

// ---- 变体路径 ----

func TestThumbVariantPathCached(t *testing.T) {
	s := testServer(t)
	dir := s.imageDir()
	src := dir + "/ab/abcdef0123456789.jpg"
	w := 320
	p := s.thumbVariantPath(src, &w, nil, "jpg")
	if !strings.HasSuffix(p, "abcdef0123456789_w320.jpg") {
		t.Errorf("cached variant path = %q", p)
	}
	p2 := s.thumbVariantPath(src, &w, nil, "webp")
	if !strings.HasSuffix(p2, "abcdef0123456789_w320.webp") {
		t.Errorf("webp variant path = %q", p2)
	}
	if !isThumbVariant(p) {
		t.Error("generated variant should be recognized as thumb variant")
	}
}

// ---- 库封面变体判定（2026-12-10「我的媒体」行白卡） ----
// 根因：库封面文件名是 <guid>.<rand8>.webp，变体是
// <guid>.<rand8>_w600.jpg，中间有个点；旧 thumbDigest 按首个点
// 切分，base 只剩 <guid>，正则恒不匹配 → isThumbVariant 恒为假 →
// serveSized 回退发 1920×1080 原图（约 200KB/张），用户网慢时
// 「我的媒体」一行 3 张约 600KB 迟迟下不来，第三方客户端画白卡。

func TestThumbDigestLibraryCover(t *testing.T) {
	cases := []struct {
		name   string
		digest string
		ok     bool
	}{
		{"550e8400-e29b-41d4-a716-446655440000.a1b2c3d4_w600.jpg", "550e8400-e29b-41d4-a716-446655440000.a1b2c3d4", true},
		{"550e8400-e29b-41d4-a716-446655440000.a1b2c3d4_w600.webp", "550e8400-e29b-41d4-a716-446655440000.a1b2c3d4", true},
		{"550e8400-e29b-41d4-a716-446655440000.a1b2c3d4_w600_h400.jpg", "550e8400-e29b-41d4-a716-446655440000.a1b2c3d4", true},
		{"550e8400-e29b-41d4-a716-446655440000.a1b2c3d4.webp", "", false},
		{"abcdef0123456789abcdef0123456789abcdef01_w600.jpg", "abcdef0123456789abcdef0123456789abcdef01", true},
		{"abcdef0123456789abcdef0123456789abcdef01.jpg", "", false},
		{"foo.jpg", "", false},
	}
	for _, c := range cases {
		d, ok := thumbDigest(c.name)
		if ok != c.ok || d != c.digest {
			t.Errorf("thumbDigest(%q) = (%q, %v), want (%q, %v)", c.name, d, ok, c.digest, c.ok)
		}
	}
}

// writeCoverImage 在临时图片目录里写一张封面原图，返回绝对路径。
func writeCoverImage(t *testing.T, dir, rel string, w, h int) string {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, jpegBytes(t, w, h), 0o644); err != nil {
		t.Fatalf("write cover: %v", err)
	}
	return p
}

// 库封面请求 w=600 必须下发 600 宽变体字节，而不是回退发原图
// （旧代码在此回 filePath=原图，即本次回归点）。
func TestServeSizedLibraryCoverServesVariant(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("EMBY_IMAGE_DIR", dir)
	s := testServer(t)
	src := writeCoverImage(t, dir, "library-covers/550e8400-e29b-41d4-a716-446655440000.a1b2c3d4.jpg", 1920, 1080)
	resp, herr := s.serveSized(src, dimPtr(600), nil, "jpg", imagePolicy(false, true))
	if herr != nil {
		t.Fatalf("serveSized: %v", herr)
	}
	if resp.filePath != "" {
		t.Fatalf("filePath = %q, want 空（应走变体 serveThumbnail，而不是回退发原图）", resp.filePath)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(resp.body))
	if err != nil {
		t.Fatalf("decode variant: %v", err)
	}
	if cfg.Width != 600 {
		t.Errorf("variant width = %d, want 600", cfg.Width)
	}
	if resp.contentType != "image/jpeg" {
		t.Errorf("contentType = %q, want image/jpeg", resp.contentType)
	}
	if resp.etag == "" || resp.cacheControl != "private, max-age=86400" {
		t.Errorf("etag = %q cacheControl = %q", resp.etag, resp.cacheControl)
	}
	if _, err := os.Stat(s.thumbVariantPath(src, dimPtr(600), nil, "jpg")); err != nil {
		t.Errorf("variant file should exist on disk: %v", err)
	}
}

// webp 请求下发有损 webp 变体（q80，2027-01-02 图片慢优化：
// 320 宽实测比 jpg q82 小约 19%）。
func TestServeSizedLibraryCoverWebpRequestServesWebpVariant(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("EMBY_IMAGE_DIR", dir)
	s := testServer(t)
	src := writeCoverImage(t, dir, "library-covers/550e8400-e29b-41d4-a716-446655440000.a1b2c3d4.jpg", 1920, 1080)
	resp, herr := s.serveSized(src, dimPtr(600), nil, "webp", imagePolicy(false, true))
	if herr != nil {
		t.Fatalf("serveSized: %v", herr)
	}
	if resp.filePath != "" {
		t.Fatalf("filePath = %q, want 空（webp 请求应走 webp 变体）", resp.filePath)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(resp.body))
	if err != nil {
		t.Fatalf("decode variant: %v", err)
	}
	if cfg.Width != 600 || format != "webp" || resp.contentType != "image/webp" {
		t.Errorf("variant width = %d format = %q contentType = %q, want 600 + webp", cfg.Width, format, resp.contentType)
	}
}

// 对照：条目海报（sha1 名）改前改后都应走变体，修库封面判定不许
// 把它带坏。
func TestServeSizedSha1PosterStillServesVariant(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("EMBY_IMAGE_DIR", dir)
	s := testServer(t)
	src := writeCoverImage(t, dir, "ab/abcdef0123456789abcdef0123456789abcdef01.jpg", 1920, 1080)
	resp, herr := s.serveSized(src, dimPtr(600), nil, "jpg", imagePolicy(false, true))
	if herr != nil {
		t.Fatalf("serveSized: %v", herr)
	}
	if resp.filePath != "" {
		t.Fatalf("filePath = %q, want 空（sha1 海报应走变体）", resp.filePath)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(resp.body))
	if err != nil {
		t.Fatalf("decode variant: %v", err)
	}
	if cfg.Width != 600 {
		t.Errorf("variant width = %d, want 600", cfg.Width)
	}
}

// ---- 文件名解析（合成轨） ----

func TestParseFilename(t *testing.T) {
	meta := parseFilename("/mnt/x/Movie.2020.2160p.WEB-DL.H265-GRP.mkv")
	if meta.Resolution != "2160p" || meta.VideoCodec != "H.265" || meta.Source != "WEB-DL" {
		t.Errorf("parseFilename = %+v", meta)
	}
	meta = parseFilename("Show.S01E01.1080p.BluRay.x264.mkv")
	if meta.Resolution != "1080p" || meta.VideoCodec != "H.264" || meta.Source != "BluRay" {
		t.Errorf("parseFilename2 = %+v", meta)
	}
}

// ---- Emby 数值口径 ----

func TestEmbyNum(t *testing.T) {
	if got := embyNum(strptr("30000/1001")); got == nil {
		t.Error("fraction should parse")
	} else if f, ok := got.(float64); !ok || f < 29.96 || f > 29.98 {
		t.Errorf("fraction = %v", got)
	}
	if got := embyNum(strptr("24")); got != int64(24) {
		t.Errorf("int = %v (%T)", got, got)
	}
	if got := embyNum(strptr("abc")); got != nil {
		t.Errorf("garbage = %v", got)
	}
	if got := embyNum(nil); got != nil {
		t.Errorf("nil = %v", got)
	}
}

// ---- 路由形状：字面段不被 {id} 吞 ----

func TestRouterLiteralSegmentsWin(t *testing.T) {
	s := testServer(t)
	h := s.Handler()
	// 无 DB 时 handler 会 500，但路由命中 detail 的话会回
	// "Item not found" 404；Counts 命中自身则走 DB 报错 500。
	// 这里只断言 /Items/Counts 不落到 detail 的 404 文案。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/emby/Items/Counts", nil)
	h.ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), "Item not found") {
		t.Errorf("Counts routed to detail handler: %s", rec.Body.String())
	}
	// Intros 无凭据应 401（鉴权先于一切，与 Python 一致）；落到
	// detail handler 的话同样先过鉴权，故路由区分以 Counts 为准。
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest("GET", "/emby/Items/Intros", nil)
	h.ServeHTTP(rec2, req2)
	if rec2.Code != 401 {
		t.Errorf("Intros without credentials should be 401, got %d", rec2.Code)
	}
}

var _ = http.MethodGet
