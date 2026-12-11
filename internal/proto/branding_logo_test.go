package proto

import (
	"bytes"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// 服务器头像（2026-12-11 用户截图：第三方客户端资源库里本站显示
// Emby 默认绿图标、友站有自己的 logo）：Branding/Logo 未配
// BRANDING_LOGO_FILE 时必须发内嵌 logo 图，不许回 1x1 透明图
// 让客户端回落默认图标。单容器生产形态下工作目录里没有
// user_frontend/public/favicon.ico，内嵌是唯一不依赖部署
// 文件位置的形态。

func decodePNGSize(t *testing.T, body []byte) (int, int) {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("响应不是可解码 PNG: %v", err)
	}
	b := img.Bounds()
	return b.Dx(), b.Dy()
}

func TestBrandingLogoEmbeddedWhenNoFile(t *testing.T) {
	s := &Server{logoFile: ""}
	rec := httptest.NewRecorder()
	s.handleBrandingLogo(rec, httptest.NewRequest(http.MethodGet, "/emby/Branding/Logo", nil), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("Content-Type = %q, want image/png", ct)
	}
	body := rec.Body.Bytes()
	if bytes.Equal(body, logoFallbackPNG) {
		t.Fatal("未配文件时回了 1x1 透明兜底图，客户端会回落默认绿图标")
	}
	if w, h := decodePNGSize(t, body); w != 512 || h != 512 {
		t.Fatalf("内嵌 logo 尺寸 = %dx%d, want 512x512", w, h)
	}
}

func TestBrandingLogoFilePreferred(t *testing.T) {
	p := filepath.Join(t.TempDir(), "custom.ico")
	want := []byte("fake-ico-bytes")
	if err := os.WriteFile(p, want, 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{logoFile: p}
	rec := httptest.NewRecorder()
	s.handleBrandingLogo(rec, httptest.NewRequest(http.MethodGet, "/emby/Branding/Logo", nil), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/x-icon" {
		t.Fatalf("Content-Type = %q, want image/x-icon（配了文件保持现行行为）", ct)
	}
	if !bytes.Equal(rec.Body.Bytes(), want) {
		t.Fatalf("配了文件应发文件字节, got %q", rec.Body.Bytes())
	}
}

func TestBrandingLogoMissingFileFallsToEmbedded(t *testing.T) {
	s := &Server{logoFile: filepath.Join(t.TempDir(), "gone.ico")}
	rec := httptest.NewRecorder()
	s.handleBrandingLogo(rec, httptest.NewRequest(http.MethodGet, "/emby/Branding/Logo", nil), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.Bytes()
	if bytes.Equal(body, logoFallbackPNG) {
		t.Fatal("配置文件读不到时回了 1x1 透明兜底图，应回落内嵌 logo")
	}
	if w, h := decodePNGSize(t, body); w != 512 || h != 512 {
		t.Fatalf("回落内嵌 logo 尺寸 = %dx%d, want 512x512", w, h)
	}
}

// Branding/Splashscreen（Jellyfin 口径，加载图在登录前展示、
// 免鉴权）：路由此前缺失，无条件探它的客户端吃 404。补齐后
// 发同一张内嵌 logo；SplashscreenEnabled 保持 false，不让
// 客户端把方图拉伸成加载背景。
func TestBrandingSplashscreenRoute(t *testing.T) {
	s := newTestServer(t)
	for _, p := range []string{"/Branding/Splashscreen", "/emby/Branding/Splashscreen"} {
		rec := doReq(s, http.MethodGet, p)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200", p, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
			t.Fatalf("GET %s: Content-Type = %q, want image/png", p, ct)
		}
		if w, h := decodePNGSize(t, rec.Body.Bytes()); w != 512 || h != 512 {
			t.Fatalf("GET %s: 尺寸 = %dx%d, want 512x512", p, w, h)
		}
	}
}
