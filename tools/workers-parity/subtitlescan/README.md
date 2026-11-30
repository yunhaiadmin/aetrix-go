# subtitlescan 对拍夹具

外挂字幕扫描游标（`internal/workers/subtitlescan`）的 Python/Go 终态对拍。

## 复跑

```sh
sh tools/workers-parity/subtitlescan/rerun.sh   # 对拍：20 条种子
sh tools/workers-parity/subtitlescan/bench.sh   # 基准：300 条
```

前置：pg-repro 容器在跑（0.0.0.0:54399），`/data/home/gate-shell-repo`
为 cedar-stack 克隆，`/data/home/smoke-venv` 有 cedar 依赖。共享字幕
目录在 `/tmp/sub-parity/shared`（两边读同一目录，目录序才可比；字幕
文件只读不写，共用安全）。

## 种子（20 条；预期第 1 轮 checked=15 updated=13，第 2 轮 checked=15 updated=0，游标 20）

| id | 情形 | 预期 |
|----|------|------|
| 1 | 同名 .srt(chi) + .ass(eng) | 2 轨，subtitle_languages 从错值 eng 纠为 chi,eng |
| 2 | E01：同目录有 E02 字幕 + 2160p 字幕 | 只认 2 轨（chi/eng），不认别集与错分辨率 |
| 3 | E02 | 只认 E02 的 1 轨 chi |
| 4 | 视频无字幕、DB 也无轨 | 无变化（checked 计入，updated 不计） |
| 5 | 视频无字幕、DB 有 2 条残留外挂轨 | 删轨，subtitle_languages 清 NULL |
| 6 | mount:// 路径 | 跳过（未知），不计 checked、不推游标 |
| 7 | .nfo/.txt/.jpg 忽略 + 裸 .srt | 1 轨 eng |
| 8 | 短字幕名 Show.S01E03.ass（集号+前缀匹配） | 1 轨 |
| 9 | 2160p 视频 + 2160p 字幕 + 1080p 字幕 | 只认 2160p 的 1 轨 chi |
| 10 | S02E05 + 发布标签字幕 | 2 轨 |
| 11 | rclone sidecar：视频全名 + .zh.srt | 1 轨 chi |
| 12 | 已有 Video(0)+Audio(1) 内嵌轨 | 新字幕轨 stream_index 从 2 起 |
| 13 | 已有完全一致的外挂轨 | 无变化（updated 不计） |
| 14 | 已软删 | 不进批次 |
| 15 | 已合并 | 不进批次 |
| 16 | item_type=series | 不进批次 |
| 17 | file_path=NULL | 不进批次 |
| 18 | .vtt(jpn) + .ssa(kor) | 2 轨 |
| 19 | 裸 .srt、无标签、无中文 | 1 轨 eng（语言回落） |
| 20 | 中文剧名 三体.S01E01 + 裸 .srt | 1 轨 chi（CJK 回落） |

## 比对口径

硬判：游标相等；字幕轨按 (item_id, stream_index) 逐字段相等
（stream_type/codec/language/is_external/is_default/display_title/
title/external_path）；每条目 subtitle_languages 相等；两轮
{checked, updated} 序列相等。

## 对拍发现的 Python 真 bug（未修，需 parent 定夺）

**`_scan_once` 的 `subtitle_languages` 同步双重失效：算出的值永远是
NULL，而且通常连 NULL 都落不了库。**

原因 A（值算错）：`backend/database.py:166` 的 SessionLocal 是
`sessionmaker(autoflush=False)`。`_scan_once` 在
`update_external_subtitles` 刚 `db.add()` 新字幕轨后立即查 langs，
无 autoflush 时待提交的 INSERT 对查询不可见——新加的外挂轨语言
永远不在 langs 里。无内嵌字幕轨的常见情形下 langs 恒为 `[]`，
代码恒写 `subtitle_languages = None`（应为 `chi,eng` 这类真值；
仅当条目本来就有已落库的内嵌字幕轨时，那部分语言才会被算进）。

原因 B（写不下去）：同一轮循环的 `finally` 里立即
`db.expunge(item)`，而批量提交（`pending_commit` 的
`db.commit()`）发生在整轮循环结束之后。被 expunge 的对象不再属
于会话，后续提交写不到它——连那个错误的 NULL 赋值也被丢弃。

例外（生产可观测的破坏面）：每 100 个更新条目的提交边界上，
提交先于当条 `finally` 的 expunge 执行，NULL 真的落库——bench
300 条里恰好 id 100/200/300 三条的 `subtitle_languages` 被写成
NULL，其余 297 条保留种子旧值。也就是说生产上该同步不仅不同步，
还会每 100 条毁掉一条的展示语言字段。

证据：
- 本夹具对拍：13 条更新的条目，字幕轨（19 条）与游标、轮次计数
  Python/Go 全部一致，但 Python 侧 13 条的 `subtitle_languages`
  全是种子原值（item 1 仍为 `eng`、其余仍为 `''`、item 5 仍为
  `chi,eng`），Go 侧为正确同步值（`chi,eng` / `NULL` 等）。
- bench 300 条：Python 侧 297 条保留 `''`、id 100/200/300 为
  NULL；Go 侧 300 条全为 `chi`。
- 隔离复现 1（临时库 `workers_sub_repro`）：设值 → `expunge` →
  `commit` → 重读仍为 `''`，原因 B 钉死。
- 隔离复现 2（临时库 `workers_sub_repro2`，每 2 条一提交复刻
  `_scan_once` 循环形）：三条目的 langs 查询全为 `[]`（新轨虽已
  `db.add` 且事后在库里查到 3 条 `chi` 轨），原因 A 钉死；终态
  item 1/3 为 `''`、提交边界 item 2 为 NULL。
- 覆盖：只影响 `_scan_once` 的 langs 同步；字幕轨本身的删旧建新
  不受影响（轨道对象仍在会话内，提交时正常落库）。
- 未知：生产上 `subtitle_languages` 是否另有写入路径兜底，未查；
  本夹具只证明 `_scan_once` 这一路是坏的。

Go 侧按规格实现（同一事务内删轨+同步 langs），不改 Go 去迎合
此 bug；修 Python 须走 cedar-stack PR（本任务禁改 cedar-stack，
且修法要同时动两处：langs 查询前 `db.flush()`，以及 expunge
改到提交后或直接去掉）。在该 bug 修好之前，本夹具 `rerun.sh` /
`bench.sh` 的 `subtitle_languages` 逐项比对会报 PARITY FAIL，
其余项全绿。

## 已知口径差 / 任务书勘误

- 字幕轨表实为 `emby_media_streams`（任务书写的 `emby_subtitles`
  在 cedar-stack 里不存在）；dump/compare 均按实表。
- 语言回落是 `eng` 不是 `und`：`subtitle_language` 无标签无中文时
  返回 `eng`，Python 与 Go 一致；`und` 只在语言为空字符串时出现，
  而两边语言永远非空。种子 7/19 按 `eng` 验收。
- Python 一会话攒 100 条一提交，Go 每条目一事务；终态一致。
- Python `_scan_once` 的 `update_external_subtitles` 在探测为空时
  只删轨（langs 同步由外层统一做）；Go 在同一事务内删轨+同步 langs，
  终态一致。
