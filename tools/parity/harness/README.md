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


# 只读面与图片对拍（第 2 步）

用第 0 步的 parity 工具把同一组请求打给 Python 现行只读面（最小
harness 挂 emby_router + media/image 路由）与 Go `cmd/readapi`，
两边连**同一**夹具 PostgreSQL、共用同一 EMBY_IMAGE_DIR。

## 组成

- `py_readapi_harness.py`：最小 FastAPI 应用（只挂协议面路由）。
- `readapi_seed.py`：用 cedar-stack 自身 ORM 建表并写确定性种子
  （用户/令牌/两库/电影主条目+同 tmdb 副本/未绑定条目/剧集+季+2 集/
  流/片段/演员/用户数据；图片文件用 PIL 生成，人物图按 landed
  摘要路径落盘）。夹具库需先开 `pg_trgm` 扩展。
- `../readapi-cases.json`：27 条 JSON 用例（浏览/列表/搜索/详情/
  季集/Resume/Latest/NextUp/收藏/已看/Counts/Filters/Intros/鉴权）。
- `readapi_deep_compare.py`：详情端点深比对（DirectPlayUrl 等含
  各自 base 的字段先归一化 host 再逐字段比；parity 本体不归一化，
  故详情 3 例在 parity 里只差 host:port，以深比对为准）。
- `readapi_image_check.sh`：图片专项（原图字节级、ETag/304、匿名
  门、变体两形、Range）。

## 跑法（muse 上的实际口径）

```bash
# 夹具目录 /data/home/parity-fixture：env.sh 含 DATABASE_URL（夹具库
# readapi_parity @ pg-repro 54399）、SECRET_KEY（两边同值）、
# EMBY_IMAGE_DIR、EMBY_LOCALIZE_IMAGES=1
source env.sh
CEDAR_REF=/data/home/worktrees/cedar-ref \
  /data/home/smoke-venv/bin/python tools/parity/harness/readapi_seed.py
# Python 侧（18090）
uvicorn py_readapi_harness:app --host 127.0.0.1 --port 18090 &
# Go 侧（18082）
READAPI_GO_ADDR=:18082 ./readapi &
# 对拍
./parity -old http://127.0.0.1:18090 -new http://127.0.0.1:18082 \
  -file tools/parity/readapi-cases.json -ignore timestamp
python3 tools/parity/harness/readapi_deep_compare.py
bash tools/parity/harness/readapi_image_check.sh
```

2026-11-29 实测：parity 24/27（3 条详情只差各自 base 的 host:port，
深比对 4/4 全等）、图片专项 16/16、深比对覆盖 M1/M3/EP1/S1 详情。
夹具用户刻意无订阅：DirectPlayUrl 走 api_key 回显（确定性），
play_sign 签名路径由 Go 单元测试与第 1 步向量覆盖。
