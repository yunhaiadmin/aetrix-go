package readapi

// 人物图交付回归（2026-12-04 详情页演职头像全破图）：
//   - 根因：servePersonImage 只认本地落盘文件，而人物图没有任何
//     落盘管线（refreshperson 只写 DB 地址、janitor 巡检只管条目
//     海报），生产抽样落盘命中仅约 4%——其余全部 404，前端又无
//     @error 兜底，详情页演职人员整排破图。
//   - 修法：与条目图同口径（规格 §16 只读偏差）——未落盘时经
//     proxyRemoteImage 代理远程原图，代理失败/远程 >=400 才 404。
//
// 真库走 MB_TEST_DATABASE_URL 门控（未设自动 skip），与
// audit_null_scan_test 同口径。远程抓取用公网 IP 字面量地址
// （1.2.3.4，verifyOutboundURL 免 DNS 直接放行）＋桩 Transport，
// 不发真实网络请求。

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

const personImageDDL = `
	DROP TABLE IF EXISTS emby_people;
	CREATE TABLE emby_people (
		id bigint PRIMARY KEY, item_id bigint, name text, role text,
		image text, sort_order bigint, person_tmdb_id text);
	INSERT INTO emby_people
		(id, item_id, name, role, image, sort_order, person_tmdb_id)
	VALUES (1, 100, '未落盘演员', 'Actor', 'http://1.2.3.4/avatar-a.jpg', 0, ''),
		(2, 100, '远端已死演员', 'Actor', 'http://1.2.3.4/avatar-dead.jpg', 1, ''),
		(3, 100, '无图演员', 'Actor', '', 2, ''),
		(4, 100, '已落盘演员', 'Actor', 'http://1.2.3.4/avatar-landed.jpg', 3, '');`

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func personImagePool(t *testing.T) *pgxpool.Pool {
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
	if _, err := pool.Exec(ctx, personImageDDL); err != nil {
		t.Fatalf("setup schema: %v", err)
	}
	return pool
}

func jpegBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{120, 80, 40, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

// personImageServer 组装测试用 Server：图片目录指向空临时目录
// （落盘默认未命中），proxyClient 用桩 Transport 按 URL 回应。
func personImageServer(t *testing.T, pool *pgxpool.Pool, rt http.RoundTripper) *Server {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("EMBY_IMAGE_DIR", dir)
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return &Server{
		store:       &store{pool: pool},
		log:         slog.Default(),
		cfg:         cfg,
		proxyClient: &http.Client{Transport: rt},
	}
}

func stubOK(body []byte, called *bool) roundTripFunc {
	return func(r *http.Request) (*http.Response, error) {
		*called = true
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/jpeg"}},
			Body:       io.NopCloser(bytes.NewReader(body)),
		}, nil
	}
}

func dimPtr(v int) *int { return &v }

// 未落盘时必须代理出图（旧代码在此直接 404，即本次回归点），
// 且按 maxWidth 缩图后下发。
func TestServePersonImageProxiesWhenNotLanded(t *testing.T) {
	pool := personImagePool(t)
	called := false
	s := personImageServer(t, pool, stubOK(jpegBytes(t, 200, 200), &called))
	resp, herr := s.servePersonImage(context.Background(), "未落盘演员", dimPtr(96), nil, "jpg", imagePolicy(false, true))
	if herr != nil {
		t.Fatalf("servePersonImage: %v（未落盘人物图不许直接 404）", herr)
	}
	if !called {
		t.Fatal("proxy transport 未被调用，未落盘时应走代理兜底")
	}
	if resp.status != 200 || len(resp.body) == 0 {
		t.Fatalf("resp = status %d body %d bytes, want 200 + 非空", resp.status, len(resp.body))
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(resp.body))
	if err != nil {
		t.Fatalf("decode proxied body: %v", err)
	}
	if cfg.Width != 96 {
		t.Errorf("proxied width = %d, want 96（按 maxWidth 缩图）", cfg.Width)
	}
}

// 远程原图已死（>=400）时回 404，不许把错误页当图下发。
func TestServePersonImageRemoteDead404(t *testing.T) {
	pool := personImagePool(t)
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"text/html"}},
			Body:       io.NopCloser(bytes.NewReader([]byte("not found"))),
		}, nil
	})
	s := personImageServer(t, pool, rt)
	_, herr := s.servePersonImage(context.Background(), "远端已死演员", dimPtr(96), nil, "jpg", imagePolicy(false, true))
	if herr == nil || herr.Status != 404 {
		t.Fatalf("herr = %v, want 404", herr)
	}
}

// 无图/查无此人仍是 404（原口径不变），且不触发代理。
func TestServePersonImageNoImage404(t *testing.T) {
	pool := personImagePool(t)
	called := false
	s := personImageServer(t, pool, stubOK(jpegBytes(t, 10, 10), &called))
	for _, name := range []string{"无图演员", "不存在的人"} {
		if _, herr := s.servePersonImage(context.Background(), name, dimPtr(96), nil, "jpg", imagePolicy(false, true)); herr == nil || herr.Status != 404 {
			t.Errorf("%s: herr = %v, want 404", name, herr)
		}
	}
	if called {
		t.Error("无图人员不许触发代理抓取")
	}
}

// 已落盘时走本地文件，不许再走代理。
func TestServePersonImageLandedServedFromDisk(t *testing.T) {
	pool := personImagePool(t)
	called := false
	s := personImageServer(t, pool, stubOK(jpegBytes(t, 10, 10), &called))
	url := "http://1.2.3.4/avatar-landed.jpg"
	local := s.localPathFor(url)
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(local, jpegBytes(t, 200, 200), 0o644); err != nil {
		t.Fatalf("write landed file: %v", err)
	}
	resp, herr := s.servePersonImage(context.Background(), "已落盘演员", dimPtr(96), nil, "jpg", imagePolicy(false, true))
	if herr != nil {
		t.Fatalf("servePersonImage: %v", herr)
	}
	if resp.status != 200 {
		t.Fatalf("resp.status = %d, want 200", resp.status)
	}
	if called {
		t.Error("已落盘人物图不许再走代理")
	}
}
