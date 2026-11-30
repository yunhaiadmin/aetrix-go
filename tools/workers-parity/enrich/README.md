# enrich 对拍夹具（第 4 步 S2）

同队列种子（26 条覆盖识别/继承/阴性继承/NFO/季海报/补资料/回填/
豆瓣兜底/封禁重排/锁定/解绑/崩溃恢复＋janitor 五巡检族）两侧各跑至
排空＋一轮全量巡检，终态逐字段比对（items/people/streams/stages）。

```
sh rerun.sh     # 对拍（PARITY OK 为绿）
sh bench.sh     # 300 条已绑定电影补资料队列：排空墙钟 + 峰值 RSS
```

- 假上游：`fake_tmdb.py`（18741，含 search/details/season/images/
  aggregate_credits 与图片字节）、`fake_douban.py`（18742，suggest/
  subject JSON-LD/celebrities；「被封禁的剧」suggest 返回 403）。
  两侧都真打假服务器（Python 经 `TMDB_API_BASE` env＋豆瓣 monkeypatch
  重定向，与 refreshperson 夹具同法；Go 经 `TMDB_API_BASE`/
  `DOUBAN_BASE_URL` env）。
- Python 驱动 `run_python.py` 照生产 worker loop 口径：startup
  （recover_crashed＋suppress_flood）→ claim identify＋fill 补满 →
  _process_batch 循环至排空 → janitor 单项函数各跑一次（含 30/1440
  轮巡检族）。Go 侧 `GO_WORKER_ONCE=1` 同口径（排空＋JanitorRound(1440)）。
- 归一化（dump.py）：时间戳只验 set/null；本地图路径 → `LOCAL`；
  blur_hash → set/null；last_error → set/null（两侧错误文案不同源，
  只验有无）；external_ids 按 JSON 解析后比；panel_activity 不入
  compare（feed 节流与计数两侧可差，见规格 D-S2 回填）。
- 多源 metasources 默认两侧皆关（引擎已由 S0 s0metaengine 夹具对拍）；
  两段模式（identify＋fill 同轮）为默认开关组合，Step5 经典单段模式
  的 stage 回填由代码对齐覆盖、本夹具不触发。
