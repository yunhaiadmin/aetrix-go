// Package scan 是定格清单【第 4 步：扫描与刮削】的扫描器本体
// （cedar-stack emby_server/scanner.py 的 Go 移植，S4 落地）。
//
// 流水线：来源解析 → 枚举 → prepareBatch（解析/指纹/IO 扇出）
// → emitBatch（claim → processOne → 目录状态/快照写回 → 整批
// 一事务）→ 清理段。行为口径、对拍与偏差清单见
// docs/go-migration/scan-scrape-spec.md §5.2。
package scan
