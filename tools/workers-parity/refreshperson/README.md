# refreshperson 对拍夹具

为 Go 工人 `internal/workers/refreshperson` 与 Python
`backend/emby_server/refresh_person_worker.py::run_once` 做终态对拍。

## 跑法

```sh
sh rerun.sh   # 重建双库 -> 种子 -> Python 一轮 -> Go 一轮 -> dump -> compare
sh bench.sh   # 200 演员行，Python vs Go 的 wall + RSS（/usr/bin/time -v）
```

Bench 一轮预期：`deduplicated=0, images_fixed=100`——`FILL_BATCH=50`
限制每轮每阶段只处理 50 行（一轮共 100，id 倒序取前 50；其余 100 行
下一轮才补，是设计如此，不是缺失）。

前置：pg-repro 在跑（54399），`/data/home/gate-shell-repo`（cedar 只读），
`/data/home/smoke-venv`。假服务器只在本夹具内起停：TMDB 18723、豆瓣 18724，
跑完即杀。两侧 TMDB 缓存目录分开（`py-tmdb-cache` / `go-tmdb-cache`），
都真实打假服务器，不靠共享缓存掩盖 HTTP 差异。

## 种子（parity，5 条目 / 20 演员行）

| 行 | 覆盖 | 预期 |
|----|------|------|
| p1/p2 (201, tmdb 5001) | 去重：一行无头像一行有 | 删 p1 |
| p3/p4 (201, tmdb 5002) | 去重：两行都有头像 | 留 id 小的 p3，删 p4 |
| p5/p6 (201, tmdb 'none') | 'none' 不参与去重 | 两行都在，豆瓣补头像+角色 |
| p7 (5007) | 有 id，TMDB 有头像 | 补 `https://image.tmdb.org/t/p/w185/tom.jpg` |
| p8 (5008) | 有 id，TMDB 无 profile_path | 不动 |
| p9 (5009) | 有 id，TMDB 404 | 不动 |
| p10 (5010) | 有 id，TMDB 有头像 | 补头像 |
| p11 Unique Name | 无 id，唯一精确匹配 | 补 id 6001 + 头像 |
| p12 Twin Star | 无 id，多同名 | 优先有头像的 6003 + 头像 |
| p13 Nobody Here | 无 id，搜不到 | 记 `none` |
| p14 Near Miss | 无 id，只有非精确匹配 | 记 `none` |
| p15 NoPhoto Star | 无 id，精确匹配但无头像 | 只补 id 6005 |
| p16 赵涛 (203) | 豆瓣：缺头像 + 空角色 | 豆瓣头像 + 角色「沈涛」 |
| p17 贾樟柯 (203) | 豆瓣：非演员行（导演） | 解析器跳过，不动 |
| p18 已有角色 (203) | 豆瓣：已有中文角色 | 只补头像，角色不动 |
| p19 孤岛人 (204) | 豆瓣：搜不到 | 不动（已记 `none`） |
| p20 王小明 (205) | 非 CJK 条目 | 不走豆瓣，不动（已记 `none`） |
| p2 李雷 (201) | 豆瓣：汉字演员配拼音角色 | 角色 `Actor` → 「班长」，头像不动 |

预期一轮统计：`deduplicated=2, images_fixed=8`（TMDB 有 id 2 + 无 id 2 +
豆瓣 4；`elapsed_sec` 不比）。

`system_configs` 两边都种 `douban_enabled="1"`、`douban_min_interval="0"`。

## 假服务器契约

- `fake_tmdb.py`（18723）：`GET /person/{id}?language=en-US` 返回
  `{"id", "profile_path"}`（5008 无 profile，5009/未知 404）；
  `GET /search/person?query=..` 返回 `{"results": [...]}`（见文件内 SEARCH 表）。
  Bench 规则：`/person/{7000..7099}` 有头像；`BenchPerson{i}` 精确命中。
- `fake_douban.py`（18724）：`GET /j/subject_suggest?q=..`（仅「红星照耀中国」
  → 3001/tv/2020、「山河故人」→ 3002/movie/2019 有结果）；
  `GET /subject/{id}/celebrities` 返回 `li.celebrity` HTML（`.name`、
  `background-image` 头像、`span.role`「演员 Actor (饰 X)」），3001 含王五/李雷，
  3002 含赵涛/贾樟柯（导演行，解析器跳过）/已有角色。

Python 侧经 `run_python.py` 内 monkeypatch 指到假豆瓣（`douban.SUGGEST_URL` +
`DoubanClient._get` 前缀改写），不改生产代码；Go 侧经 env
`DOUBAN_BASE_URL=http://127.0.0.1:18724`。

## 已知口径差（不影响终态）

- 豆瓣候选条目顺序：Go 按缺头像演员最大 id 倒序显式排序；Python 的
  MediaItem 查询不带 ORDER BY。夹具候选 ≤10 个、逐条目独立，终态与顺序无关。
- `elapsed_sec` 只看存在，不比数值。

## 对拍发现的 Go 偏差

- （2026-11-30）`internal/workers/tmdb/client.go` 的 `doRequest` 在
  `http.Do` 一返回就 `cancel()`，响应体还没读完，读体随机报
  `context canceled`（实测 6/30 次），工人把整部剧判 tmdb_skipped。
  已修：`doRequest` 返回 `(resp, cancel)`，调用方读完/关掉 body 后再 cancel。
  最小实验证实：提前 cancel 8/50 失败，读完再 cancel 0/50。修复后
  `go test -race` 四包全绿，refreshperson 与 missingepisodes 均 PARITY OK。
- （2026-11-30）`internal/workers/redismini.go` 的 `dial` 在 nil receiver
  上 panic：`RedisFromURL("")` 返回 typed nil `*RedisMini`，塞进
  `StatusPublisher` 接口后 `== nil` 恒为假，无 Redis 时缺集检查轮次末尾
  `publishStatus` → `SetEX` → `dial` 取 `r.addr` 空指针。已修：`dial`
  首行判 nil 返回 `redis not configured` 错误（调用方本就按降级处理）。
- （2026-11-30）`missingepisodes.RunOnce` 原先不打轮次日志，对拍无处取
  Go 侧 stats；已抽 `logRound` 供 `Run`/`RunOnce` 共用，并补
  `requests_closed` 字段。refreshperson 的 `RunFull` 本就打
  `refresh person round` 日志，无需改动。

## 文件

`fake_tmdb.py` `fake_douban.py` `seed.py` `run_python.py` `parse_go_log.py`
`run_go.sh` `dump.py` `compare.py` `rerun.sh` `bench.sh` `README.md`
