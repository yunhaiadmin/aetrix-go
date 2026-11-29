# workers-parity/episodestill：截图补剧照工人对拍与基准夹具

第 3 步第三个工人（episode_still＋落图 blurhash）的 Python/Go
对拍与基准脚本，结论见 docs/go-migration/workers-spec.md 第 11 节。

## 构成

- gen_fixtures.py — ffmpeg 生成确定性媒体：亮场 60s、全黑 60s、
  前黑后亮 60s（1/3 黑 → 1/2 亮回退）、20s 短片、纯音频、损坏
  文件、基准亮场 ×30。
- seed.py — cedar ORM 建表＋种子（parity 21 条覆盖候选谓词边界、
  尝试门四态、缺失文件、回退取帧；bench N 条同图队列）。
- run_python.py — 驱动 Python 现行工人跑满两轮（单轮上限 20 条，
  21 种子须两轮）→ 导出终态。
- run_go.sh — 编译 Go 工人跑两轮 ONCE → 导出终态。
- dump.py — 两侧共用的终态导出（poster_path 去图床前缀、尝试
  时间归一化为是否今日、落图文件附 sha256）。
- compare.py — 逐字段比对两侧终态 JSON（落图字节与 blurhash 逐字）。

## 复跑办法（测试机 muse）

1. pg-repro 容器（54399）建两库 workers_es_py / workers_es_go。
2. 两侧分别：DATABASE_URL 指当侧库、MEDIA_DIR 指同一份媒体夹具、
   EMBY_IMAGE_DIR 指当侧图床目录、CEDAR_REF 指 cedar 检出，
   跑 seed.py parity。
3. Python 侧：EMBY_LOCALIZE_IMAGES=1，跑 run_python.py；
   Go 侧：GO_REF 指本 worktree，跑 run_go.sh；compare.py 对账。
4. 基准：seed bench 30，两侧 /usr/bin/time -v 计时与 RSS；
   Python 串行（run_python 的 run_round 循环），Go 为 ONCE
   （每轮串行、条间各停 1s——两边同口径，耗时差只反映
   ffmpeg/落图/DB 环节）。

## 已知口径

- 21 种子须跑两轮（单轮上限 20 条）；两侧各跑两轮终态才可比。
- 落图字节逐字一致：同 ffmpeg 同参同 seek，帧字节相同；blurhash
  由同字节算出，逐字一致。
- 亮度判定：Python 用 PIL convert("L") 后 resize 16x9 取均值，
  Go 用全图灰度均值（ITU-R 601-2 系数相同）；夹具的黑/亮帧均值
  远离 6.0 阈值，两边决策一致（见规格 §11.2）。
