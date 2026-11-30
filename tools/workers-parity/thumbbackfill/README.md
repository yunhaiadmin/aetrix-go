# thumbbackfill 对拍夹具

缩略图补生成（`internal/workers/thumbbackfill`）的 Python/Go 终态对拍。

## 复跑

```sh
sh tools/workers-parity/thumbbackfill/rerun.sh   # 对拍：16 条种子
sh tools/workers-parity/thumbbackfill/bench.sh   # 基准：300 条
```

前置：pg-repro 容器在跑（0.0.0.0:54399），`/data/home/gate-shell-repo`
为 cedar-stack 克隆，`/data/home/smoke-venv` 有 cedar 依赖。对拍图片
目录在 `/tmp/thumb-parity`（跑完可清）。

## 种子（16 条，预期 processed=16 generated=10 skipped=6 done，水位 16，变体 27 个）

| id | 情形 | 预期 |
|----|------|------|
| 1/2 | 同一张 480x320 poster（两条目共享） | generated |
| 3 | 640x360 backdrop（PNG） | generated（w160/320/600） |
| 4 | 文件缺失 | skipped |
| 5 | WebP 源 300x200 | generated（w160） |
| 6 | 远程 URL | skipped |
| 7 | 图床外路径 | skipped |
| 8 | 坏字节文件 | skipped |
| 9 | GIF 200x120（首帧） | generated（w160） |
| 10 | poster+backdrop 双图 | generated |
| 11 | 双 NULL | skipped |
| 12 | 16x16 极小图 | skipped（已够小） |
| 13 | 含 alpha 的 PNG 320x200 | generated（w160） |
| 14 | 2000x1500 大图 | generated（全部 5 档） |
| 15 | 1920x1080 大背景 | generated（全部 5 档） |
| 16 | BMP 800x600 | generated（w160/320/600/640） |

## 比对口径

硬判：水位相等、变体文件集相等、每文件（格式，宽，高）相等、
逐轮计数序列（processed/generated/skipped/last_id/done）相等。
字节数仅作提示，不判（Go 用 CatmullRom＋标准库 JPEG 基线，
Python 用 Lanczos＋Pillow 优化/隔行，编码字节不可能一致）。

## 已知口径差（见规格 §12.4）

- 条间 0.05s 小睡不复刻（Go 用池并发＋可选 rate 限速）。
- 跨进程共享信号量的 busy 停批消失（FanOut 阻塞背压）。
- 编码字节不一致（见上）。
- 整块先转后记账 vs Python 逐条转换（终态一致；对拍种子
  16 条 ≤ batch cap 200，不触发中途截断）。
