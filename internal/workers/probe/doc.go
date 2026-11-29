// Package probe 是第 3 步第二个工人：媒体信息探测（probe），含队列
// 认领/整理/回收、挂载熔断、ffprobe 多跳探测管线、结果写回与轨道/
// 章节落库、MediaInfo JSON 持久化恢复。逐项对齐 Python 现行实现
// （cedar-stack 的 emby_server/probe_worker.py、media_probe.py、
// scanner.probe_metadata、media_segments.py、mediainfo_persist.py），
// 对齐表与偏差清单见 docs/go-migration/workers-spec.md 第 10 节。
//
// 与 Python 的结构差异（Go 惯用形态，不改外部语义）：
//   - Python 用守护线程＋proc_util.deadline 线程局部预算实现「可放弃
//     的解析/探测」，Go 用 goroutine＋context 截止时间等价实现；
//   - Python 调度器的本地缓冲队列（buffer）在 Go 侧由「认领后在任务
//     内等待挂载槽位」承担，等待超时放回 pending 的口径不变；
//   - 子进程超时计数（proc_util.timeout_count）由 Budget 显式传递，
//     L-045 的头尾超时摘除（discard_timeouts）口径保留。
package probe
