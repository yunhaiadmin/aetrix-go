# autoscan 对拍夹具

第 4 步 S3-A3（规格 scan-scrape-spec S3）：auto_scan 定时触发的
Python/Go 对拍——同种子（5 个库：无归属/停用/远程归属/悬空归属）
+ auto_scan_time=00:00 恒到期，两边各跑三场景，入队集合与
last_run 终态逐项全等才算过。

## 复跑

```sh
sh tools/workers-parity/autoscan/rerun.sh
```

前置：pg-repro 容器在跑（0.0.0.0:54399），cedar-stack 克隆在
`/data/home/gate-shell-repo`（CEDAR_REF 可覆盖），
`/data/home/smoke-venv` 有 cedar 依赖。假 Redis（127.0.0.1:18763）
只在对拍期间跑，跑完即停。

## 构成

- seed.py — cedar ORM 建表并写种子（库/远程节点/配置）。
- run_python.py — 真 auto_scan._tick 三场景：enqueue/snapshot
  打桩捕获；场景三验证「忙时 last_run 占位不回滚」。
- godriver/ — Go 侧驱动：真 autoscan.Runner + 真 Redis 桥对假
  Redis，同三场景（忙场景用队列占位制造），输出同形 JSON 行。
- dump.py / compare.py — 终态导出与比对（判据见 compare.py 头）。

## 比对口径

硬判全等：三场景 captures 集合、last_run 值、终态配置。
登记差异：Python 入队是进程内队列（打桩捕获），Go 是 Redis 桥
载荷——捕获点即各自生产形态的入队效果，载荷四键
（library_id/trigger/force_full/enqueued_at）与桥契约一致。
