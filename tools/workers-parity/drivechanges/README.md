# drivechanges 对拍夹具

第 4 步 S1（规格 scan-scrape-spec §6 S1）：drive_changes 增量同步的
Python/Go 对拍与基准——同种子 page token 起点 + 录制合成的 Drive
changes 载荷，两边各跑两轮，入队记录集合 + page token 终态逐项
全等才算过。

## 复跑

```sh
sh tools/workers-parity/drivechanges/rerun.sh   # 对拍（7 盘 2 轮）
sh tools/workers-parity/drivechanges/bench.sh   # 基准（单轮 1 万条）
```

前置：pg-repro 容器在跑（0.0.0.0:54399），cedar-stack 克隆在
`/data/home/gate-shell-repo`（CEDAR_REF 可覆盖），
`/data/home/smoke-venv` 有 cedar 依赖。假 Drive（127.0.0.1:18751）
与假 Redis（127.0.0.1:18752）只在对拍期间跑，跑完即停。

## 构成

- gen_sa.py — 生成 2 个合成 SA JSON（测试密钥，非真实凭据）。
- fake_drive.py — 假 Drive API + 假 OAuth 端点：按 scenario.json
  应答 changes/startPageToken、changes、files/get 与 POST /token，
  请求逐行记入 requests.jsonl。
- fake_redis.py — 最小 RESP 服务（SADD/RPUSH/EXPIRE/LRANGE/
  FLUSHALL 等），Go 侧 RedisMini 与 godriver 的队列快照走它。
- seed.py — cedar ORM 在夹具库建表并写确定性种子（挂载/库/来源
  行/条目/page token），同时产出共享的 rclone.conf 与 scenario
  .json。模式 parity 为 7 盘场景（见文件头注释），bench 为单盘
  1 万条变化（100 目录 × 100 文件、10 页）。
- run_python.py — 真 drive_changes.poll_once 跑两轮：URL 常量指
  向假端点，scan_queue.enqueue_targeted 打桩捕获（生产形态的入队
  效果就是进程内入队，捕获点即入队点）。
- godriver/ — Go 侧驱动：真 driveauth 池 + 真 drivechanges
  .Runner（PgStore + RedisBridge），两轮 PollOnce，轮间 FLUSHALL
  模拟消费者把上一轮请求 ACK 完；每轮输出 stats 与当轮桥载荷。
- dump.py / compare.py — 终态导出与比对（判据见 compare.py 头）。

## 比对口径

硬判全等：两轮 stats 五键、page token 终态、心跳（除
last_poll_at）、chase_run 行、软删条目集；入队对账为「Go 载荷集
== Python 每库首个捕获集」（前缀集逐项相等）。

登记差异（D-S1-2）：同轮内同库被多个盘触发时，Redis 桥 dedup
只保首个载荷，后续盘的前缀集不单独成载荷（现行消费者整库扫，
无实际漏扫）。夹具断言多余捕获恰好是种子设计的两例（lib1 个人
盘前缀、lib6 的 DRIVE_F 前缀），不多不少。

## 基准口径

bench.sh 两阶段：默认 QPS（8/s，两侧共享同一限流器，112 个请求
的轮次耗时被限流钉住、主要比内存）与 drive_api_qps=200（抬掉限
流看 walk 本身）。数字见规格 S1 实现回填。
