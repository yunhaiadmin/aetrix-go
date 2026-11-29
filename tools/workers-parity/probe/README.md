# workers-parity/probe：探测工人对拍与基准夹具

第 3 步第二个工人（probe＋变体探活）的 Python/Go 对拍与基准脚本，
结论见 docs/go-migration/workers-spec.md 第 10 节。

## 构成

- gen_fixtures.py — ffmpeg 生成确定性媒体：普通 mp4、多轨带章节
  mkv、EBML 头后大空洞 mkv（24MiB，专验 L-045）、损坏文件、基准
  小文件 ×120。
- http_fixture.py — 带 Range 的 HTTP 端点：/ok 正常文件、/login
  登录页、/e403 /e404 /e429 /e500 错误码、/[fs]/ rclone rc 形态。
- seed.py — cedar ORM 建表＋种子（parity 25 条覆盖认领谓词边界、
  结局分类、兄弟行、suppressed 片段、persist 恢复、变体采样；
  bench N 条同图队列）。
- run_python.py — 串行驱动 Python 现行工人：回收→triage→配额
  复活→认领+process_item 至见底→变体探活一轮→导出终态。
- dump.py — 两侧共用的终态导出（next_retry_at 归一化为窗口类别）。
- compare.py — 逐字段比对两侧终态 JSON。

## 复跑办法（测试机 muse）

1. pg-repro 容器（54399）建两库 workers_probe_py / workers_probe_go
   并 CREATE EXTENSION pg_trgm；起 http_fixture（端口自选，
   HTTP_BASE 与之对齐）。
2. 两侧分别：DATABASE_URL 指当侧库、MEDIAINFO_JSON_DIR 指当侧
   目录、CEDAR_REF 指 cedar 检出，跑 seed.py parity。
3. Python 侧跑 run_python.py（VARIANT_AVAILABILITY_PROBE_ENABLED=1）；
   Go 侧跑工人 GO_WORKER_PROBE_ENABLED=1
   GO_WORKER_VARIANT_PROBE_ENABLED=1 GO_WORKER_ONCE=1 后用 dump.py
   导出；compare.py 对账。
4. 基准：seed bench 120，两侧 /usr/bin/time -v 计时与 RSS；Python
   串行（run_python 的认领循环即串行），Go 为 ONCE 默认并发 6，
   另附 Go 并发 1（PROBE_WORKERS=1）一行参考。
