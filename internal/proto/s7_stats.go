package proto

import (
	"encoding/json"
	"net/http"

	"github.com/yunhaiadmin/aetrix-go/internal/relay"
)

// RelayStatsHandler 是 GET /__stats 的处理器（运维只读）：返回 proto
// 进程内嵌 relay HotCache 的统计快照，JSON 形状与 cmd/relay 的
// /__stats（relay.Stats，键名同 Python stats()）逐键一致。
//
// 生产 /emby 取流全走本进程内的 relay 实例（initS7Fields 自建
// HotCache/Relay），独立 relay 进程（:18081）没有流量，它自己的
// /__stats 永远全 0；Phase 0 两桶预读统计只能从这里读。
//
// 暴露面：cmd/proto 只把本路由挂在 nginx 不转发的外层 mux（内网
// :18083）上——公网 nginx 只反代 /api/、/emby* 与裸根协议段，
// /__stats 落回静态 SPA，到不了本口；口径与 cmd/relay 的 /__stats
// 一致（内网、未鉴权、只读统计，不泄露用户数据）。
func (s *Server) RelayStatsHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var stats relay.Stats
		if s.s7 != nil && s.s7.relayInst != nil && s.s7.relayInst.HotCache() != nil {
			stats = s.s7.relayInst.HotCache().Stats()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(stats)
	}
}
