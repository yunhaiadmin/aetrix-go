package tgbot

import (
	"fmt"
	"testing"
)

// TestPhotoFileIDCacheBounded 钉住 M-2：file_id 缓存有条目上限，
// 超限淘汰最早插入项；forget 同步清理顺序表不误删后续同路径项。
func TestPhotoFileIDCacheBounded(t *testing.T) {
	photoFileIDMu.Lock()
	oldCache, oldOrder := photoFileIDCache, photoFileIDOrder
	photoFileIDCache = map[string]string{}
	photoFileIDOrder = nil
	photoFileIDMu.Unlock()
	defer func() {
		photoFileIDMu.Lock()
		photoFileIDCache, photoFileIDOrder = oldCache, oldOrder
		photoFileIDMu.Unlock()
	}()

	result := func(fid string) map[string]any {
		return map[string]any{"photo": []any{map[string]any{"file_id": fid}}}
	}
	for i := 0; i < photoFileIDCacheMaxEntries+10; i++ {
		p := fmt.Sprintf("/p/%d.jpg", i)
		rememberPhotoFileID(p, result("fid-"+p))
	}
	photoFileIDMu.Lock()
	n := len(photoFileIDCache)
	photoFileIDMu.Unlock()
	if n > photoFileIDCacheMaxEntries {
		t.Fatalf("cache size = %d, want <= %d", n, photoFileIDCacheMaxEntries)
	}
	if got := cachedPhotoFileID("/p/0.jpg"); got != "" {
		t.Errorf("earliest entry should be evicted, got %q", got)
	}
	last := fmt.Sprintf("/p/%d.jpg", photoFileIDCacheMaxEntries+9)
	if got := cachedPhotoFileID(last); got != "fid-"+last {
		t.Errorf("newest entry = %q", got)
	}
	// forget 后同路径重新插入，不应被过期顺序表误删。
	forgetPhotoFileID(last)
	if got := cachedPhotoFileID(last); got != "" {
		t.Errorf("forgotten entry still present: %q", got)
	}
	rememberPhotoFileID(last, result("fid-2"))
	rememberPhotoFileID("/p/extra.jpg", result("fid-extra"))
	if got := cachedPhotoFileID(last); got != "fid-2" {
		t.Errorf("re-added entry = %q, want fid-2", got)
	}
}
