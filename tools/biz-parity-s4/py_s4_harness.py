"""S4 对拍 Python 基准 harness（第 6 步 E 簇：通知 + TG 本体）。

与 Go cmd/biz 的 /__parity/s4/* 同形端点：函数级驱动 cedar 真
模块（notifications / tg_bot / updatedigest / new_media_notify /
api.admin 公告段），出站经进程内假服务拦截：

- 假 TG API（/fake-tg/bot<token>/<method>）：httpx 全形态改道
  （模块函数 + Client + AsyncClient 的 URL 重写），请求逐条写
  fake_http_log（kind='tg'）；getUpdates 按脚本批次供数。
- 假 seek.li（/fake-seekli/*）：同上改道，kind='seekli'。
- 假 webhook（/fake-hook）：种子把 webhook_url 直指此处，
  kind='hook'。
- 假 SMTP 不在本进程：run.sh 另起 fake_smtp.py（TLS 465），
  两侧 EmailChannel._deliver 直连，报文落 JSONL 文件。

时间冻结：tick/poller/newmedia 端点按请求里的 now 把相关模块
的 datetime 类替换为冻结子类，调用后恢复。

环境：CEDAR_REF、DATABASE_URL、SECRET_KEY、PORT（默认 18111）。
"""
import asyncio
import hashlib
import json
import os
import sys
import threading
from datetime import datetime

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

import httpx  # noqa: E402

PORT = int(os.environ.get("PORT", "18111"))
FAKE_TG = f"http://127.0.0.1:{PORT}/fake-tg"
FAKE_SEEKLI = f"http://127.0.0.1:{PORT}/fake-seekli"


def _rewrite(url):
    s = str(url)
    if s.startswith("https://api.telegram.org"):
        return FAKE_TG + s[len("https://api.telegram.org"):]
    if s.startswith("https://seek.li/openapi/v1"):
        return FAKE_SEEKLI + s[len("https://seek.li/openapi/v1"):]
    return s


_real_request = httpx.request
_real_get = httpx.get
_real_post = httpx.post


def _wrap(fn):
    def inner(method_or_url, *a, **kw):
        if fn in (_real_get, _real_post):
            url = method_or_url
            return fn(_rewrite(url), *a, **kw)
        method, url = method_or_url, a[0]
        return fn(method, _rewrite(url), *a[1:], **kw)
    return inner


httpx.request = _wrap(_real_request)
httpx.get = _wrap(_real_get)
httpx.post = _wrap(_real_post)


class _FakeClient(httpx.Client):
    def request(self, method, url, *a, **kw):
        return super().request(method, _rewrite(url), *a, **kw)


class _FakeAsyncClient(httpx.AsyncClient):
    async def request(self, method, url, *a, **kw):
        return await super().request(method, _rewrite(url), *a, **kw)


httpx.Client = _FakeClient
httpx.AsyncClient = _FakeAsyncClient

from fastapi import FastAPI, Request  # noqa: E402
from fastapi.responses import JSONResponse, PlainTextResponse  # noqa: E402

from backend.database import SessionLocal, engine  # noqa: E402
from sqlalchemy import text  # noqa: E402

from backend import notifications  # noqa: E402
from backend.tg_bot import poller, rankpush, playrank, router  # noqa: E402
from backend.tg_bot import login_token as tg_login_token  # noqa: E402
from backend.integrations import telegram as tg_integration  # noqa: E402
from backend.emby_server import new_media_notify  # noqa: E402
from backend.tg_bot import updatedigest  # noqa: E402
from backend.api import admin as admin_api  # noqa: E402

app = FastAPI()


@app.get("/__parity/state")
def parity_state():
    return {"ok": True}


# ---------------- 假服务请求日志 ----------------

def _log(kind, method, payload, headers=None):
    with engine.begin() as conn:
        conn.execute(text(
            "INSERT INTO fake_http_log (kind, method, path, headers, payload)"
            " VALUES (:k, :m, :p, :h, :pl)"),
            {"k": kind, "m": method, "p": "",
             "h": json.dumps(headers or {}, ensure_ascii=False),
             "pl": json.dumps(payload, ensure_ascii=False, default=str)})


# ---------------- 假 TG API ----------------

_tg_lock = threading.Lock()
_tg_state = {"batches": [], "fail_first": 0, "calls": 0, "msg_seq": 1000}


@app.post("/__parity/s4/set-updates")
async def set_updates(request: Request):
    body = await request.json()
    with _tg_lock:
        _tg_state["batches"] = [list(b) for b in body.get("batches", [])]
        _tg_state["fail_first"] = int(body.get("fail_first", 0))
        _tg_state["calls"] = 0
        _tg_state["msg_seq"] = 1000
    return {"ok": True}


async def _tg_payload(request: Request):
    ctype = request.headers.get("content-type", "")
    if "multipart/form-data" in ctype:
        form = await request.form()
        out = {}
        for k in form:
            v = form[k]
            if hasattr(v, "read"):
                data = await v.read()
                out[k] = {"__file__": v.filename or "",
                          "sha256": hashlib.sha256(data).hexdigest(),
                          "len": len(data)}
            else:
                try:
                    parsed = json.loads(v)
                    if isinstance(parsed, (dict, list)):
                        v = parsed
                except Exception:
                    pass
                out[k] = v
        return out
    if "application/json" in ctype:
        try:
            return await request.json()
        except Exception:
            return {}
    raw = await request.body()
    return {"__raw__": raw.decode("utf-8", "replace")}


@app.get("/fake-tg/bot{token}/getUpdates")
async def fake_get_updates(token: str, request: Request):
    params = {}
    for k, v in request.query_params.multi_items():
        if k in params:
            if isinstance(params[k], list):
                params[k].append(v)
            else:
                params[k] = [params[k], v]
        else:
            params[k] = v
    _log("tg", "getUpdates", params)
    with _tg_lock:
        _tg_state["calls"] += 1
        if _tg_state["fail_first"] > 0:
            _tg_state["fail_first"] -= 1
            return JSONResponse({"ok": False, "description": "fake boom"},
                                status_code=500)
        batch = _tg_state["batches"].pop(0) if _tg_state["batches"] else []
    return {"ok": True, "result": batch}


@app.post("/fake-tg/bot{token}/{method}")
async def fake_tg_method(token: str, method: str, request: Request):
    payload = await _tg_payload(request)
    _log("tg", method, payload)
    text_blob = json.dumps(payload, ensure_ascii=False)
    if "TGFAIL" in text_blob:
        return JSONResponse(
            {"ok": False, "description": "Bad Request: fake tg failure"},
            status_code=400)
    with _tg_lock:
        _tg_state["msg_seq"] += 1
        seq = _tg_state["msg_seq"]
    if method in ("sendMessage", "sendPhoto", "sendMediaGroup",
                  "sendEphemeralMessage"):
        return {"ok": True, "result": {"message_id": seq,
                                        "ephemeral_message_id": seq + 500000}}
    if method == "getMe":
        return {"ok": True, "result": {"id": 999, "is_bot": True,
                                        "username": "paritybot"}}
    return {"ok": True, "result": True}


# ---------------- 假 seek.li ----------------

@app.post("/fake-seekli/send")
async def fake_seekli_send(request: Request):
    payload = await request.json()
    headers = {k.lower(): v for k, v in request.headers.items()
               if k.lower() in ("authorization", "content-type")}
    _log("seekli", "send", payload, headers)
    if "FAIL500" in str(payload.get("subject") or ""):
        return PlainTextResponse("fake seekli exploded", status_code=500)
    return {"ok": True, "id": "fake-msg-1"}


@app.get("/fake-seekli/mailboxes")
async def fake_seekli_mailboxes(request: Request):
    _log("seekli", "mailboxes", None)
    return [{"id": 82449, "address": "noreply@seek.li", "name": "Aetrix"}]


# ---------------- 假 webhook ----------------

@app.post("/fake-hook")
async def fake_hook(request: Request):
    payload = await request.json()
    headers = {k.lower(): v for k, v in request.headers.items()
               if k.lower() in ("x-signature", "content-type")}
    _log("hook", "POST", payload, headers)
    return {"ok": True}


# ---------------- 时间冻结 ----------------

class FrozenDateTime(datetime):
    _frozen = None

    @classmethod
    def now(cls, tz=None):
        return cls._frozen

    @classmethod
    def today(cls):
        return cls._frozen


def _freeze(modules, now_iso):
    if not now_iso:
        return lambda: None
    frozen = datetime.fromisoformat(now_iso)
    FrozenDateTime._frozen = frozen
    saved = []
    modules = list(modules)
    try:
        from emby_server import portal as _portal_mod
        if _portal_mod not in modules:
            modules.append(_portal_mod)
    except Exception:
        pass
    try:
        import importlib as _il2
        _bp = _il2.import_module("backend.emby_server.portal")
        if _bp not in modules:
            modules.append(_bp)
    except Exception:
        pass
    # cedar 内部以 backend.<pkg> 别名导入同一批模块（sys.modules 里
    # 是另一对象），冻结必须两份都打，否则被调方读到真实时间。
    for mod in list(modules):
        alias = sys.modules.get("backend." + mod.__name__)
        if alias is None:
            try:
                import importlib
                alias = importlib.import_module("backend." + mod.__name__)
            except Exception:
                alias = None
        if alias is not None and alias is not mod:
            modules.append(alias)
    for mod in modules:
        saved.append((mod, getattr(mod, "datetime", None)))
        mod.datetime = FrozenDateTime

    def restore():
        for mod, val in saved:
            if val is not None:
                mod.datetime = val
    return restore


def _db():
    return SessionLocal()


# ---------------- 同形端点 ----------------

@app.post("/__parity/s4/notify-send")
async def p_notify_send(request: Request):
    body = await request.json()
    svc = notifications.NotificationService()
    kwargs = {}
    if "channels" in body:
        kwargs["channels"] = body["channels"]
    if body.get("message_type"):
        kwargs["message_type"] = body["message_type"]
    if "data" in body:
        kwargs["data"] = body["data"]
    results = await svc.send(int(body["user_id"]), body.get("title", ""),
                             body.get("content", ""), **kwargs)
    return {"results": results}


@app.post("/__parity/s4/notify-send-rich")
async def p_notify_send_rich(request: Request):
    body = await request.json()
    svc = notifications.NotificationService()
    ch = svc.channels.get("telegram")
    if ch is None:
        return {"ok": False, "error": "Telegram 通知未配置"}
    ok, error = await ch.send_rich(
        int(body["chat_id"]), text=body.get("text", ""),
        photos=body.get("photos") or [],
        title=body.get("title") or "通知")
    return {"ok": ok, "error": error}


@app.post("/__parity/s4/email-deliver")
async def p_email_deliver(request: Request):
    body = await request.json()
    svc = notifications.NotificationService()
    ch = svc.channels.get("email")
    if ch is None or type(ch).__name__ != "EmailChannel":
        return {"ok": False, "error": "邮件渠道未配置"}
    ok, error = await asyncio.to_thread(
        ch._deliver, body.get("to", ""), body.get("title", ""),
        body.get("content", ""))
    return {"ok": ok, "error": error}


@app.post("/__parity/s4/tg-dispatch")
async def p_tg_dispatch(request: Request):
    body = await request.json()
    def _run():
        db = _db()
        try:
            router.dispatch(db, body.get("update") or {})
        finally:
            db.close()
    await asyncio.to_thread(_run)
    return {"ok": True}


@app.post("/__parity/s4/poller-loop")
async def p_poller_loop(request: Request):
    # 与 Go Bot.ParityPollLoop 同胶水：心跳 → 清旧错 →
    # getUpdates → 整批处理后推进 offset；出错记 last_error 停轮。
    # poller 的 worker 线程在 harness 启动时已拉起（见底部）。
    def _run():
        db = _db()
        try:
            token = tg_integration.token(db)
            if not token:
                return {"offset": poller._get_offset(db), "error": "no_token"}
            offset = poller._get_offset(db)
            error_recorded = False
            for _ in range(20):
                poller._beat(db)
                if error_recorded:
                    poller._clear_poll_error(db)
                    error_recorded = False
                try:
                    updates = poller._poll_once(token, offset, 30)
                except Exception as exc:  # noqa: BLE001
                    poller._record_poll_error(db, exc)
                    return {"offset": offset, "error": str(exc)}
                if not updates:
                    return {"offset": offset, "error": None}
                def _persist(max_id):
                    db2 = _db()
                    try:
                        poller._save_offset(db2, max_id)
                    finally:
                        db2.close()
                poller._process_updates(updates, offset, _persist)
                offset = poller._get_offset(db)
            return {"offset": offset, "error": None}
        finally:
            db.close()
    return await asyncio.to_thread(_run)


@app.post("/__parity/s4/tick")
async def p_tick(request: Request):
    body = await request.json()
    kind = body.get("kind")
    def _run():
        mods = {"rankpush": [rankpush], "playrank": [playrank, rankpush],
                "digest": [updatedigest]}.get(kind, [])
        restore = _freeze(mods, body.get("now"))
        db = _db()
        try:
            if kind == "rankpush":
                actions = rankpush.run_scheduled_tick(db)
            elif kind == "playrank":
                actions = playrank.run_scheduled_tick(db)
            elif kind == "digest":
                actions = updatedigest.run_scheduled_tick(db)
            else:
                actions = []
            return {"actions": actions or []}
        finally:
            db.close()
            restore()
    return await asyncio.to_thread(_run)


@app.post("/__parity/s4/digest-preview")
async def p_digest_preview(request: Request):
    body = await request.json()
    restore = _freeze([updatedigest], body.get("now"))
    db = _db()
    try:
        _now = (datetime.fromisoformat(body["now"])
                if body.get("now") else datetime.now())
        movies, groups, _full = updatedigest._collect_window(db, _now)
        return {"text": updatedigest.build_message(groups, movies)}
    finally:
        db.close()
        restore()


@app.post("/__parity/s4/newmedia")
async def p_newmedia(request: Request):
    body = await request.json()
    restore = _freeze([new_media_notify], body.get("now"))
    try:
        started = body.get("started_at")
        started_dt = datetime.fromisoformat(started) if started else None
        # _do_notify 内部 asyncio.run：在无事件循环的线程里跑。
        await asyncio.to_thread(
            new_media_notify._do_notify,
            int(body["library_id"]), body.get("library_name", ""),
            started_dt)
        return {"ok": True}
    finally:
        restore()


@app.post("/__parity/s4/announce")
async def p_announce(request: Request):
    body = await request.json()
    db = _db()
    try:
        sent = await asyncio.to_thread(
            admin_api._send_announcement_to_tg_group,
            db, body.get("title", ""), body.get("content", ""))
        return {"sent": bool(sent)}
    finally:
        db.close()


@app.post("/__parity/s4/login-token")
async def p_login_token(request: Request):
    body = await request.json()
    token = tg_login_token.create_login_token(
        int(body["user_id"]), int(body["telegram_id"]))
    created = bool(token)
    first = second = None
    if created:
        first = tg_login_token.consume_login_token(token)
        second = tg_login_token.consume_login_token(token)
    return {"created": created, "first": first, "second": second}


@app.post("/__parity/s4/bot-status")
async def p_bot_status(request: Request):
    from backend.api import tg_bot_admin
    db = _db()
    try:
        return {"status": tg_bot_admin.bot_status(db)}
    finally:
        db.close()


# poller worker 线程（_process_updates 的消费端）：与
# poll_forever 启动段同形态，harness 进程内拉起一次。
for _ in range(4):
    threading.Thread(target=poller._worker_loop, daemon=True,
                     name="tg-bot-worker").start()


if __name__ == "__main__":
    import uvicorn

    uvicorn.run(app, host="127.0.0.1", port=PORT)
