package proto

import "testing"

// 字幕抽取缓存目录：显式 env 优先；EMBY_CACHE_DIR 次之。
// 无 env 时落 /data/subs（持久卷，容器重建不清空），无 /data 才回 /tmp。
func TestSubCacheDirEnv(t *testing.T) {
	t.Setenv("EMBY_SUBTITLE_DIR", "/custom/subs")
	t.Setenv("EMBY_CACHE_DIR", "/cache")
	if got := subCacheDir(); got != "/custom/subs" {
		t.Fatalf("EMBY_SUBTITLE_DIR: got %q", got)
	}
	t.Setenv("EMBY_SUBTITLE_DIR", "")
	if got := subCacheDir(); got != "/cache/subs" {
		t.Fatalf("EMBY_CACHE_DIR: got %q", got)
	}
}
