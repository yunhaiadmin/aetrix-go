package dynamiclibrary

import (
	"context"
	"fmt"
)

// ChartError 对应 dynamic_library.ChartError：榜单拉取失败，刷新按
// 失败处理、保留旧成员。
type ChartError struct{ Msg string }

func (e *ChartError) Error() string { return e.Msg }

// chartEntry 是榜单一项：(tmdb_id, 'movie'|'tv')。
type chartEntry struct {
	TMDBID string
	Kind   string
}

// chartFetcher 是榜单拉取的最小接口（*tmdb.Client 实现），便于
// 单测打桩。
type chartFetcher interface {
	Configured(ctx context.Context) bool
	Trending(ctx context.Context, mediaKind, window string, page int) (map[string]any, error)
	Popular(ctx context.Context, mediaKind string, page int) (map[string]any, error)
	TopRated(ctx context.Context, mediaKind string, page int) (map[string]any, error)
}

// fetchChartPage 对应 _fetch_chart_page：拉一页原始 results。
func (r *Runner) fetchChartPage(ctx context.Context, sourceID, mediaKind, window string, page int) ([]map[string]any, error) {
	if r.tmdb == nil || !r.tmdb.Configured(ctx) {
		return nil, &ChartError{Msg: "TMDB 未配置 API Key，榜单不可用"}
	}
	var data map[string]any
	var err error
	switch sourceID {
	case "tmdb_trending":
		w := window
		if w == "" {
			w = "week"
		}
		data, err = r.tmdb.Trending(ctx, mediaKind, w, page)
	case "tmdb_popular":
		data, err = r.tmdb.Popular(ctx, mediaKind, page)
	case "tmdb_top_rated":
		data, err = r.tmdb.TopRated(ctx, mediaKind, page)
	default:
		return nil, &ChartError{Msg: "榜单源未接入：" + sourceID}
	}
	if err != nil {
		return nil, &ChartError{Msg: fmt.Sprintf("榜单请求失败：%v", err)}
	}
	rawResults, ok := data["results"].([]any)
	if data == nil || !ok {
		return nil, &ChartError{Msg: "榜单返回为空"}
	}
	out := make([]map[string]any, 0, len(rawResults))
	for _, item := range rawResults {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// fetchChartEntries 对应 fetch_chart_entries：按规则拉满 pages 页，
// 返回有序 [(tmdb_id, kind)]（同 id 只留首次）。
func (r *Runner) fetchChartEntries(ctx context.Context, chart *chartRule) ([]chartEntry, error) {
	mediaKind := chart.MediaKind
	if mediaKind == "" {
		mediaKind = "all"
	}
	window := chart.Window
	if window == "" {
		window = "week"
	}
	pages := chart.Pages
	if pages < 1 {
		pages = 1
	}
	if pages > 5 {
		pages = 5
	}
	collect := func(kind string) ([]chartEntry, error) {
		var out []chartEntry
		for page := 1; page <= pages; page++ {
			hits, err := r.fetchChartPage(ctx, chart.Source, kind, window, page)
			if err != nil {
				return nil, err
			}
			for _, hit := range hits {
				idv, ok := hit["id"]
				if !ok || idv == nil {
					continue
				}
				mt := kind
				if s, ok := hit["media_type"].(string); ok && s != "" {
					mt = s
				}
				if mt != "movie" && mt != "tv" {
					continue
				}
				out = append(out, chartEntry{TMDBID: pyStr(idv), Kind: mt})
			}
		}
		return out, nil
	}

	var entries []chartEntry
	switch {
	case mediaKind == "movie" || mediaKind == "tv":
		var err error
		entries, err = collect(mediaKind)
		if err != nil {
			return nil, err
		}
	case chart.Source == "tmdb_trending":
		var err error
		entries, err = collect("all")
		if err != nil {
			return nil, err
		}
	default:
		movies, err := collect("movie")
		if err != nil {
			return nil, err
		}
		shows, err := collect("tv")
		if err != nil {
			return nil, err
		}
		n := len(movies)
		if len(shows) > n {
			n = len(shows)
		}
		for i := 0; i < n; i++ {
			if i < len(movies) {
				entries = append(entries, movies[i])
			}
			if i < len(shows) {
				entries = append(entries, shows[i])
			}
		}
	}
	seen := map[chartEntry]bool{}
	deduped := []chartEntry{}
	for _, e := range entries {
		if !seen[e] {
			seen[e] = true
			deduped = append(deduped, e)
		}
	}
	if len(deduped) == 0 {
		return nil, &ChartError{Msg: "榜单返回为空"}
	}
	return deduped, nil
}
