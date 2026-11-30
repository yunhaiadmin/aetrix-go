package tmdb

import "context"

// 本文件是第 5 步 S2 的 EpisodeGroups / MissingEpisodes 支撑：
// 协议面要按 Python episode_groups.py 的原口径直接走「磁盘缓存
// → 未命中才 _get 回源 → 写回缓存」，故把客户端的通用 GET 与
// 详情缓存读写以薄封装导出。语义与 TmdbClient._get /
// tmdb_cache.load_details / save_details 逐项一致，不另立第二
// 套 TMDB 客户端或缓存格式。

// RawGet 对齐 TmdbClient._get：成功解析 → 数据；4xx 阴性 /
// 无密钥未配置 → (nil, nil)；瞬态（网络耗尽 / 5xx / 全 key
// 429 / 熔断 / 解析失败）→ error（对齐 TmdbTransientError 上抛）。
func (c *Client) RawGet(ctx context.Context, path string, params map[string]string) (map[string]any, error) {
	data, _, err := c.getWithStatus(ctx, path, params)
	if err != nil {
		return nil, err
	}
	return data, nil
}

// LoadDetailsCache 对齐 tmdb_cache.load_details：命中返回
// (true, 载荷)，未命中/过期/禁用返回 (false, nil)。命中顺带
// hits+1 写回（与 Python 同行为）。
func (c *Client) LoadDetailsCache(endpoint, id, lang string) (bool, any) {
	return c.cache.LoadDetails(endpoint, id, lang)
}

// SaveDetailsCache 对齐 tmdb_cache.save_details：写信封
// {at, v, hits, raw} 到同一磁盘缓存目录。
func (c *Client) SaveDetailsCache(endpoint, id string, data any, lang string, raw any) bool {
	return c.cache.SaveDetails(endpoint, id, data, lang, raw)
}
