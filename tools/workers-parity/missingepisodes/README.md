# missingepisodes 对拍夹具

缺集检查（`internal/workers/missingepisodes`）的 Python/Go 终态对拍。

## 复跑

```sh
sh tools/workers-parity/missingepisodes/rerun.sh   # 对拍：9 部剧 A-I
sh tools/workers-parity/missingepisodes/bench.sh   # 基准：100 部剧
```

前置：pg-repro 容器在跑（0.0.0.0:54399），`/data/home/gate-shell-repo`
为 cedar-stack 克隆，`/data/home/smoke-venv` 有 cedar 依赖。假 TMDB
在 127.0.0.1:18721（rerun/bench 内起内杀，只供本夹具）。

## 种子（9 部剧，预期 checked=5 opened=1 kept_open=1 resolved=1 clean=2 tmdb_skipped=1 skipped_no_tmdb=1 invalidated=1 requests_closed=1 tmdb_calls=12）

| 剧 | TMDB | 情形 | 预期 |
|----|------|------|------|
| A(101) | 1001 | S1 应播 3 集实有 1 集；S0 有集但默认不算；S2E1 已播未入库、S2E2 未播 | 新 open，missing `{"1":[2,3],"2":[1]}`（count 3） |
| B(102) | 1002 | 预置 open 行，本轮全部补齐；求片 pending＋附议 1 人 | resolved，求片 completed，通知 2 行（求片人＋附议人） |
| C(103) | 1003 | 预置 open `{"1":[2,3]}`，本轮剩 `{"1":[3]}` | kept_open，求片快照刷新，不发通知 |
| D(104) | 1004 | TMDB 404 | tmdb_skipped，整部跳过 |
| E(105) | 无 | 无 tmdb_id | skipped_no_tmdb |
| F(106) | 1006 | 1 天前算过（7 天节流内） | 本轮不算，行原样不动 |
| G(107) | 1007 | 剧已软删，预置 open 行 | invalidated，行置 resolved |
| H(108) | 1008 | 之前 resolved，10 天前算过 | clean |
| I(109) | 1009 | 全新且齐全 | clean（新建 resolved 行） |

## 比对口径

硬判：台账逐字段（tmdb_id/series_name/library_id/missing_detail
解析后比对/missing_count/status；时间戳只判空/非空＋日期）、求片
行 status＋快照结构（series_item_id/missing/missing_count；
checked_at 只判日期）、通知集合（kind/subject_id/user_id/title/
status）、轮次计数（checked/opened/kept_open/resolved/clean/
tmdb_skipped/skipped_no_tmdb/invalidated/requests_closed/tmdb_calls；
elapsed_sec 不比）。状态发布 Redis 键不含在比对内（对拍环境无 Redis，
Go 侧降级跳过）。

## 环境要点

- 两边 TMDB_API_BASE 均指假服务器，TMDB_API_KEYS=test-key；
  TMDB 磁盘缓存目录按边分开（py/go-tmdb-cache），互不串味。
- 抖动关（JITTER_SEC=0）、负载让路禁（LOAD_RATIO=10，钳制上限）。
- Go 侧 ONCE 模式轮次日志：`missingepisodes.RunOnce` 原先不打
  "missing episodes round"（只 Run 循环打），夹具取不到 stats；
  已补 `logRound` 共用方法（与 thumbbackfill/refreshperson 的
  RunOnce 行为一致），见 `internal/workers/missingepisodes/missingepisodes.go`。

## 对拍发现的 Go 偏差（2026-11-30，均已修）

- `internal/workers/tmdb/client.go` 的 `doRequest` 在 `http.Do` 一返回就
  `cancel()`，响应体还没读完，读体随机报 `context canceled`（实测 6/30 次），
  工人把整部剧判 tmdb_skipped。已修：`doRequest` 返回 `(resp, cancel)`，
  调用方读完/关掉 body 后再 cancel。最小实验证实：提前 cancel 8/50 失败，
  读完再 cancel 0/50。修复后 `go test -race` 四包全绿，两工人均 PARITY OK。
- `internal/workers/redismini.go` 的 `dial` 在 nil receiver 上 panic：
  `RedisFromURL("")` 返回 typed nil `*RedisMini`，塞进 `StatusPublisher`
  接口后 `== nil` 恒为假，无 Redis 时轮次末尾 `publishStatus` → `SetEX` →
  `dial` 取 `r.addr` 空指针（supervisor 只吞消息无堆栈，临时加堆栈才定位）。
  已修：`dial` 首行判 nil 返回 `redis not configured` 错误（调用方本就按降级处理）。
- `missingepisodes.RunOnce` 原先不打轮次日志（见上「环境要点」）；已抽
  `logRound` 供 `Run`/`RunOnce` 共用，并补 `requests_closed` 字段进日志行。
