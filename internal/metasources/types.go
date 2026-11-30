// Package metasources 复刻 cedar-stack backend/emby_server/metasources/：
// 多源元数据采集（按字段先到先得合并、单源失败隔离、外部 ID 合并、
// TMDB 原名/IMDb 接力、豆瓣 IMDb 桥、Bangumi 演员补拉）。
package metasources

import (
	"context"
	"strings"
)

// SourceError 这一源这次失败（sources.SourceError）。
// CountFailure=false 表示预检类失败（没配密钥等），不喂熔断计数。
type SourceError struct {
	Message      string
	Status       *int
	CountFailure bool
}

func (e *SourceError) Error() string { return e.Message }

func NewSourceError(msg string) *SourceError {
	return &SourceError{Message: msg, CountFailure: true}
}

func NewPrecheckError(msg string) *SourceError {
	return &SourceError{Message: msg, CountFailure: false}
}

func NewStatusError(msg string, status int) *SourceError {
	return &SourceError{Message: msg, Status: &status, CountFailure: true}
}

// Hit 归一化后的命中（sources.Hit）。
type Hit struct {
	Source        string
	Title         string
	OriginalTitle string
	Overview      string
	Genres        []string
	Rating        *float64
	Year          *int
	Poster        *string
	Lang          string
	ExternalIDs   map[string]string
	KindHint      string
}

// Has 字段是否有值（str 看 strip 非空、list 看非空、其余看非 nil）。
func (h *Hit) Has(field string) bool {
	switch field {
	case "title":
		return strings.TrimSpace(h.Title) != ""
	case "original_title":
		return strings.TrimSpace(h.OriginalTitle) != ""
	case "overview":
		return strings.TrimSpace(h.Overview) != ""
	case "genres":
		return len(h.Genres) > 0
	case "rating":
		return h.Rating != nil
	case "year":
		return h.Year != nil
	case "poster":
		return h.Poster != nil
	}
	return false
}

// Field 取字段值（合并用）。
func (h *Hit) Field(name string) any {
	switch name {
	case "title":
		return h.Title
	case "original_title":
		return h.OriginalTitle
	case "overview":
		return h.Overview
	case "genres":
		return h.Genres
	case "rating":
		return h.Rating
	case "year":
		return h.Year
	case "poster":
		return h.Poster
	}
	return nil
}

// SourceSpec 源的静态元信息（sources.SourceSpec）。
type SourceSpec struct {
	ID          string
	Label       string
	RequiresKey bool
	Lang        string
	Note        string
	ApplyURL    string
	ApplyHint   string
	KeyStorage  string
	Search      SearchFunc
}

// SearchFunc 一个源的搜索实现（_fetch_one 经 keypool/gate 调用）。
type SearchFunc func(ctx context.Context, title string, year *int, kind string, pool *KeyPool, gate *RateGate) (*Hit, error)

// SourceConfig 一个源的运行配置（config.SourceConfig）。
type SourceConfig struct {
	ID          string
	Label       string
	Enabled     bool
	RequiresKey bool
	Lang        string
	Keys        []string
	Rate        float64 // 两次请求最小间隔秒数，0 = 不限
	KeyStorage  string
}

// NeedsKey 需要密钥但一个都没配（这一源这次不参与）。
func (c *SourceConfig) NeedsKey() bool { return c.RequiresKey && len(c.Keys) == 0 }

// Snapshot 一次采集用的完整配置快照（config.Snapshot）。
type Snapshot struct {
	Enabled          bool
	PreferChinese    bool
	Sources          []SourceConfig
	TMDBMissFallback bool
}

// Ordered 这一轮真正要采集的源（开关 + 密钥条件已过滤）。
func (s *Snapshot) Ordered() []SourceConfig {
	var out []SourceConfig
	for _, src := range s.Sources {
		if src.Enabled && !src.NeedsKey() {
			out = append(out, src)
		}
	}
	return out
}

// ByID 按 id 取源配置。
func (s *Snapshot) ByID(id string) *SourceConfig {
	for i := range s.Sources {
		if s.Sources[i].ID == id {
			return &s.Sources[i]
		}
	}
	return nil
}

// SourceOutcome 一个源这一轮的结果（engine.SourceOutcome）。
type SourceOutcome struct {
	Source    string `json:"source"`
	Label     string `json:"label"`
	OK        bool   `json:"ok"`
	Hit       bool   `json:"hit"`
	Error     string `json:"error"`
	ElapsedMs int    `json:"elapsed_ms"`
	Skipped   string `json:"skipped"`
}

// CollectResult 一轮采集的完整结论（engine.CollectResult）。
type CollectResult struct {
	Fields        map[string]any    `json:"fields"`
	ExternalIDs   map[string]string `json:"external_ids"`
	Outcomes      []SourceOutcome   `json:"outcomes"`
	PreferChinese bool              `json:"prefer_chinese"`
	PrimarySrc    string            `json:"primary"`
	Cast          []CastRow         `json:"cast"`
}

// Primary 哪个源赢了标题（空 = 都没命中）。
func (r *CollectResult) Primary() string {
	if r.PrimarySrc != "" {
		return r.PrimarySrc
	}
	if len(r.Outcomes) > 0 && r.Outcomes[0].Hit {
		return r.Outcomes[0].Source
	}
	return ""
}

// CastRow 演职员行（与 TMDB cast_list 同形状）。
type CastRow struct {
	Name      string `json:"name"`
	Role      string `json:"role"`
	Image     string `json:"image"`
	SortOrder int    `json:"sort_order"`
	PersonID  string `json:"person_id"`
}
