// Package workers 是定格清单【第 3 步：后台工人】的框架层：
// Supervisor（托管/隔离/退避重启/优雅停机）、Pool（有界 goroutine
// 池＋channel 派活）、Backoff（指数退避＋抖动）、SysConfig
// （system_configs 读写）、RedisMini 与前台活跃闸。设计定版与逐项
// 理由见 docs/go-migration/workers-spec.md §3。
//
// 子包 webpbackfill 是本步试点工人（存量图片渐进转 WebP）。
// 后续工人（probe、episode_still 等）按同一框架逐个落子包。
package workers
