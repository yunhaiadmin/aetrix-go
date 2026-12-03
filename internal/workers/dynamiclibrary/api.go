// api.go 是给 biz 管理面端点的导出包装（普查补迁 2026-12-03）：
// Python portal 的动态库端点直接调 dynamic_library.refresh_library /
// compute_members / sources_payload，Go 侧对应实现都在本包内但原为
// 工人内部口径，这里只做薄封装，不改工人语义。

package dynamiclibrary

import "context"

// MemberPreview 是 compute_members 成员一行的导出形态。
type MemberPreview struct {
	ItemID int64
	Rank   int
	Source string
}

// Stats 是 refreshStats 的导出形态（键口径与 Python stats dict 一致）。
type Stats struct {
	ChartReturned int
	MatchedLocal  int
	AfterFilters  int
	Total         int
}

// RefreshByID 对应 refresh_library(db, lib)：按 id 载库行后走
// RefreshLibrary(claim=true)。库不存在时按 not_dynamic 跳过返回
// （端点侧都先查过库行，此分支只作兜底）。
func (r *Runner) RefreshByID(ctx context.Context, id int64) (*RefreshResult, error) {
	lib, err := r.loadLibrary(ctx, id)
	if err != nil {
		return nil, err
	}
	if lib == nil {
		return &RefreshResult{Status: "skipped", Reason: "not_dynamic"}, nil
	}
	return r.RefreshLibrary(ctx, lib, true)
}

// ResultStats 把 RefreshResult 的统计转成导出形态（无统计时 nil）。
func ResultStats(res *RefreshResult) *Stats {
	if res == nil || res.Stats == nil {
		return nil
	}
	return &Stats{
		ChartReturned: res.Stats.ChartReturned,
		MatchedLocal:  res.Stats.MatchedLocal,
		AfterFilters:  res.Stats.AfterFilters,
		Total:         res.Stats.Total,
	}
}

// PreviewMembers 对应 preview 端点对 compute_members 的用法：
// 纯计算不写库；榜单失败回 *ChartError（调用方转 400 原文）。
func (r *Runner) PreviewMembers(ctx context.Context, rule *Rule) ([]MemberPreview, Stats, error) {
	res, err := r.ComputeMembers(ctx, rule)
	if err != nil {
		return nil, Stats{}, err
	}
	out := make([]MemberPreview, 0, len(res.Members))
	for _, m := range res.Members {
		out = append(out, MemberPreview{ItemID: m.ItemID, Rank: m.Rank, Source: m.Source})
	}
	return out, Stats{
		ChartReturned: res.Stats.ChartReturned,
		MatchedLocal:  res.Stats.MatchedLocal,
		AfterFilters:  res.Stats.AfterFilters,
		Total:         res.Stats.Total,
	}, nil
}

// ChartSourceInfo 是 chart_sources() 一行的导出形态。
type ChartSourceInfo struct {
	ID         string
	Name       string
	Available  bool
	Reason     string // "" 对应 Python 的 None
	MediaKinds []string
	Windows    []string
}

// ChartSources 对应 chart_sources()：可用性按当前 TMDB 配置判定。
func (r *Runner) ChartSources(ctx context.Context) []ChartSourceInfo {
	configured := r.tmdb != nil && r.tmdb.Configured(ctx)
	defs := chartSources(configured)
	out := make([]ChartSourceInfo, 0, len(defs))
	for _, d := range defs {
		windows := d.Windows
		if windows == nil {
			windows = []string{}
		}
		out = append(out, ChartSourceInfo{
			ID: d.ID, Name: d.Name, Available: d.Available,
			Reason: d.Reason, MediaKinds: d.MediaKinds, Windows: windows,
		})
	}
	return out
}

// TMDBConfigured 供端点侧 NormalizeRule 的 tmdb_configured 入参。
func (r *Runner) TMDBConfigured(ctx context.Context) bool {
	return r.tmdb != nil && r.tmdb.Configured(ctx)
}

// RuleChart 暴露规范化规则的榜单段（biz 拼规范化 dict 时用）。
func RuleChart(rule *Rule) (source, mediaKind, window string, pages int, ok bool) {
	if rule == nil || rule.Chart == nil {
		return "", "", "", 0, false
	}
	return rule.Chart.Source, rule.Chart.MediaKind, rule.Chart.Window, rule.Chart.Pages, true
}
