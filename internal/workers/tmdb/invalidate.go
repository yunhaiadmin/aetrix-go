package tmdb

// invalidate.go：搜索缓存失效（对应 tmdb_cache.invalidate_search）。
// 回捞/管理员重试时删掉指定搜索的 L2 磁盘缓存（含阴性结果），
// 保证下轮补搜真打 TMDB 而不是命中旧阴性。best-effort：失败静默。

import (
	"context"
	"os"
)

// InvalidateSearch 删除 (name, year, kind) 在首选语言下的搜索磁盘缓存。
func (c *Client) InvalidateSearch(ctx context.Context, name string, year *int, kind string) {
	if c.cache == nil || !c.cache.enabled() {
		return
	}
	endpoint := "movie"
	if kind == "series" {
		endpoint = "tv"
	}
	y := 0
	if year != nil {
		y = *year
	}
	lang := c.PreferredLanguage(ctx)
	_ = os.Remove(c.cache.keyPath(endpoint, normTextBase(name), y, lang))
}
