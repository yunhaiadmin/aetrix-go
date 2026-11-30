# workers-parity/s0mountcreds：KEK 信封双格式对拍夹具

第 4 步 S0（规格 scan-scrape-spec §6）：mount_source_credentials 的
fernet-v1 / kek-v1 双格式互通对拍——Python 真模块密封的样本行 Go
必须解出同一明文，Go 密封的样本行 Python 必须解回同一明文（双向）。

## 构成

- run_python.py — cedar-stack `mount_source_credentials` 真模块：
  seal 模式产样本（3 种明文 × 2 格式），open 模式解 Go 的样本。
- godriver/ — Go 侧驱动（internal/mountcreds）。
- compare.py — 双向明文逐条全等核对。
- rerun.sh — 一键复跑：自备合成 KEK（0600、测试值非真实凭据）、
  SECRET_KEY 用固定测试串。

## 复跑办法（测试机 muse）

`bash rerun.sh`，全绿输出 `OK: 6 samples x2 formats, both directions equal`。
