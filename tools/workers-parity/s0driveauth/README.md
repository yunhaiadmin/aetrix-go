# workers-parity/s0driveauth：SA 池行为对拍夹具

第 4 步 S0（规格 scan-scrape-spec §6）：drive_auth SA 池的令牌缓存
行为对拍——假 OAuth 端点录制铸币、脚本化时钟/随机消除随机源差异，
两侧跑同一场景（亲和命中/轮换选号/配额冷却/401 失效/过期重铸/
premint 汇总），事件日志逐项全等才算过。

## 构成

- gen_sa.py — 生成 3 个合成 SA JSON（测试密钥，非真实凭据）。
- fake_token_endpoint.py — 假 token 端点：解 JWT iss、逐次铸币
  计数落日志、回 `tok-<seq>-<iss>`（expires_in=3600）。
- run_python.py — cedar-stack drive_auth 真模块驱动：全局脚本化
  `time.monotonic/time.time/time.sleep/random.uniform/randint`，
  TOKEN_URL 指向假端点。
- godriver/ — Go 侧驱动（internal/driveauth，Config 注入同一套
  脚本化时钟/随机）。
- compare.py — 事件日志逐项全等比对。
- rerun.sh — 一键复跑（两侧共用同一端点进程，跑前清铸币日志）。
- bench.sh — premint 100 SA 基准（见规格 S0 实现小节的数字）。

## 脚本化口径

- uniform 取中点、randint 取下限（轮换步长 1）；
- 时钟从 1000.0 起，场景中段 +4000s（越过 3300s 缓存 TTL）；
- premint 错峰 0、并发 2。
