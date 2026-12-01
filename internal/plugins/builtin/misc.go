package builtin

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/altmeta"
)

// 本文件是 tg-rankpush / tg-updatedigest / meta-bangumi 三个内置
// 插件的契约适配层（移植 cedar backend/plugins/builtin 对应模块）。
//
// rankpush / updatedigest 的推送本体（tg_bot.rankpush / playrank /
// updatedigest）已随第 6 步 S4 收编（internal/tgbot），tick 经
// Deps.Bot 执行真本体，DV-44 就此消项。错误口径对齐 cedar 适配
// 层：tick 内部异常只记日志、不外抛（与旧调度器同口径）；Bot
// 未注入属装配错误，响亮报错走宿主 error_hook。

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
	if m.deps.Bot == nil {
		return fmt.Errorf("tg_bot 本体未注入（Deps.Bot 为空）")
	}
	// 对齐 cedar tg_rankpush._tick：rankpush 与 playrank 同 tick
	// 串行、各异常只记日志（Go 侧 tick 本体内部已按发版口径记
	// 错，此处再兜一层 panic 隔离）。
	func() {
		defer func() { _ = recover() }()
		if actions := m.deps.Bot.RankpushTick(ctx, time.Now()); len(actions) > 0 {
			slog.Info("rankpush 调度动作", "actions", actions)
		}
	}()
	func() {
		defer func() { _ = recover() }()
		if actions := m.deps.Bot.PlayrankTick(ctx, time.Now()); len(actions) > 0 {
			slog.Info("playrank 调度动作", "actions", actions)
		}
	}()
	return nil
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
	if m.deps.Bot == nil {
		return fmt.Errorf("tg_bot 本体未注入（Deps.Bot 为空）")
	}
	func() {
		defer func() { _ = recover() }()
		if actions := m.deps.Bot.DigestTick(ctx, time.Now()); len(actions) > 0 {
			slog.Info("updatedigest 调度动作", "actions", actions)
		}
	}()
	return nil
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
