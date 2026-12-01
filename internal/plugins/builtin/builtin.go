// Package builtin 是 cedar backend/plugins/builtin 的 Go 形态：五个
// 内置插件的清单与模块。清单 JSON 字面量按 Python dict 的键序与
// json.dumps(ensure_ascii=False) 形态逐字转写（sync_builtin 落库的
// manifest_json 与之一致）。
package builtin

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
	"github.com/yunhaiadmin/aetrix-go/internal/tgbot"
)

// Deps 是内置插件模块的组合根依赖。
type Deps struct {
	Pool      *pgxpool.Pool
	Cfg       *bizcfg.Reader
	Proactive *tgbot.Proactive
	// Bot 是 tg_bot 本体（S4 接线）：rankpush/updatedigest 两
	// 插件的 tick 本体经它执行；未注入时 tick 响亮报错。
	Bot *tgbot.Bot
}

var manifestLiterals = []string{
	`{"id": "aetrix.proactive-notify", "name": "TG 主动播报", "version": "1.0.0", "core_api": ">=1.0 <2.0", "runtime": "inprocess", "description": "求片到货与转存终态的 TG 私聊播报：订阅到货/转存事件入队，后台定时冲刷发送（试点迁移自 tg_bot.proactive）。", "author": "Aetrix", "capabilities": ["routes", "events", "tasks"], "permissions": ["events:seek.fulfilled", "events:transfer.terminal", "notify:telegram"], "config_spec": [], "default_enabled": true}`,
	`{"id": "aetrix.tg-rankpush", "name": "TG 榜单推送", "version": "1.0.0", "core_api": ">=1.0 <2.0", "runtime": "inprocess", "description": "TG 群观影榜与播放榜的定时推送（试点迁移自 tg_bot.scheduler 的两个独立调度线程）。", "author": "Aetrix", "capabilities": ["routes", "tasks"], "permissions": ["notify:telegram"], "config_spec": [], "default_enabled": true}`,
	`{"id": "aetrix.tg-updatedigest", "name": "TG 更新简报", "version": "1.0.0", "core_api": ">=1.0 <2.0", "runtime": "inprocess", "description": "TG 追更简报的定时推送（试点迁移自 tg_bot.scheduler）。", "author": "Aetrix", "capabilities": ["routes", "tasks"], "permissions": ["notify:telegram"], "config_spec": [], "default_enabled": true}`,
	`{"id": "aetrix.meta-bangumi", "name": "元数据来源 · Bangumi", "version": "1.0.0", "core_api": ">=1.0 <2.0", "runtime": "inprocess", "description": "演员补全的 Bangumi 备用来源（试点迁移自 enrich_worker 对 altmeta 的直调，改走元数据契约门面）。", "author": "Aetrix", "capabilities": ["metadata"], "permissions": ["network:bangumi"], "config_spec": [], "default_enabled": true}`,
	`{"id": "aetrix.tickets", "name": "工单", "version": "1.0.0", "core_api": ">=1.1 <2.0", "runtime": "inprocess", "description": "用户反馈工单整套（提单/回复/关单与管理端处理），插件化批 1 自 core 的 user/admin 路由迁入；业务表 tickets / ticket_messages 原地不动。", "author": "Aetrix", "capabilities": ["routes", "events"], "permissions": ["events:ticket.created", "events:ticket.replied", "notify:staff", "notify:user", "core:users.read", "core:audit"], "config_spec": [], "data_scope": ["tickets", "ticket_messages"], "default_enabled": true}`,
	`{"id": "aetrix.seek-center", "name": "求片中心", "version": "1.0.0", "core_api": ">=1.1 <2.0", "runtime": "inprocess", "description": "求片 / 追新 / 补集整套（第 6 步 S3 以 Go 插件形态落地，parent 裁定 R-2）；业务表 movie_requests / movie_request_votes / movie_request_supplements 原地不动，外部服务（MoviePilot / qBittorrent）管理面留在核心路由。", "author": "Aetrix", "capabilities": ["routes", "events"], "permissions": ["events:seek.fulfilled", "notify:staff", "notify:user", "core:users.read", "core:audit"], "config_spec": [], "data_scope": ["movie_requests", "movie_request_votes", "movie_request_supplements"], "default_enabled": true}`,
}

// Entries 内置清单（顺序与 Python BUILTIN_MANIFESTS 一致）。
func Entries() []plugins.BuiltinEntry {
	out := make([]plugins.BuiltinEntry, 0, len(manifestLiterals))
	for _, lit := range manifestLiterals {
		raw := plugins.ParseJSONMap(lit)
		m, err := plugins.ParseManifest(raw)
		if err != nil {
			panic("内置插件清单非法：" + err.Error())
		}
		out = append(out, plugins.BuiltinEntry{Manifest: m, ManifestJSON: lit})
	}
	return out
}

// Modules 内置插件模块工厂表（组合根注入宿主）。
func Modules(deps *Deps) map[string]func() plugins.Module {
	return map[string]func() plugins.Module{
		"aetrix.proactive-notify": func() plugins.Module { return &proactiveModule{deps: deps} },
		"aetrix.tg-rankpush":      func() plugins.Module { return &rankpushModule{deps: deps} },
		"aetrix.tg-updatedigest":  func() plugins.Module { return &digestModule{deps: deps} },
		"aetrix.meta-bangumi":     func() plugins.Module { return &bangumiModule{deps: deps} },
		"aetrix.tickets":          func() plugins.Module { return &ticketsModule{deps: deps} },
		"aetrix.seek-center":      func() plugins.Module { return &seekCenterModule{deps: deps} },
	}
}

// PendingCounts registry.pending_counts 的 Go 形态：只有声明了
// pending_counts 的内置插件（工单）回计数，其余回未提供。
func PendingCounts(deps *Deps) func(ctx context.Context, q plugins.Querier, pluginID string) (map[string]int64, bool) {
	return func(ctx context.Context, q plugins.Querier, pluginID string) (map[string]int64, bool) {
		if pluginID != "aetrix.tickets" {
			return nil, false
		}
		var n int64
		err := deps.Pool.QueryRow(ctx,
			`SELECT count(*) FROM tickets WHERE status != 'closed'`).Scan(&n)
		if err != nil {
			return nil, false
		}
		return map[string]int64{"open_tickets": n}, true
	}
}
