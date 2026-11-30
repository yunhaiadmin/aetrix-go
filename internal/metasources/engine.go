package metasources

import (
	"context"
	"fmt"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/tmdb"
)

// 采集引擎：复刻 metasources/engine.py 的 collect / _fetch_one /
// _relay_tmdb / _relay_douban / _attach_bangumi_cast。
// 三条规则：按顺序取字段、单源失败不中断、外部 ID 合并。

// selfFeeding 在自己的请求层喂熔断的源，引擎不再重复喂。
var selfFeeding = map[string]bool{"tmdb": true, "douban": true, "bangumi": true}

// CollectOptions 对应 collect 的 limit/only/ignore_switch/imdb_id。
type CollectOptions struct {
	Limit        *int
	Only         string
	IgnoreSwitch bool
	ImdbID       string
}

// Collect 按配置顺序采集一条，返回归并后的字段与逐源结果。
// 总开关关掉时直接返回空结果，不发任何网络请求。
func (d *Deps) Collect(ctx context.Context, snap *Snapshot, title string, year *int, kind string, opts CollectOptions) *CollectResult {
	result := &CollectResult{
		Fields:        map[string]any{},
		ExternalIDs:   map[string]string{},
		PreferChinese: snap.PreferChinese,
	}
	if !snap.Enabled && !opts.IgnoreSwitch {
		return result
	}
	var targets []SourceConfig
	if opts.Only != "" {
		for _, s := range snap.Sources {
			if s.ID == opts.Only {
				targets = append(targets, s)
			}
		}
	} else {
		targets = append(targets, snap.Sources...)
	}
	if opts.Limit != nil {
		n := *opts.Limit
		if n < 0 {
			n = 0
		}
		if n < len(targets) {
			targets = targets[:n]
		}
	}
	var hits []*Hit
	started := d.now()
	asked := 0
	for i := range targets {
		sourceCfg := &targets[i]
		spec := d.SpecByID(sourceCfg.ID)
		label := sourceCfg.ID
		if spec != nil {
			label = spec.Label
		}
		if opts.Only == "" {
			if !sourceCfg.Enabled {
				result.Outcomes = append(result.Outcomes, SourceOutcome{Source: sourceCfg.ID, Label: label, Skipped: "已在后台关闭"})
				continue
			}
			if sourceCfg.NeedsKey() {
				result.Outcomes = append(result.Outcomes, SourceOutcome{Source: sourceCfg.ID, Label: label, Skipped: "需要密钥但一个都没配"})
				continue
			}
			if sourceCfg.ID == "douban" && !d.doubanSwitchOn(ctx) {
				result.Outcomes = append(result.Outcomes, SourceOutcome{Source: sourceCfg.ID, Label: label, Skipped: "豆瓣开关已关闭，已跳过"})
				continue
			}
			if sourceCfg.ID == "douban" && d.doubanBannedNow() {
				result.Outcomes = append(result.Outcomes, SourceOutcome{Source: sourceCfg.ID, Label: label, Skipped: "豆瓣封禁中，已跳过"})
				continue
			}
			if asked >= MaxSources {
				result.Outcomes = append(result.Outcomes, SourceOutcome{Source: sourceCfg.ID, Label: label, Skipped: fmt.Sprintf("本轮最多问 %d 个源，已达上限", MaxSources)})
				continue
			}
		}
		if d.now().Sub(started).Seconds() > CollectTimeout {
			result.Outcomes = append(result.Outcomes, SourceOutcome{Source: sourceCfg.ID, Label: label, Skipped: "本轮时间预算用尽，后面的源没问"})
			continue
		}
		if opts.Only == "" && !selfFeeding[sourceCfg.ID] && !tmdb.SharedAllow(sourceCfg.ID) {
			result.Outcomes = append(result.Outcomes, SourceOutcome{Source: sourceCfg.ID, Label: label, Skipped: "源熔断中，已跳过"})
			continue
		}
		began := d.now()
		asked++
		hit, err := d.fetchOne(ctx, sourceCfg, title, year, kind)
		elapsed := int(d.now().Sub(began).Milliseconds())
		if err != nil {
			result.Outcomes = append(result.Outcomes, SourceOutcome{
				Source: sourceCfg.ID, Label: label, OK: false,
				Error: truncateRunes(errText(err), 200), ElapsedMs: elapsed,
			})
			continue
		}
		if hit == nil {
			result.Outcomes = append(result.Outcomes, SourceOutcome{Source: sourceCfg.ID, Label: label, OK: true, Hit: false, ElapsedMs: elapsed})
			continue
		}
		hits = append(hits, hit)
		result.Outcomes = append(result.Outcomes, SourceOutcome{Source: sourceCfg.ID, Label: label, OK: true, Hit: true, ElapsedMs: elapsed})
	}
	hits = d.relayTMDB(ctx, result, hits, targets, title, year, kind, opts.Only)
	hits = d.relayDouban(ctx, result, hits, targets, title, year, kind, opts)
	Merge(result, hits)
	d.attachBangumiCast(ctx, result, kind)
	return result
}

func (d *Deps) doubanSwitchOn(ctx context.Context) bool {
	if d == nil || d.DoubanEnabled == nil {
		return false // 读不到配置时 fail-closed（_douban_switch_on 口径）
	}
	return d.DoubanEnabled(ctx)
}

func (d *Deps) doubanBannedNow() bool {
	if d == nil || d.DoubanBanned == nil {
		return false
	}
	return d.DoubanBanned()
}

func errText(err error) string {
	if se, ok := err.(*SourceError); ok {
		return se.Message
	}
	return fmt.Sprintf("%T: %s", err, err.Error())
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// fetchOne 问一个源（_fetch_one）：失败抛错由调用方隔离；
// 成败顺手喂熔断（自喂源跳过、预检失败不喂只归还半开名额）。
func (d *Deps) fetchOne(ctx context.Context, sourceCfg *SourceConfig, title string, year *int, kind string) (*Hit, error) {
	feeding := !selfFeeding[sourceCfg.ID]
	spec := d.SpecByID(sourceCfg.ID)
	if spec == nil {
		if feeding {
			tmdb.SharedReleaseProbe(sourceCfg.ID)
		}
		return nil, NewPrecheckError("未知数据源")
	}
	pool := PoolFor(sourceCfg.ID, sourceCfg.Keys)
	gate := NewRateGate(sourceCfg.ID, sourceCfg.Rate)
	if spec.RequiresKey && !pool.Usable() {
		if feeding {
			tmdb.SharedReleaseProbe(sourceCfg.ID)
		}
		return nil, NewPrecheckError("没有可用密钥")
	}
	hit, err := spec.Search(ctx, title, year, kind, pool, gate)
	if err != nil {
		if feeding {
			if se, ok := err.(*SourceError); ok {
				if se.CountFailure {
					status := 0
					if se.Status != nil {
						status = *se.Status
					}
					tmdb.SharedRecordFailure(sourceCfg.ID, status, se.Message)
				} else {
					tmdb.SharedReleaseProbe(sourceCfg.ID)
				}
			} else {
				tmdb.SharedRecordFailure(sourceCfg.ID, 0, errText(err))
			}
		}
		return nil, err
	}
	if feeding {
		tmdb.SharedRecordSuccess(sourceCfg.ID)
	}
	return hit, nil
}

// relayTMDB 原名接力 + IMDb 精确落点（_relay_tmdb），返回追加后的 hits。
func (d *Deps) relayTMDB(ctx context.Context, result *CollectResult, hits []*Hit, targets []SourceConfig, title string, year *int, kind string, only string) []*Hit {
	if only != "" {
		return hits
	}
	for _, h := range hits {
		if h.ExternalIDs["tmdb"] != "" {
			return hits
		}
	}
	var tmdbCfg *SourceConfig
	for i := range targets {
		if targets[i].ID == "tmdb" {
			tmdbCfg = &targets[i]
			break
		}
	}
	if tmdbCfg == nil || !tmdbCfg.Enabled || tmdbCfg.NeedsKey() {
		return hits
	}
	// 桥一：原名再搜
	tried := map[string]bool{}
	for _, hit := range hits {
		original := strings.TrimSpace(hit.OriginalTitle)
		if original == "" || tried[original] {
			continue
		}
		tried[original] = true
		if NormTitle(original) == NormTitle(title) {
			continue
		}
		began := d.now()
		relayHit, err := d.fetchOne(ctx, tmdbCfg, original, year, kind)
		if err != nil {
			continue
		}
		if relayHit != nil {
			hits = append(hits, relayHit)
			result.Outcomes = append(result.Outcomes, SourceOutcome{
				Source: "tmdb", Label: "TMDB（原名接力）", OK: true, Hit: true,
				ElapsedMs: int(d.now().Sub(began).Milliseconds()),
			})
			return hits
		}
	}
	// 桥二：IMDb 精确落点（编号来源须过标题一致性门）
	knownTitles := []string{title}
	for _, h := range hits {
		if h.OriginalTitle != "" {
			knownTitles = append(knownTitles, h.OriginalTitle)
		}
	}
	var imdb string
	for _, h := range hits {
		cand := h.ExternalIDs["imdb"]
		if cand == "" {
			continue
		}
		for _, t := range knownTitles {
			if TitleConsistent(t, h.Title) {
				imdb = cand
				break
			}
		}
		if imdb != "" {
			break
		}
	}
	if imdb == "" {
		return hits
	}
	began := d.now()
	pool := PoolFor(tmdbCfg.ID, tmdbCfg.Keys)
	gate := NewRateGate(tmdbCfg.ID, tmdbCfg.Rate)
	relayHit, err := d.FindTMDBByImdb(ctx, imdb, year, kind, pool, gate)
	if err != nil || relayHit == nil {
		return hits
	}
	hits = append(hits, relayHit)
	result.Outcomes = append(result.Outcomes, SourceOutcome{
		Source: "tmdb", Label: "TMDB（IMDb 接力）", OK: true, Hit: true,
		ElapsedMs: int(d.now().Sub(began).Milliseconds()),
	})
	return hits
}

// relayDouban IMDb → 豆瓣桥（_relay_douban），返回追加后的 hits。
func (d *Deps) relayDouban(ctx context.Context, result *CollectResult, hits []*Hit, targets []SourceConfig, title string, year *int, kind string, opts CollectOptions) []*Hit {
	if opts.Only != "" {
		return hits
	}
	for _, h := range hits {
		if h.ExternalIDs["douban"] != "" {
			return hits
		}
	}
	var doubanCfg *SourceConfig
	for i := range targets {
		if targets[i].ID == "douban" {
			doubanCfg = &targets[i]
			break
		}
	}
	if doubanCfg == nil || !doubanCfg.Enabled {
		return hits
	}
	if d.DoubanEnabled != nil && !d.DoubanEnabled(ctx) {
		return hits
	}
	if d.doubanBannedNow() {
		return hits
	}
	imdb := strings.TrimSpace(opts.ImdbID)
	if imdb == "" {
		knownTitles := []string{title}
		for _, h := range hits {
			if h.OriginalTitle != "" {
				knownTitles = append(knownTitles, h.OriginalTitle)
			}
		}
		for _, h := range hits {
			cand := h.ExternalIDs["imdb"]
			if cand == "" {
				continue
			}
			ok := false
			for _, t := range knownTitles {
				if TitleConsistent(t, h.Title) {
					ok = true
					break
				}
			}
			if ok {
				imdb = cand
				break
			}
		}
	}
	if imdb == "" {
		return hits
	}
	began := d.now()
	found, err := d.frodo().FindByImdb(ctx, imdb, year, kind)
	if err != nil || found == nil || found.ID == "" {
		return hits
	}
	hits = append(hits, &Hit{
		Source:        "douban",
		Title:         found.Title,
		OriginalTitle: found.OriginalTitle,
		Overview:      found.Overview,
		Genres:        found.Genres,
		Rating:        found.Rating,
		Year:          found.Year,
		Poster:        strPtrOrNil(found.Image),
		Lang:          "zh",
		ExternalIDs:   map[string]string{"douban": found.ID, "imdb": imdb},
	})
	result.Outcomes = append(result.Outcomes, SourceOutcome{
		Source: "douban", Label: "豆瓣（IMDb 桥）", OK: true, Hit: true,
		ElapsedMs: int(d.now().Sub(began).Milliseconds()),
	})
	return hits
}

// attachBangumiCast 归并后补演员（_attach_bangumi_cast）。
func (d *Deps) attachBangumiCast(ctx context.Context, result *CollectResult, kind string) {
	if len(result.Cast) > 0 || (kind != "series" && kind != "movie") {
		return
	}
	bgm := result.ExternalIDs["bangumi"]
	if bgm == "" {
		return
	}
	rows := FetchBangumiCast(ctx, bgm)
	if len(rows) > 0 {
		result.Cast = rows
	}
}
