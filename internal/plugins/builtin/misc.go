package builtin

import (
	"context"
	"fmt"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/altmeta"
)

// 本文件是 tg-rankpush / tg-updatedigest / meta-bangumi 三个内置
// 插件的契约适配层（移植 cedar backend/plugins/builtin 对应模块）。
//
// rankpush / updatedigest 的推送本体（tg_bot.rankpush / playrank /
// updatedigest）属 TG 机器人本体，随第 6 步 S4 收编——S1 只落适配
// 层与状态面：tick 被调度器触发时响亮报错（走宿主 error_hook 记
// 本插件的错误计数），不静默假装执行（偏差登记 DV-44）。

// switchEnabled 对齐 rankpush/digest 的 _cfg + enabled 口径：
// store.read_value 直查（缺行回缺省 "true"、读失败回缺省），
// strip+lower 后不在 {"0","false","off","no"} 即开。
func (d *Deps) switchEnabled(ctx context.Context, key string) bool {
	v, err := d.Cfg.ReadValue(ctx, d.Pool, key, "true")
	if err != nil {
		v = "true"
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// ---------------- aetrix.tg-rankpush ----------------

type rankpushModule struct{ deps *Deps }

func (m *rankpushModule) Register(c *plugins.Context) error {
	c.Every("tick", 60.0, m.tick)
	c.Route("GET", "status", m.hStatus, "admin")
	return nil
}

func (m *rankpushModule) tick(ctx context.Context) error {
	return fmt.Errorf("tg_bot 本体（rankpush/playrank）未随 S1 移植，随 S4 收编")
}

func (m *rankpushModule) hStatus(ctx context.Context, req *plugins.Request) (int, any, error) {
	return 200, map[string]any{
		"rankpush_enabled": m.deps.switchEnabled(ctx, "bot_rankpush_enabled"),
	}, nil
}

// ---------------- aetrix.tg-updatedigest ----------------

type digestModule struct{ deps *Deps }

func (m *digestModule) Register(c *plugins.Context) error {
	c.Every("tick", 60.0, m.tick)
	c.Route("GET", "status", m.hStatus, "admin")
	return nil
}

func (m *digestModule) tick(ctx context.Context) error {
	return fmt.Errorf("tg_bot 本体（updatedigest）未随 S1 移植，随 S4 收编")
}

func (m *digestModule) hStatus(ctx context.Context, req *plugins.Request) (int, any, error) {
	return 200, map[string]any{
		"digest_enabled": m.deps.switchEnabled(ctx, "bot_update_digest_enabled"),
	}, nil
}

// ---------------- aetrix.meta-bangumi ----------------

type bangumiModule struct{ deps *Deps }

func (m *bangumiModule) Register(c *plugins.Context) error {
	cfg := altmeta.ConfigFunc(func(key, def string) string {
		return m.deps.Cfg.GetString(context.Background(), key, def)
	})
	return c.MetadataProvider(&bangumiProvider{cfg: cfg})
}

type bangumiProvider struct {
	cfg altmeta.ConfigFunc
}

func (p *bangumiProvider) SourceID() string { return "bangumi" }

func (p *bangumiProvider) Search(ctx context.Context, title string, year any, kind string) (any, error) {
	var y *int
	if year != nil {
		if n, ok := plugins.PyInt(year); ok {
			v := int(n)
			y = &v
		}
	}
	hit := altmeta.SearchBangumi(ctx, title, y, kind, altmeta.MinIntervalBangumi(p.cfg))
	if hit == nil {
		return nil, nil
	}
	return map[string]any{
		"id":             hit.ID,
		"title":          hit.Title,
		"original_title": hit.OriginalTitle,
		"year":           hit.Year,
		"image":          hit.Image,
		"type":           hit.Type,
		"url":            hit.URL,
	}, nil
}

func (p *bangumiProvider) Fetch(ctx context.Context, externalID string) (any, error) {
	rows := altmeta.FetchBangumiCharacters(ctx, fmt.Sprint(externalID),
		altmeta.MinIntervalBangumi(p.cfg))
	out := make([]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, map[string]any{
			"name":       r.Name,
			"role":       r.Role,
			"image":      r.Image,
			"sort_order": r.SortOrder,
			"person_id":  r.PersonID,
		})
	}
	return out, nil
}
