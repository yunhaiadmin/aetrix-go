# 中继对拍（第 1 步）

用第 0 步的 parity 工具把同一组请求依次打给 Python 现行中继与 Go
中继，比对状态码与响应体（parity 不比响应头，头口径由 Go 单元测试
断言，见 relay-spec.md 第 15 节）。

## 组成

- `stub_upstream.py`：桩上游（确定性字节、Range/416、404/500、
  重定向三形、额度页）。默认端口 19090。
- `py_relay_harness.py`：把 cedar-stack 的 `serve_mount_relay_async`
  以与 `cmd/relay` 相同的内部契约暴露出来的 FastAPI 应用。
- `../relay-cases.json`：用例清单（挂载腿全形：冷/命中/部分/后缀/
  畸形 Range/上游错误/不可达/重定向）。

## 跑法

前置：cedar-stack 仓 checkout（能 import backend 的 venv，如
smoke-venv），本仓构建好的 `cmd/relay` 与 `cmd/parity`。

```bash
# 1) 桩上游
python3 tools/parity/harness/stub_upstream.py 19090 &

# 2) Python 中继（在 cedar-stack 仓根目录）
cp tools/parity/harness/py_relay_harness.py /path/to/cedar-stack/
cd /path/to/cedar-stack
RELAY_HOT_CACHE_DIR=/tmp/parity-cache-py \
RELAY_HOT_CACHE_PREFETCH_BYTES=0 \
EMBY_MEDIA_URL_ALLOWLIST=127.0.0.1 \
  python -m uvicorn py_relay_harness:app --host 127.0.0.1 --port 18080 &

# 3) Go 中继
RELAY_GO_ADDR=:18081 \
RELAY_HOT_CACHE_DIR=/tmp/parity-cache-go \
RELAY_HOT_CACHE_PREFETCH_BYTES=0 \
EMBY_MEDIA_URL_ALLOWLIST=127.0.0.1 \
  ./relay &

# 4) 对拍
./parity -old http://127.0.0.1:18080 -new http://127.0.0.1:18081 \
  -file tools/parity/relay-cases.json
```

说明：

- 两边缓存目录必须分开；`PREFETCH_BYTES=0` 关跨请求预读——预读
  竞速会让「部分覆盖」类用例不确定，预读行为由 Go 单元测试覆盖。
- `EMBY_MEDIA_URL_ALLOWLIST=127.0.0.1` 让本地桩的重定向目标过
  SSRF 校验（起始 URL 本就不校验，只有重定向目标校验）。
- 用例是有状态序列（写穿→flush→命中），parity 按清单顺序逐例
  先 old 后 new，两边缓存演进一致；`/__flush` 用例保证写队列在
  命中用例前落盘。
- Drive 腿不做真对拍（起始 URL 写死 googleapis 域名、需真凭据），
  由 Go 单元测试以 httptest 桩覆盖（见 relay-spec.md 第 15 节）。
