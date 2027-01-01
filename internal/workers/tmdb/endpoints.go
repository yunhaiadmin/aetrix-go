package tmdb

// 本文件补齐 enrich 族需要的 TMDB 客户端端点（第 4 步 S2）：
// aggregate_credits / season_poster / images_with_language /
// refresh_keys / poster_language。缓存口径与 Details 一致
// （L1 进程缓存 → L2 磁盘缓存 → HTTP），端点命名空间与 Python
// tmdb_cache 的 endpoint 名逐字一致，两边共用同一磁盘缓存目录时
// 不串味。

import (
	"context"
	"strconv"
	"strings"
)

// RefreshKeys 对应 tmdb_client.refresh_keys 的工人侧语义：强制失效
// settings 缓存，下一读立即重读 env/SystemConfig 的密钥（janitor
// 每轮调用，防工人进程长期拿空/旧钥匙跑——假完成 757 条的根因之一）。
func (c *Client) RefreshKeys(ctx context.Context) {
	c.mu.Lock()
	c.settings = nil
	c.mu.Unlock()
	_ = c.loadSettings(ctx)
}

// PosterLanguage 对应 poster_language()：海报语言偏好
// （SystemConfig tmdb_poster_language > system 跟随系统）。
func (c *Client) PosterLanguage(ctx context.Context) string {
	if c.sys != nil {
		if v, err := c.sys.Get(ctx, "tmdb_poster_language", ""); err == nil {
			v = strings.TrimSpace(v)
			if v == "system" || v == "original" || v == "zh-CN" {
				return v
			}
		}
	}
	return "system"
}

// TextFillOnly 对应 tmdb_text_fill_only()：TMDB 文字字段只填空、
// 不覆盖（env ENRICH_TMDB_TEXT_FILL_ONLY > SystemConfig
// enrich_tmdb_text_fill_only > 默认开；显式 "0" 回退覆盖）。
func (c *Client) TextFillOnly(ctx context.Context) bool {
	if v := strings.TrimSpace(c.cfg.Get("ENRICH_TMDB_TEXT_FILL_ONLY", "")); v != "" {
		return v != "0"
	}
	if c.sys != nil {
		if v, err := c.sys.Get(ctx, "enrich_tmdb_text_fill_only", ""); err == nil && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v) != "0"
		}
	}
	return true
}

// AggregateCredits 对应 aggregate_credits：剧集全剧演员表
// （GET /tv/{id}/aggregate_credits）。404 落持久阴性标记；
// 瞬态照旧抛 *ErrTransient。
func (c *Client) AggregateCredits(ctx context.Context, tmdbID string, lang ...string) (map[string]any, error) {
	lg := c.loadSettings(ctx).preferredLang
	if len(lang) > 0 && languageOptions[lang[0]] {
		lg = lang[0]
	}
	key := "aggregate_credits|tv|" + tmdbID + "|" + lg
	hasCast := func(v any) bool {
		m, ok := v.(map[string]any)
		if !ok {
			return false
		}
		_, ok = m["cast"].([]any)
		return ok
	}
	if v, ok := c.cacheGet(key); ok {
		if v == nil {
			return nil, nil
		}
		if hasCast(v) {
			return v.(map[string]any), nil
		}
	}
	hit, data := c.cache.LoadDetails("tv_aggregate_credits", tmdbID, lg)
	if hit {
		if isDetailsNegative(data) {
			c.cachePut(key, nil)
			return nil, nil
		}
		if hasCast(data) {
			c.cachePut(key, data)
			return data.(map[string]any), nil
		}
	}
	v, err, _ := fetchSF.Do(key, func() (any, error) {
		ctx, cancel := flightCtx(ctx)
		defer cancel()
		if v, ok := c.cacheGet(key); ok {
			if v == nil {
				return nil, nil
			}
			if hasCast(v) {
				return v.(map[string]any), nil
			}
		}
		resp, status, err := c.getWithStatus(ctx, "/tv/"+tmdbID+"/aggregate_credits",
			map[string]string{"language": lg})
		if err != nil {
			return nil, err
		}
		if status == 404 {
			c.cache.SaveDetailsNegative("tv_aggregate_credits", tmdbID, lg)
		}
		if resp != nil {
			if _, hasID := resp["id"]; hasID {
				c.cache.SaveDetails("tv_aggregate_credits", tmdbID, resp, lg, nil)
			}
		}
		c.cachePut(key, resp)
		return resp, nil
	})
	if err != nil {
		return nil, err
	}
	if m, ok := v.(map[string]any); ok {
		return m, nil
	}
	return nil, nil
}

// SeasonPoster 对应 season_poster：TMDB 季海报完整 URL；该季无独立
// 海报或 404 返回 ""；瞬态失败上抛 *ErrTransient。
func (c *Client) SeasonPoster(ctx context.Context, tmdbID string, seasonNumber int, lang ...string) (string, error) {
	tid := strings.TrimSpace(tmdbID)
	if tid == "" {
		return "", nil
	}
	var useLang string
	if len(lang) > 0 && languageOptions[lang[0]] {
		useLang = lang[0]
	}
	key := "season_poster|tv|" + tid + "|" + strconv.Itoa(seasonNumber)
	if useLang != "" {
		key += "|" + useLang
	}
	if v, ok := c.cacheGet(key); ok {
		if v == nil {
			return "", nil
		}
		if s, isStr := v.(string); isStr {
			return s, nil
		}
	}
	ident := tid + ":" + strconv.Itoa(seasonNumber)
	hit, data := c.cache.LoadDetails("tv_season", ident, useLang)
	if hit {
		if m, isMap := data.(map[string]any); isMap {
			if _, hasID := m["id"]; hasID {
				url := SeasonPosterURL(c.ImageBase(ctx), m)
				c.cachePut(key, url)
				return url, nil
			}
		}
	}
	reqLang := useLang
	if reqLang == "" {
		reqLang = c.loadSettings(ctx).preferredLang
	}
	// 单飞键带生效语言：useLang 为空时 L1 键不含语言，跨实例
	// 共享结果必须按实际请求语言分开，防串语言海报。
	v, err, _ := fetchSF.Do(key+"|"+reqLang, func() (any, error) {
		ctx, cancel := flightCtx(ctx)
		defer cancel()
		if v, ok := c.cacheGet(key); ok {
			if v == nil {
				return "", nil
			}
			if s, isStr := v.(string); isStr {
				return s, nil
			}
		}
		if hit, data := c.cache.LoadDetails("tv_season", ident, useLang); hit {
			if m, isMap := data.(map[string]any); isMap {
				if _, hasID := m["id"]; hasID {
					url := SeasonPosterURL(c.ImageBase(ctx), m)
					c.cachePut(key, url)
					return url, nil
				}
			}
		}
		resp, err := c.get(ctx, "/tv/"+tid+"/season/"+strconv.Itoa(seasonNumber),
			map[string]string{"language": reqLang})
		if err != nil {
			return "", err
		}
		if resp != nil {
			if _, hasID := resp["id"]; hasID {
				c.cache.SaveDetails("tv_season", ident, resp, useLang, nil)
			}
		}
		url := SeasonPosterURL(c.ImageBase(ctx), resp)
		c.cachePut(key, url)
		return url, nil
	})
	if err != nil {
		return "", err
	}
	if s, ok := v.(string); ok {
		return s, nil
	}
	return "", nil
}

// ImagesWithLanguage 对应 images_with_language：按语言偏好取图片。
// posterPref 为调用方按条目所属库解析好的海报语言（库级优先），
// 传 "" 时用全局 PosterLanguage。pref=system 且 textlessFirst 关 →
// 返回 nil（用 details 默认图，不额外请求）；system＋textlessFirst
// 开 → 单独取一次无文字海报（image_lang="null"）。
func (c *Client) ImagesWithLanguage(ctx context.Context, tmdbID, kind string, imageLang *string, posterPref string, textlessFirst bool) (map[string]any, error) {
	lang := ""
	if imageLang != nil {
		lang = *imageLang
	} else {
		pref := posterPref
		if pref != "system" && pref != "original" && pref != "zh-CN" {
			pref = c.PosterLanguage(ctx)
		}
		if pref == "system" {
			if !textlessFirst {
				return nil, nil
			}
			lang = "null"
		} else if pref == "original" {
			lang = "en,null"
		} else {
			lang = "zh-CN,null"
		}
	}
	endpoint := "movie"
	if kind == "series" {
		endpoint = "tv"
	}
	hit, cached := c.cache.LoadDetails(endpoint+"_images", tmdbID, lang)
	if hit {
		if m, isMap := cached.(map[string]any); isMap {
			return m, nil
		}
	}
	// 冷并发单飞：同条目同语言只回源一次；失败按 Python 口径
	// 吞为 nil 共享给等待者，下一次调用再重试（不落阴性缓存）。
	v, _, _ := fetchSF.Do("images|"+endpoint+"|"+tmdbID+"|"+lang, func() (any, error) {
		ctx, cancel := flightCtx(ctx)
		defer cancel()
		if hit, cached := c.cache.LoadDetails(endpoint+"_images", tmdbID, lang); hit {
			if m, isMap := cached.(map[string]any); isMap {
				return m, nil
			}
		}
		data, err := c.get(ctx, "/"+endpoint+"/"+tmdbID+"/images",
			map[string]string{"include_image_language": lang})
		if err != nil {
			return nil, nil // Python 口径：异常吞掉返回 None
		}
		if data != nil {
			c.cache.SaveDetails(endpoint+"_images", tmdbID, data, lang, nil)
		}
		return data, nil
	})
	if m, ok := v.(map[string]any); ok {
		return m, nil
	}
	return nil, nil
}
