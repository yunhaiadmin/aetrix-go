# workers-parity：WebP 存量转换工人对拍夹具

第 3 步试点工人（webp_backfill）的 Python/Go 对拍与基准脚本，
结论见 docs/go-migration/workers-spec.md 第 7 节。

## 构成

- seed.py — 用 cedar-stack 自身 ORM（CEDAR_REF 指向 cedar-stack
  检出目录）在夹具库建表并写确定性种子。模式 parity 为 13 条
  覆盖用例（可转/共用同图/缺失/已 webp/远程 URL/图床外/坏字节/
  GIF/极小图/alpha 图等）；模式 bench N 生成 N 条同图队列。
- run_python.py — 直调 Python 现行 image_store.backfill_webp
  一次（批量不限、时限放宽），打印结果 JSON。
- compare.py — 比对两侧 DB 终态（路径归一化后逐条）、水位与
  产出文件清单（格式+解码尺寸；字节数仅提示不判差异）。

## 复跑办法（在测试机 muse 上）

1. 准备一个 PostgreSQL（本仓开发用 pg-repro 容器，端口 54399），
   为两侧各建一个空库并 CREATE EXTENSION pg_trgm。
2. 环境变量：DATABASE_URL 指向当侧夹具库、EMBY_IMAGE_DIR 指向
   当侧图片目录、CEDAR_REF 指向 cedar-stack 检出、SECRET_KEY
   任意值；运行侧另需 EMBY_LOCALIZE_IMAGES=1 与
   EMBY_IMAGE_WEBP_BACKFILL=1。
3. 两侧分别 seed parity，再分别跑 run_python.py 与 Go 工人
   （GO_WORKER_WEBP_BACKFILL_ENABLED=1 GO_WORKER_ONCE=1，
   构建带 -tags nodynamic），最后 compare.py 对账。
4. 基准：seed bench 300 后用 /usr/bin/time -v 包住两侧运行，
   Go 侧设 EMBY_IMAGE_WEBP_BACKFILL_BATCH=300 一轮取尽。
