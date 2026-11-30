# fswatcher 对拍夹具

第 4 步 S3-A4（规格 scan-scrape-spec S3）：fs_watcher 的
Python/Go 对拍——同一真实目录树 + 同种子，两边各起真监听
（watchdog / inotify），写文件触发事件，入队捕获、监听集与
降级原因逐项对账才算过。

## 复跑

```sh
sh tools/workers-parity/fswatcher/rerun.sh
```

前置：pg-repro 容器在跑（0.0.0.0:54399），cedar-stack 克隆在
`/data/home/gate-shell-repo`（CEDAR_REF 可覆盖），
`/data/home/smoke-venv` 有 cedar 依赖（含 watchdog）。假 Redis
（127.0.0.1:18764）只在对拍期间跑，跑完即停。

## 构成

- seed.py — cedar ORM 建表并写种子（场景见文件头注释）。
- run_python.py — 真 fs_watcher.start_fs_watcher 端到端：
  enqueue 打桩捕获；防抖/最小间隔 patch 为 0.2s/0.3s。
- godriver/ — Go 侧驱动：真 fswatcher.Runner + 真 Redis 桥，
  Config 给同值（FS_EVENT_DEBOUNCE_SEC /
  FS_EVENT_MIN_INTERVAL_SEC 是 Go 侧夹具旋钮，生产缺省与
  Python 常量同为 1s/60s）。
- compare.py — 判据见文件头。事件原始计数不比：watchdog 与
  原生 inotify 对一次写文件的事件粒度不同（生产语义只要求
  「有事件→防抖后触发一次」，由 triggers=2 钉住）。

## 比对口径

硬判：captures 集合、watched 集、degraded 键与原因关键子串、
triggers/errors 计数。FUSE 降级路径本机无 FUSE 挂载不可测，
以「目录不存在」与「子目录超限」两条降级路径覆盖 degraded
机制本身。
