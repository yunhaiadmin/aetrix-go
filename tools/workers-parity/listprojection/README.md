# listprojection 对拍夹具

媒体库列表投影（`internal/workers/listprojection`）的 Python/Go 终态对拍。
Python：`backend/emby_server/list_projection.py` 的 `rebuild_projection(db)`；
Go：`internal/workers/listprojection`（`GO_WORKER_LIST_PROJECTION_ENABLED=1`，
ONCE 模式 `GO_WORKER_ONCE=1`）。

## 复跑

```sh
sh tools/workers-parity/listprojection/rerun.sh   # 对拍：8 库 11 条目
sh tools/workers-parity/listprojection/bench.sh   # 基准：50 库 x 200 条目
```

前置：pg-repro 容器在跑（0.0.0.0:54399），`/data/home/gate-shell-repo`
为 cedar-stack 克隆，`/data/home/smoke-venv` 有 cedar 依赖。封面文件在
`/tmp/listproj-parity/images`（两边共享同一目录、同一 mtime，避免
分目录 mtime 不一致）；绝对路径封面在 `/tmp/listproj-parity/outside`。

## 种子（预期 rounds libraries=6 updated=6 deleted=2）

| 库 | 情形 | 预期 live 行 |
|----|------|------|
| A(1) | 启用非虚拟，item_count=42 | child_count=42，earliest=2024-01-02T03:04:05 |
| B(2) | item_count NULL → 实时计数 | child_count=3（2 movie+1 series；episode/软删/已合并不计），earliest=2024-01-01T03:04:05（已合并行仍进 earliest：Python 与 Go 的 earliest 查询都没有 merged 过滤） |
| C(3) | 无条目 | child_count=0，earliest=NULL |
| D(4) | is_enabled=false | 不在投影里；预置旧 live 行 → 被删（deleted 计 1） |
| E(5) | is_virtual=true | 不在投影里；预置旧 live 行 → 被删（deleted 计 1） |
| F(6) | cover_path="covers/f.jpg"（相对） | cover_tag="1700000000"（文件 mtime 钉死） |
| G(7) | cover_path="covers/missing.jpg"（不存在） | cover_tag="1" |
| H(8) | cover_path=绝对路径 | cover_tag="1700000001"（该文件 mtime 钉死） |

另预置一条 library_id=999 的 staging 垃圾行：重建先清空 staging，
两边都必须消失。cover_tag 无封面时为 "1"（A/B/C）。

## 比对口径

硬判：live 行逐字段相等（library_id, child_count, earliest_added,
cover_tag；computed_at 只判非空＋日期）；staging 行同样逐字段相等；
rounds（libraries/updated/deleted）相等。

## 基准（bench.sh，50 库 x 200 条目 = 10000 条，2026-11-30 muse 实测）

|  | wall | max RSS |
|--|------|---------|
| Python | 0.91 s | 80,956 KB（约 79 MB） |
| Go | 0.18 s | 14,324 KB（约 14 MB） |

基准终态同样 PARITY OK（live/staging 各 50 行，rounds 50/50/0）。
wall 含进程启动与 Python 解释器 import 开销；单次测量，非多次平均。
