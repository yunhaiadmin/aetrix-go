# dynamiclibrary 对拍夹具

第 4 步 S3-D1（规格 scan-scrape-spec S3）：dynamic_library 刷新
的 Python/Go 对拍——同种子（本地库 7 条 + 2 个到期动态库），
两边各跑一轮 tick，成员表与刷新终态逐项全等才算过。

## 复跑

```sh
sh tools/workers-parity/dynamiclibrary/rerun.sh
```

前置：pg-repro 容器在跑（0.0.0.0:54399），cedar-stack 克隆在
`/data/home/gate-shell-repo`（CEDAR_REF 可覆盖），
`/data/home/smoke-venv` 有 cedar 依赖。

## 构成

- seed.py — cedar ORM 建表并写种子（场景见文件头注释）。
- run_python.py — 真 dynamic_library._tick 一轮。
- godriver/ — Go 侧驱动：真 dynamiclibrary.Runner.Tick 一轮
  （tmdb 客户端连夹具库、无密钥 → Configured=false，与 Python
  侧未配置口径一致，lib3 走榜单不可用的失败路径）。
- dump.py / compare.py — 终态导出与比对（判据见 compare.py
  头；next_refresh_at 归一化口径见 dump.py 头）。
