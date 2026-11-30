# itemproj 对拍夹具

条目排序投影（`internal/workers/itemproj`）的 Python/Go 终态对拍。
Python：`backend/emby_server/item_sort_projection.py` 的 `rebuild_projection(db)`
（`pinyin_full` 来自 `backend/emby_server/pinyin_sort.py`）；
Go：`internal/workers/itemproj`（`GO_WORKER_ITEM_SORT_PROJECTION_ENABLED=1`，
ONCE 模式 `GO_WORKER_ONCE=1`）。注意 Go runner 的 Enabled 开关读的是
`ITEM_CURSOR_PAGINATION_ENABLED`（默认 0），对拍必须显式开（run_go.sh 已设）。

## 复跑

```sh
sh tools/workers-parity/itemproj/rerun.sh   # 对拍：3 库 16 条目 + 8 旧投影行
sh tools/workers-parity/itemproj/bench.sh   # 基准：2 库 x 5000 条目
```

前置：pg-repro 容器在跑（0.0.0.0:54399），`/data/home/gate-shell-repo`
为 cedar-stack 克隆，`/data/home/smoke-venv` 有 cedar 依赖。

## 种子（预期 rounds libraries=2 updated=11 deleted=6）

目标库：Lib1(1)、Lib2(2)；Lib3(3) 禁用，不进目标集。

| 条目 | 情形 | 预期投影行 |
|------|------|------|
| 1 三体 | 中文名 | santi / 2023（lib 1） |
| 2 红楼梦 | 中文 series | hongloumeng / 1987 |
| 3 庆余年2 | 中文+数字 | qingyunian2 / 2024 |
| 4 Dune | 纯英文 | dune / 2021 |
| 5 流浪地球 The Wandering Earth | 中英混合 | liulangdiqiuthewanderingearth / 2019 |
| 6 "" | 空名 | "" / NULL |
| 7 繁花 | 无 production_year | fanhua / NULL |
| 8 大江大河 | is_hidden=true | 不建行；预置旧行 → 被删 |
| 9 甄嬛传 | merged_into_id 非空 | 不建行；预置旧行 → 被删 |
| 10 狂飙 | deleted_at 非空 | 不建行；预置旧行 → 被删 |
| 11 漫长的季节 | episode 类型 | 不建行；预置旧行 → 被删 |
| 12 去有风的地方 | lib 2 series | quyoufengdedifang / 2023（lib 2） |
| 13 我的阿勒泰 | lib 2 | wodealeitai / 2024（lib 2） |
| 14 山花烂漫时 | 在禁用库 lib 3 | 不建行；预置旧行（lib 3）→ 被删 |
| 15 长安十二时辰 | 旧行 title_key=WRONGOLD | 重算为 changanshiershichen / 2022（updated） |
| 16 山花烂漫时 | 旧行 library_id=1，实际在 lib 2 | library_id 改为 2（updated） |
| 999（无此条目） | 孤行 | 预置旧行 → 被删 |

updated=9 新行 + 2 重算 = 11；deleted=6（8/9/10/11/14/999）。
上述 title_key 均已用 smoke-venv 实测 `pinyin_full` 验证（非估算）。

## 比对口径

硬判：投影行逐字段相等（item_id, library_id, title_key, year_key；
computed_at 只判非空＋日期）；rounds（libraries/updated/deleted）相等。

## 基准（bench.sh，2 库 x 5000 条目 = 10000 条，中英文混合名，2026-11-30 muse 实测）

|  | wall | max RSS |
|--|------|---------|
| Python | 2.64 s | 195,628 KB（约 191 MB） |
| Go | 0.99 s | 28,972 KB（约 28 MB） |

基准终态同样 PARITY OK（10000 行，rounds 2/10000/0）。
wall 含进程启动与 Python 解释器 import 开销；单次测量，非多次平均。
