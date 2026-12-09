package readapi

// 厂牌 logo 读侧回归（2026-12-09 播出平台 PR-3）：
//   - FacetLogoTag：Studio/Network 有 TMDB logo_path 时宣告
//     Logo tag（"lg-" + md5 前 12 位），无 logo/未知 kind/未知
//     名时不宣告；
//   - facetLogoURL：按 guid 反查 logo 映射，拼 TMDB 全地址
//     （base + /w500 + logo_path），无 logo 时空串；
//   - 图片端点 /Items/{guid}/Images/Logo：有 logo 时经
//     proxyRemoteImage 代理出图（与条目图远程分支同口径），
//     无 logo 时 404、不回落借图封面；匿名请求一律 404
//     （fail-closed：logo 不挂任何库，无匿名门可放行）。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），远程抓取
// 用公网 IP 字面量地址（1.2.3.4，verifyOutboundURL 免 DNS
// 直接放行）＋桩 Transport，不发真实网络请求（与
// person_image_test 同口径）。

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

const facetLogoDDL = `
DROP TABLE IF EXISTS emby_items;
DROP TABLE IF EXISTS system_configs;
CREATE TABLE system_configs (key text PRIMARY KEY, value text, description text);
CREATE TABLE emby_items (
	id bigint PRIMARY KEY, guid text, item_type text, name text,
	sort_name text, studios text, networks text,
	studios_logos text, networks_logos text,
	merged_into_id bigint, is_hidden boolean NOT NULL DEFAULT false,
	deleted_at timestamptz, date_added timestamptz,
	last_content_added_at timestamptz, production_year bigint);
INSERT INTO emby_items
	(id, guid, item_type, name, sort_name, studios, networks, studios_logos, networks_logos, date_added, last_content_added_at)
VALUES
	(201, 'g201', 'movie', 'item-201', 'item-201', 'Paramount', NULL, '/para.png', NULL, '2026-12-06 10:00:00+00', '2026-12-06 10:00:00+00'),
	(202, 'g202', 'series', 'item-202', 'item-202', 'Paramount', 'HBO,Netflix', '/para.png', '/hbo.png,', '2026-12-06 09:00:00+00', '2026-12-06 09:00:00+00'),
	(203, 'g203', 'movie', 'item-203', 'item-203', 'NoLogoStudio', NULL, '', NULL, '2026-12-06 08:00:00+00', '2026-12-06 08:00:00+00'),
	(204, 'g204', 'series', 'item-204', 'item-204', 'Paramount', 'HBO', NULL, '/hbo.png', '2026-12-06 07:00:00+00', '2026-12-06 07:00:00+00');`

func facetLogoServer(t *testing.T, rt http.RoundTripper) *Server {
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
	if _, err := pool.Exec(ctx, facetLogoDDL); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	// TMDB 图片根指桩地址（公网 IP 字面量，verifyOutboundURL 放行）。
	t.Setenv("TMDB_IMAGE_BASE", "http://1.2.3.4")
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	s := New(pool, cfg)
	if rt != nil {
		s.proxyClient = &http.Client{Transport: rt}
	}
	return s
}

func facetLogoGUID(kind, name string) string {
	sum := md5.Sum([]byte(kind + ":" + name))
	return hex.EncodeToString(sum[:])
}

func pngBytesLogo(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 4; x++ {
			img.Set(x, y, color.RGBA{10, 20, 30, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestFacetLogoTag(t *testing.T) {
	s := facetLogoServer(t, nil)
	ctx := context.Background()

	tag, ok := s.FacetLogoTag(ctx, "Studio", "Paramount")
	if !ok || tag == "" {
		t.Fatalf("Studio Paramount 应宣告 Logo tag, got %q/%v", tag, ok)
	}
	if len(tag) < 3 || tag[:3] != "lg-" {
		t.Fatalf("Logo tag = %q, want lg- 前缀", tag)
	}
	// 同输入 tag 稳定。
	tag2, ok2 := s.FacetLogoTag(ctx, "Studio", "Paramount")
	if !ok2 || tag2 != tag {
		t.Fatalf("Logo tag 不稳定：%q vs %q", tag, tag2)
	}
	if tag, ok := s.FacetLogoTag(ctx, "Network", "HBO"); !ok || tag == "" {
		t.Fatalf("Network HBO 应宣告 Logo tag, got %q/%v", tag, ok)
	}
	// 空位无 logo：不宣告。
	if tag, ok := s.FacetLogoTag(ctx, "Network", "Netflix"); ok || tag != "" {
		t.Fatalf("Network Netflix 不应宣告 Logo tag, got %q/%v", tag, ok)
	}
	// 整列无 logo：不宣告。
	if tag, ok := s.FacetLogoTag(ctx, "Studio", "NoLogoStudio"); ok || tag != "" {
		t.Fatalf("Studio NoLogoStudio 不应宣告 Logo tag, got %q/%v", tag, ok)
	}
	// 未知名与非 Studio/Network kind：不宣告。
	if tag, ok := s.FacetLogoTag(ctx, "Studio", "不存在"); ok || tag != "" {
		t.Fatalf("未知工作室不应宣告 Logo tag, got %q/%v", tag, ok)
	}
	if tag, ok := s.FacetLogoTag(ctx, "Genre", "动作"); ok || tag != "" {
		t.Fatalf("Genre 不应宣告 Logo tag, got %q/%v", tag, ok)
	}
}

func TestFacetLogoURL(t *testing.T) {
	s := facetLogoServer(t, nil)
	ctx := context.Background()

	// TMDB 根走测试环境变量（facetLogoServer 置 TMDB_IMAGE_BASE
	// 为桩地址）；未配时走官方地址（见 tmdbLogoBase）。
	if got := s.facetLogoURL(ctx, facetLogoGUID("Studio", "Paramount")); got != "http://1.2.3.4/w500/para.png" {
		t.Fatalf("Studio Paramount logo URL = %q, want %q", got, "http://1.2.3.4/w500/para.png")
	}
	if got := s.facetLogoURL(ctx, facetLogoGUID("Network", "HBO")); got != "http://1.2.3.4/w500/hbo.png" {
		t.Fatalf("Network HBO logo URL = %q, want %q", got, "http://1.2.3.4/w500/hbo.png")
	}
	if got := s.facetLogoURL(ctx, facetLogoGUID("Network", "Netflix")); got != "" {
		t.Fatalf("Network Netflix logo URL = %q, want 空（空位无 logo）", got)
	}
	if got := s.facetLogoURL(ctx, facetLogoGUID("Studio", "NoLogoStudio")); got != "" {
		t.Fatalf("Studio NoLogoStudio logo URL = %q, want 空", got)
	}
	if got := s.facetLogoURL(ctx, facetLogoGUID("Studio", "不存在")); got != "" {
		t.Fatalf("未知 guid logo URL = %q, want 空", got)
	}
	if got := s.facetLogoURL(ctx, "not-a-guid"); got != "" {
		t.Fatalf("非法 guid logo URL = %q, want 空", got)
	}
}

func TestFacetLogoImageProxiesAnd404(t *testing.T) {
	want := pngBytesLogo(t)
	called := false
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		if r.URL.String() != "http://1.2.3.4/w500/para.png" {
			t.Errorf("代理请求 URL = %s, want http://1.2.3.4/w500/para.png", r.URL.String())
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader(want)),
		}, nil
	})
	s := facetLogoServer(t, rt)

	// 有 logo：代理出图。
	req := httptest.NewRequest("GET", "/Items/x/Images/Logo", nil)
	resp, herr := s.itemImageImpl(req, map[string]string{
		"id": facetLogoGUID("Studio", "Paramount"), "type": "Logo",
	}, &User{})
	if herr != nil {
		t.Fatalf("有 logo 的 Logo 请求 err = %+v, want 200", herr)
	}
	if !called {
		t.Fatal("有 logo 时应走到 proxyRemoteImage，未调用")
	}
	if resp.status != 200 || resp.contentType != "image/png" || !bytes.Equal(resp.body, want) {
		t.Fatalf("Logo 响应 = %d/%s/%d 字节, want 200/image/png/%d 字节",
			resp.status, resp.contentType, len(resp.body), len(want))
	}

	// 无 logo：404，不回落借图封面。
	called = false
	req2 := httptest.NewRequest("GET", "/Items/x/Images/Logo", nil)
	_, herr = s.itemImageImpl(req2, map[string]string{
		"id": facetLogoGUID("Network", "Netflix"), "type": "Logo",
	}, &User{})
	if herr == nil || herr.status != 404 {
		t.Fatalf("无 logo 的 Logo 请求 err = %+v, want 404", herr)
	}
	if called {
		t.Error("无 logo 时不许发起代理请求")
	}
}

func TestFacetLogoImageAnonIs404(t *testing.T) {
	s := facetLogoServer(t, nil)
	// 匿名请求（无凭据）：fail-closed，一律 404，哪怕有 logo。
	req := httptest.NewRequest("GET", "/Items/x/Images/Logo", nil)
	rec := httptest.NewRecorder()
	s.handleItemImage(rec, req, map[string]string{
		"id": facetLogoGUID("Studio", "Paramount"), "type": "Logo",
	})
	if rec.Code != 404 {
		t.Fatalf("匿名 Logo 请求状态 = %d, want 404（fail-closed）", rec.Code)
	}
}
