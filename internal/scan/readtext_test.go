package scan

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// ReadText 的 serve 与 cat 回落各一份独立超时预算：serve 挂满预算后
// cat 仍须拿到新鲜 ctx（#418 审查 P3，共用 ctx 时回落被饿死）。
func TestReadTextServeHangDoesNotStarveCatFallback(t *testing.T) {
	t.Setenv("SCAN_LIST_TIMEOUT_SEC", "5")
	serve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer serve.Close()
	rc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/operations/cat" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("nfo-body"))
	}))
	defer rc.Close()
	p := &RcloneProvider{
		cfg:  rcloneCfg{FS: "fs:", RCURL: rc.URL, ServeURL: serve.URL},
		http: &http.Client{},
	}
	start := time.Now()
	got, err := p.ReadText("movie/movie.nfo")
	if err != nil {
		t.Fatalf("ReadText err = %v, want cat fallback success", err)
	}
	if got != "nfo-body" {
		t.Fatalf("ReadText = %q, want nfo-body", got)
	}
	if elapsed := time.Since(start); elapsed > 12*time.Second {
		t.Fatalf("ReadText took %v, want bounded by two budgets", elapsed)
	}
}
