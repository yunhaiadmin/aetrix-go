package tmdb

import (
	"context"
	"strconv"
)

// 本文件是第 4 步 S3-D1（动态库）对 tmdb 客户端的增补：榜单三端点。
// 与 Python TmdbClient.trending / popular / top_rated 逐字对齐
// （路径与 page 参数），返回原始载荷（调用方取 results）。

// Trending 对应 trending(media_kind, window, page)：
// GET /trending/{media_kind}/{window}?page=N。
func (c *Client) Trending(ctx context.Context, mediaKind, window string, page int) (map[string]any, error) {
	return c.get(ctx, "/trending/"+mediaKind+"/"+window,
		map[string]string{"page": strconv.Itoa(page)})
}

// Popular 对应 popular(media_kind, page)：GET /{media_kind}/popular。
func (c *Client) Popular(ctx context.Context, mediaKind string, page int) (map[string]any, error) {
	return c.get(ctx, "/"+mediaKind+"/popular",
		map[string]string{"page": strconv.Itoa(page)})
}

// TopRated 对应 top_rated(media_kind, page)：GET /{media_kind}/top_rated。
func (c *Client) TopRated(ctx context.Context, mediaKind string, page int) (map[string]any, error) {
	return c.get(ctx, "/"+mediaKind+"/top_rated",
		map[string]string{"page": strconv.Itoa(page)})
}
