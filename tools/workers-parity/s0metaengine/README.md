# workers-parity/s0metaengine：metasources 引擎合并对拍夹具

第 4 步 S0（规格 scan-scrape-spec §6）：多源按字段先到先得的合并
纯函数对拍——同一组多源 Hit 输入，Python `metasources.engine._merge`
与 Go `internal/metasources.Merge` 的归并结果（fields + external_ids）
必须逐字段全等。

## 构成

- scenario.json — 5 组覆盖用例：中文优先与字段补位、关中文优先时
  严格按序、external_ids 的 setdefault 与空值跳过、本地化只作用于
  title/overview、空命中。
- run_python.py — 直调 cedar-stack 的 engine._merge（CEDAR_REF 指
  cedar-stack 检出，默认 /data/home/gate-shell-repo）。
- godriver/ — Go 侧驱动（internal/metasources.Merge）。
- compare.py — 逐字段全等比对。
- rerun.sh — 一键复跑（测试机 muse）。

## 基准

引擎合并 1 万次耗时：Python 侧 `bench.py`，Go 侧
`go test -bench BenchmarkMerge ./internal/metasources/`。
数字见 scan-scrape-spec 的 S0 实现小节。
