#!/usr/bin/env python3
"""对拍用 Python 中继 harness：把 cedar-stack 现行 serve_mount_relay_
async 以与 Go cmd/relay 相同的内部契约暴露出来，供 parity 工具对拍。

契约（与 cmd/relay 一致）：
  GET /relay/mount?u=<上游URL>&identity=<热缓存身份>&media_type=<mt>
      上游凭据头以 X-Relay-Fwd-<头名> 传入（值 URL 转义）；
      X-Pickcode 直接以同名头传入。
  GET /__flush   等热缓存写队列排空（relay_hot_cache.flush_writes）

跑法（在 cedar-stack 仓根目录、能 import backend 的 venv 里）：
  RELAY_HOT_CACHE_DIR=/tmp/parity-cache-py \
  RELAY_HOT_CACHE_PREFETCH_BYTES=0 \
  EMBY_MEDIA_URL_ALLOWLIST=127.0.0.1 \
  python -m uvicorn py_relay_harness:app --host 127.0.0.1 --port 18080
（PREFETCH_BYTES=0 关跨请求预读：预读竞速会让部分覆盖类用例不确定，
预读行为由 Go 单元测试覆盖。）
"""
import urllib.parse

from fastapi import FastAPI, Request

from backend.emby_server import relay_hot_cache, streaming

app = FastAPI()


@app.api_route("/relay/mount", methods=["GET"])
async def mount(request: Request):
    q = request.query_params
    headers = {}
    for name, value in request.headers.items():
        if name.lower().startswith("x-relay-fwd-"):
            headers[name[len("x-relay-fwd-"):]] = urllib.parse.unquote(value)
    if "x-pickcode" in request.headers:
        headers["X-Pickcode"] = request.headers["x-pickcode"]
    return await streaming.serve_mount_relay_async(
        q["u"],
        request,
        headers=headers,
        media_type=q.get("media_type") or "video/mp4",
        hot_identity=q.get("identity") or None,
    )


@app.get("/__flush")
async def flush():
    relay_hot_cache.flush_writes()
    return {"flushed": True}
