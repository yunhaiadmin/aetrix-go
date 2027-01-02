package readapi

// 公开库图片尺寸封顶口径统一（2026-12-30 档位收口 + 匿名/登录一致）回归：
//   - 公开库图片响应带 private, max-age=86400，不进 CF 共享缓存（2027-01-02 用户亲定），同一 URL 的
//     尺寸/字节必须与请求者登录态无关：匿名与登录都套用同一封顶（Primary
//     ≤640、Backdrop ≤1280）并吸附到 EMBY_THUMB_WIDTHS 阶梯；
//   - 远程图代理分支同样按统一口径缩图（不再只缩匿名请求）；
//   - 受限库图片 private 不进共享缓存，登录用户保持既有不封顶逻辑。

import (
	"bytes"
	"context"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
)

func TestPublicImageWidthCapAndSnap(t *testing.T) {
	t.Setenv("EMBY_THUMB_WIDTHS", "")
	s := testServer(t)
	cases := []struct {
		typ  string
		in   *int
		want *int
	}{
		{"Primary", nil, dimPtr(640)},
		{"Primary", dimPtr(1280), dimPtr(640)},
		{"Primary", dimPtr(640), dimPtr(640)},
		{"Primary", dimPtr(520), dimPtr(600)},
		{"Primary", dimPtr(320), dimPtr(320)},
		{"Primary", dimPtr(120), dimPtr(160)},
		{"Backdrop", nil, dimPtr(1280)},
		{"Backdrop", dimPtr(1600), dimPtr(1280)},
		{"Backdrop", dimPtr(600), dimPtr(600)},
		{"Thumb", nil, nil},
		{"Thumb", dimPtr(440), dimPtr(600)},
		{"Logo", nil, nil},
	}
	for _, c := range cases {
		got := s.publicImageWidth(c.typ, c.in)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			inStr := "nil"
			if c.in != nil {
				inStr = strconv.Itoa(*c.in)
			}
			wantStr := "nil"
			if c.want != nil {
				wantStr = strconv.Itoa(*c.want)
			}
			gotStr := "nil"
			if got != nil {
				gotStr = strconv.Itoa(*got)
			}
			t.Errorf("publicImageWidth(%s, %s) = %s, want %s", c.typ, inStr, gotStr, wantStr)
		}
	}
}

// 自定义阶梯缺封顶档时，snap 会往上取更大档，必须再 min(cap) 兜底压回封顶值。
func TestPublicImageWidthSnapThenMinCap(t *testing.T) {
	t.Setenv("EMBY_THUMB_WIDTHS", "160,320,1280")
	s := testServer(t)
	cases := []struct {
		typ  string
		in   *int
		want int
	}{
		{"Primary", nil, 640},
		{"Primary", dimPtr(1280), 640},
		{"Primary", dimPtr(640), 640},
		{"Primary", dimPtr(300), 320},
		{"Backdrop", dimPtr(4000), 1280},
	}
	for _, c := range cases {
		got := s.publicImageWidth(c.typ, c.in)
		if got == nil {
			t.Errorf("publicImageWidth(%s, %v) = nil, want %d", c.typ, c.in, c.want)
			continue
		}
		if *got != c.want {
			t.Errorf("publicImageWidth(%s, %v) = %d, want %d（snap 后必须再 min(cap)）", c.typ, c.in, *got, c.want)
		}
	}
}

func TestPublicImageWidthSameForAnonAndAuthed(t *testing.T) {
	if os.Getenv("MB_TEST_DATABASE_URL") == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	t.Setenv("EMBY_THUMB_WIDTHS", "")
	s := imageCacheServer(t)
	ctx := context.Background()
	staff := &User{ID: 1, IsStaff: true}

	// 给公开库条目 g-open 补一张 2000x1125 的横版背景图源。
	backdrop := writeCoverImage(t, s.imageDir(), "ef/abcdef0123456789abcdef0123456789abcdef03.jpg", 2000, 1125)
	if _, err := s.store.pool.Exec(ctx, `UPDATE emby_items SET backdrop_path = $1 WHERE guid = 'g-open'`, backdrop); err != nil {
		t.Fatalf("update backdrop_path: %v", err)
	}

	get := func(t *testing.T, guid, typ, query string, user *User) *imgResp {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/emby/Items/"+guid+"/Images/"+typ+query, nil)
		resp, herr := s.itemImageImpl(req, map[string]string{"id": guid, "type": typ}, user)
		if herr != nil {
			t.Fatalf("itemImageImpl(%s/%s%s user=%v): %+v", guid, typ, query, user != nil, herr)
		}
		if resp == nil || resp.status != 200 {
			t.Fatalf("itemImageImpl(%s/%s%s user=%v) resp = %+v", guid, typ, query, user != nil, resp)
		}
		return resp
	}
	respBytes := func(t *testing.T, resp *imgResp) []byte {
		t.Helper()
		if len(resp.body) > 0 {
			return resp.body
		}
		if resp.filePath != "" {
			b, err := os.ReadFile(resp.filePath)
			if err != nil {
				t.Fatalf("read filePath %q: %v", resp.filePath, err)
			}
			return b
		}
		t.Fatal("response has neither body nor filePath")
		return nil
	}
	jpegWidth := func(t *testing.T, resp *imgResp) int {
		t.Helper()
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(respBytes(t, resp)))
		if err != nil {
			t.Fatalf("decode jpeg config: %v", err)
		}
		return cfg.Width
	}

	// ① 本地公开库 Primary / Backdrop：无 maxWidth 与超大 maxWidth 均匿名/登录同宽同字节。
	sameCases := []struct {
		name      string
		guid      string
		typ       string
		query     string
		wantWidth int
	}{
		{"公开 Primary 无 maxWidth", "g-open", "Primary", "?format=jpg", 640},
		{"公开 Primary maxWidth=1280 封顶 640", "g-open", "Primary", "?maxWidth=1280&format=jpg", 640},
		{"公开 Backdrop 无 maxWidth", "g-open", "Backdrop", "?format=jpg", 1280},
		{"公开 Backdrop maxWidth=1600 封顶 1280", "g-open", "Backdrop", "?maxWidth=1600&format=jpg", 1280},
		{"公开远程 Primary 无 maxWidth", "g-open-remote", "Primary", "?format=jpg", 640},
	}
	for _, c := range sameCases {
		anon := get(t, c.guid, c.typ, c.query, nil)
		auth := get(t, c.guid, c.typ, c.query, staff)
		if w := jpegWidth(t, anon); w != c.wantWidth {
			t.Errorf("%s：匿名宽度 = %d, want %d", c.name, w, c.wantWidth)
		}
		if w := jpegWidth(t, auth); w != c.wantWidth {
			t.Errorf("%s：登录宽度 = %d, want %d（同一 URL 必须与匿名一致）", c.name, w, c.wantWidth)
		}
		if !bytes.Equal(respBytes(t, anon), respBytes(t, auth)) {
			t.Errorf("%s：匿名与登录响应字节不一致（同一公开 URL 会串档）", c.name)
		}
		if anon.cacheControl != imgCacheControlPrivate || auth.cacheControl != imgCacheControlPrivate {
			t.Errorf("%s：Cache-Control 匿名=%q 登录=%q, want private", c.name, anon.cacheControl, auth.cacheControl)
		}
	}

	// ② 受限库：登录用户保持既有口径（不进共享缓存、不套公开库 640 封顶）。
	restricted := get(t, "g-restricted", "Primary", "?maxWidth=640&format=jpg", staff)
	if w := jpegWidth(t, restricted); w != 640 {
		t.Errorf("受限库登录 maxWidth=640 宽度 = %d, want 640（不应被公开库封顶）", w)
	}
	if restricted.cacheControl != imgCacheControlPrivate {
		t.Errorf("受限库 Cache-Control = %q, want private", restricted.cacheControl)
	}
	restrictedNoW := get(t, "g-restricted", "Primary", "?format=jpg", staff)
	if w := jpegWidth(t, restrictedNoW); w != 800 {
		t.Errorf("受限库登录无 maxWidth 宽度 = %d, want 800（原图，不封顶）", w)
	}
}
