package workers

// 跨进程状态键（写方与读方共用一份定义，避免两边各写一份字面量
// 对不上）：
//   - FSWatchStatusKey：fswatcher（worker）把 watcher_status 快照
//     JSON 发布到此键（SETEX 心跳），biz 的 fs-watch/status 端点
//     读它组装真状态；键缺失/过期＝watcher 未运行。
//   - StreamNodeHealthKey：nodehealth 工人把 stream_nodes 探活
//     结果（{url: {healthy, last_check, fail_count}} JSON）发布到
//     此键，biz 的 stream-nodes healthy 与 proto 的节点改写读它；
//     键缺失/无记录＝按 Python is_healthy 口径默认健康。
const (
	FSWatchStatusKey    = "aetrix:fswatch:status"
	StreamNodeHealthKey = "aetrix:stream_nodes:health"
)
