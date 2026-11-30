# coverrotation 对拍夹具

封面日轮换（`internal/workers/coverrotation`，Go 从零重写：调度＋渲染
都归 Go）的 Python/Go 终态对拍。Python 侧用真实 cedar 代码
（`cover_rotation.run_daily_rotation` ＋ `library_cover` 进程内队列
排空），Go 侧用 `GO_WORKER_ONCE=1` ＋ `GO_WORKER_COVER_ROTATION_FAKE_NOW`
在同一固定时刻跑一轮。

## 复跑

```sh
sh tools/workers-parity/coverrotation/rerun.sh   # 对拍：四相位
sh tools/workers-parity/coverrotation/bench.sh   # 基准：30 个库全渲染
```

前置：pg-repro 容器在跑（0.0.0.0:54399），`/data/home/gate-shell-repo`
为 cedar-stack 克隆，`/data/home/smoke-venv` 有 cedar 依赖。对拍数据
目录在 `/tmp/cr-parity`（跑完可清），对照图在
`/tmp/cr-parity/compare/<相位>/lib<id>.png`（上 Python、下 Go）。

## 相位

| 相位 | 条件 | 预期 |
|------|------|------|
| A | 标记未置、06:30（已过 5 点） | 到期库全处理，标记写 2026-12-01 |
| B | 同 A 但 MAX_LIBS=1 | 只处理 id 最小的到期库，标记照写 |
| C | 标记已是 2026-12-01 | 两边都不动 |
| D | 凌晨 03:00（未到 5 点） | 两边都不动，不写标记 |

## 种子（相位 A–D 共用，12 个库）

| id | 情形 | 预期 |
|----|------|------|
| 1 | daily+poster，已有生成封面，3 海报＋backdrop | 渲染；旧文件保留（清理口径为无操作） |
| 2 | daily+visual，cover_source=upload | 手传保护跳过 |
| 3 | daily 但无模板 | 跳过 |
| 4 | on_new | 跳过 |
| 5 | off | 跳过 |
| 6 | mode NULL＋auto_regen 关 → 推导 off | 跳过 |
| 7 | mode NULL＋auto_regen 开 → 推导 on_new | 跳过 |
| 8 | daily+filmstrip，仅 2 张海报 | 渲染（2 卡） |
| 9 | daily+poster，无可用海报 | 渲染失败，旧封面与旧文件不动 |
| 10 | 动态库 daily+poster，成员 rank 序 3 张 | 渲染（成员取图） |
| 11 | daily+poster，source NULL＋旧封面＋模板 → 推导 generated | 渲染 |
| 12 | daily+visual，backdrop＋3 海报 | 渲染 |

相位 A 预期计数：selected/enqueued=6、rendered/done=5、failed=1。

## 比对口径

硬判：库行逐字段相等（cover_path 的版本段 `.<8位hex>.webp` 归一化）、
日期标记相等、图片文件集合相等（归一化后）、每文件（格式，宽，高）
相等、轮次计数相等（enqueued=selected、done=rendered、failed=failed）。

视觉等价（渲染像素不要求与 PIL 逐字一致）：每张新封面 PIL 解码验
1920×1080 WebP；模板版式探针（poster 左上墨色面板＋标题区亮度＋
卡片行非空、filmstrip 左上底色＋标题区亮度、visual 标题区亮度）；
48×27 下采样平均绝对差报告值、>25 判失败；对照图人工可查。

## 已知口径差（见规格 §21）

- 渲染像素与 PIL 不逐字一致（Go 图像栈重写：CatmullRom 缩放、
  SDF 圆角、opentype 排字）；版式几何常量逐项对齐。
- gen2brain/webp 纯 Go **解码**器对暗色有约 +13 提亮——只影响 Go 侧
  自检读数；编码产物经 PIL 解码逐值精确（已实测），对拍两侧都走
  PIL 解码，不受影响。
- Python 队列的进程内状态字典（cover_status）不落库，Go 不复刻；
  对拍只比 DB/文件终态与计数。
