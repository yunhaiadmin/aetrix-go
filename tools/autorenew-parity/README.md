# G9c 自动续费影子验证夹具

灰度设计稿 §4.6 的一次性验证工具：自动续费引擎无 HTTP 面、不进
账本影子操作流，长跑覆盖不到，翻闸（G11）前用本夹具单独证明
Go 引擎（`internal/biz` 的 `processAutoRenewals`，S7 迁移）与
Python 引擎（cedar `backend/auto_renew.py`）在同一批构造数据上
结果全等。

## 跑法

```bash
bash tools/autorenew-parity/run.sh
```

全自动：拉起便携 PG（127.0.0.1:54399）→ 建两隔离库
（`autorenew_parity_go` / `autorenew_parity_py`）→ 同构种子 →
Go 侧以固定 now 跑一轮（env 门控夹具测试
`internal/biz/autorenew_parity_fixture_test.go` 驱动引擎本体，
再走调度线同路径发站内信）→ Python 侧同 now 跑一轮 →
`compare.py` 逐格比对。只连本地隔离库，绝不碰生产/影子库。

## 夹具格（seed.py）

| 格 | 构造 | 期望 |
|---|---|---|
| case1 | 年付将到期＋余额足 | 续 12 个月（11×月价 $36.30）、顺延 365 天、提醒去重行清除 |
| case2 | 月付将到期＋余额足 | 续 1 个月 $1.20、顺延 30 天 |
| case3 | 将到期＋余额不足 | closed 单留痕＋失败站内信（文案逐字比对）、不扣款、开关保持 |
| case4 | auto_renew 关 | 零变化 |
| case5 | 未到期（+10d） | 零变化 |
| case6 | 已过期 1 天（宽限内）＋余额足 | 新建订阅行续费、auto_renew 开关跟随新行 |
| case7 | 已过期 4 天（超宽限） | 零变化 |

比对面：扣款额与流水哈希链、订单号形态（`AR{sub}-{到期分钟}`）
与幂等键（`auto-renew-{order}`）、订阅到期推进、失败通知文案、
待发通知清单逐字、七张表终态全等（金额/哈希/文案逐字，时间戳
±180s 容差——两边履约内部取墙钟、双跑差数秒）。

## 本地自证（2026-12-02）

`run.sh` 连跑两遍均 **46/46 PASS**（逐表全等＋逐格断言＋统计
renewed=3/failed=1/skipped=0 双边一致）。
