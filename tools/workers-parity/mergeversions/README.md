# mergeversions 对拍夹具

第 4 步 S3-B1（规格 scan-scrape-spec S3）：merge_versions 五段
（严格/宽松/宽松修复/按季折叠/单集版本）的 Python/Go 对拍——
同种子一轮跑完，轮次返回值（组数/合并数）与全部条目终态
（以 guid 为键、指针解析成 guid）逐项全等才算过。

## 复跑

```sh
sh tools/workers-parity/mergeversions/rerun.sh
```

前置：pg-repro 容器在跑（0.0.0.0:54399），cedar-stack 克隆在
`/data/home/gate-shell-repo`（CEDAR_REF 可覆盖），
`/data/home/smoke-venv` 有 cedar 依赖。

## 构成

- seed.py — cedar ORM 建表并写五场景种子（见文件头注释）。
- run_python.py — 真 merge_versions_worker._merge_once 一轮。
- godriver/ — Go 侧驱动：真 mergeversions.Runner.MergeOnce
  一轮（tmdb 客户端传 nil：修复通道的 API 兜底两侧都未命中，
  孪生回填是本夹具的命中路径）。
- dump.py / compare.py — 终态导出与比对（判据见 compare.py 头）。

## 比对口径

硬判全等：返回值、全部条目终态、dedup 版本号键集合。
新建季行两侧自增 id 不同，以 guid（md5("seasonfold:301:2")，
两侧同式）对齐。repair 打戳只比布尔（时刻不比）。
