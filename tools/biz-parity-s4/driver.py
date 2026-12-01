"""S4 对拍 driver（E 簇）：同一用例序列双跑 py harness（18111）
与 Go cmd/biz（18112），每例收集 {status, body, derived}：
body=端点返回，derived=假服务捕获段（fake_http_log / SMTP
JSONL）+ DB 终态快照。compare.py 深比。

用法：driver.py --base http://127.0.0.1:18111 \
  --db postgresql://.../biz_parity4_py \
  --fakedb postgresql://.../biz_parity4_py \
  --smtplog /path/smtp.jsonl --out result.json
"""
import argparse
import email
import json
import sys
import urllib.request

import psycopg2
import psycopg2.extras

GROUP = -100123
PYBASE = "http://127.0.0.1:18111"  # 假服务宿主（py harness）恒在此
NOW_TICK = "2026-01-05T20:35:00"
NOW_PLAY = "2026-01-05T21:35:00"


def http_post(base, path, payload):
    req = urllib.request.Request(
        base + path, method="POST",
        data=json.dumps(payload).encode(),
        headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=60) as resp:
            return resp.status, json.loads(resp.read().decode())
    except urllib.error.HTTPError as e:
        return e.code, {"error": e.read().decode()[:200]}


class Side:
    def __init__(self, base, db_url, fakedb_url, smtplog):
        self.base = base
        self.db = psycopg2.connect(db_url)
        self.db.autocommit = True
        self.fakedb = psycopg2.connect(fakedb_url)
        self.fakedb.autocommit = True
        self.smtplog = smtplog

    def q(self, sql, args=(), one=False, db=None):
        cur = (db or self.db).cursor(cursor_factory=psycopg2.extras.RealDictCursor)
        cur.execute(sql, args)
        if cur.description is None:
            cur.close()
            return None if one else []
        rows = [dict(r) for r in cur.fetchall()]
        cur.close()
        return (rows[0] if rows else None) if one else rows

    def fake_marker(self):
        row = self.q("SELECT coalesce(max(id),0) AS m FROM fake_http_log",
                     one=True, db=self.fakedb)
        return row["m"]

    def fake_segment(self, marker):
        rows = self.q(
            "SELECT kind, method, headers, payload FROM fake_http_log"
            " WHERE id > %s ORDER BY id", (marker,), db=self.fakedb)
        out = []
        for r in rows:
            try:
                payload = json.loads(r["payload"]) if r["payload"] else None
            except ValueError:
                payload = r["payload"]
            try:
                headers = json.loads(r["headers"]) if r["headers"] else {}
            except ValueError:
                headers = {}
            out.append({"kind": r["kind"], "method": r["method"],
                        "headers": headers, "payload": payload})
        return out

    def smtp_marker(self):
        try:
            with open(self.smtplog, encoding="utf-8") as fh:
                return sum(1 for _ in fh)
        except FileNotFoundError:
            return 0

    def smtp_segment(self, marker):
        out = []
        try:
            with open(self.smtplog, encoding="utf-8") as fh:
                lines = fh.readlines()[marker:]
        except FileNotFoundError:
            lines = []
        for line in lines:
            rec = json.loads(line)
            msg = email.message_from_string(rec["data"])
            body_b64 = msg.get_payload()
            import base64 as b64mod
            from email.header import decode_header

            def dec(v):
                if v is None:
                    return None
                parts = []
                for chunk, enc in decode_header(v):
                    if isinstance(chunk, bytes):
                        parts.append(chunk.decode(enc or "utf-8", "replace"))
                    else:
                        parts.append(chunk)
                return "".join(parts)

            try:
                body = b64mod.b64decode(body_b64).decode("utf-8")
            except Exception:
                body = body_b64
            out.append({
                "subject": dec(msg["Subject"]), "from": dec(msg["From"]),
                "to": msg["To"], "body": body,
                "content_type": msg["Content-Type"],
            })
        return out

    def set_cfg(self, key, value):
        self.q("INSERT INTO system_configs (key, value, description, updated_at)"
               " VALUES (%s, %s, 'driver', now())"
               " ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value",
               (key, value))

    def del_cfg(self, key):
        self.q("DELETE FROM system_configs WHERE key = %s", (key,))

    def get_cfg(self, key):
        row = self.q("SELECT value FROM system_configs WHERE key = %s",
                     (key,), one=True)
        return row["value"] if row else None

    def history(self, user_marker=None):
        rows = self.q(
            "SELECT notification_type, target, title, content, status,"
            " error_message FROM notification_history ORDER BY id")
        return rows

    def station(self, user_id):
        return self.q(
            "SELECT to_user_id AS user_id, title, content, message_type,"
            " related_id FROM station_messages"
            " WHERE to_user_id = %s ORDER BY id",
            (user_id,))


CASES = []


def case(name):
    def deco(fn):
        CASES.append((name, fn))
        return fn
    return deco


def post(side, path, payload):
    return http_post(side.base, path, payload)


# ---------------- 通知中枢 ----------------

@case("n01_inapp_default")
def _(side):
    st, body = post(side, "/__parity/s4/notify-send", {
        "user_id": 2, "title": "站内标题", "content": "站内正文"})
    return st, body, {"station": side.station(2), "history": side.history()}


@case("n02_telegram_ok")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/notify-send", {
        "user_id": 2, "title": "电报标题", "content": "电报正文",
        "channels": ["telegram"]})
    return st, body, {"fake": side.fake_segment(m), "history": side.history()}


@case("n03_telegram_unbound")
def _(side):
    st, body = post(side, "/__parity/s4/notify-send", {
        "user_id": 3, "title": "无绑标题", "content": "无绑正文",
        "channels": ["telegram"]})
    return st, body, {"history": side.history()}


@case("n04_seekli_ok")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/notify-send", {
        "user_id": 2, "title": "验证码 1234", "content": "您的验证码是 1234",
        "channels": ["email"]})
    seg = side.fake_segment(m)
    return st, body, {"fake": seg, "history": side.history()}


@case("n05_seekli_fail500")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/notify-send", {
        "user_id": 2, "title": "FAIL500 验证码", "content": "会失败",
        "channels": ["email"]})
    return st, body, {"fake": side.fake_segment(m), "history": side.history()}


@case("n06_seekli_day_limit")
def _(side):
    side.q(
        "INSERT INTO notification_history (notification_type, target, title,"
        " content, status, sent_at, created_at)"
        " SELECT 'email', 'member@fixture.test', '填充', '填充', 'sent',"
        " now(), now() FROM generate_series(1, 100)")
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/notify-send", {
        "user_id": 2, "title": "超限标题", "content": "超限正文",
        "channels": ["email"]})
    seg = side.fake_segment(m)
    hist = [h for h in side.history() if h["title"] == "超限标题"]
    return st, body, {"fake": seg, "history": hist}


@case("n07_aggregate_mixed")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/notify-send", {
        "user_id": 2, "title": "聚合标题", "content": "聚合正文",
        "channels": ["in_app", "telegram", "email", "bogus"]})
    hist = [h for h in side.history() if h["title"] == "聚合标题"]
    return st, body, {"fake": side.fake_segment(m), "history": hist,
                      "station": side.station(2)}


@case("n08_rich_text_only")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/notify-send-rich", {
        "chat_id": 222222, "text": "<b>富文本</b>通知", "photos": [],
        "title": "富标题"})
    hist = [h for h in side.history() if h["title"] == "富标题"]
    return st, body, {"fake": side.fake_segment(m), "history": hist}


@case("n09_rich_one_photo")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/notify-send-rich", {
        "chat_id": 222222, "text": "<b>单图</b>文案",
        "photos": ["https://img.fixture/p1.jpg"], "title": "单图标题"})
    return st, body, {"fake": side.fake_segment(m)}


@case("n10_rich_media_group")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/notify-send-rich", {
        "chat_id": 222222, "text": "<b>组图</b>文案",
        "photos": ["https://img.fixture/a.jpg", "https://img.fixture/b.jpg",
                   "https://img.fixture/c.jpg"], "title": "组图标题"})
    return st, body, {"fake": side.fake_segment(m)}


@case("n11_rich_long_caption")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/notify-send-rich", {
        "chat_id": 222222, "text": "<b>" + "长" * 1500,
        "photos": ["https://img.fixture/p1.jpg"], "title": "长图标题"})
    return st, body, {"fake": side.fake_segment(m)}


@case("n12_webhook_ok")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/notify-send", {
        "user_id": 2, "title": "钩子标题", "content": "钩子正文",
        "channels": ["webhook"], "data": {"k": "v"}})
    seg = side.fake_segment(m)
    for entry in seg:
        entry["headers"] = {"x-signature": bool(
            entry["headers"].get("x-signature"))}
        if isinstance(entry.get("payload"), dict):
            entry["payload"].pop("ts", None)
    hist = [h for h in side.history() if h["title"] == "钩子标题"]
    return st, body, {"fake": seg, "history": hist}


@case("n13_smtp_ok")
def _(side):
    side.set_cfg("email_provider", "smtp")
    m = side.smtp_marker()
    st, body = post(side, "/__parity/s4/email-deliver", {
        "to": "member@fixture.test", "title": "SMTP 标题",
        "content": "SMTP 正文一\n第二行"})
    return st, body, {"smtp": side.smtp_segment(m)}


@case("n14_smtp_reject")
def _(side):
    st, body = post(side, "/__parity/s4/email-deliver", {
        "to": "reject@fixture.test", "title": "会被拒", "content": "拒收"})
    return st, {"ok": body.get("ok"), "has_error": bool(body.get("error"))}, {}


@case("n15_seekli_mailbox_fetch")
def _(side):
    side.set_cfg("email_provider", "seekli")
    side.set_cfg("seekli_mailbox_id", "abc")
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/notify-send", {
        "user_id": 2, "title": "邮箱解析", "content": "解析正文",
        "channels": ["email"]})
    return st, body, {"fake": side.fake_segment(m)}


# ---------------- TG 分发 ----------------

def upd(uid, msg):
    return {"update_id": uid, "message": msg}


def pmsg(mid, tg, chat, text, **extra):
    m = {"message_id": mid, "from": {"id": tg, "first_name": "T"},
         "chat": {"id": chat, "type": "private"}, "text": text}
    m.update(extra)
    return m


def gmsg(mid, tg, chat, text, **extra):
    m = {"message_id": mid, "from": {"id": tg, "first_name": "T"},
         "chat": {"id": chat, "type": "supergroup"}, "text": text}
    m.update(extra)
    return m


def dispatch(side, update):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/tg-dispatch", {"update": update})
    return st, body, {"fake": side.fake_segment(m)}


@case("t01_start_private_unbound")
def _(side):
    return dispatch(side, upd(1, pmsg(1, 333333, 333333, "/start")))


@case("t02_start_private_bound")
def _(side):
    return dispatch(side, upd(2, pmsg(2, 222222, 222222, "/start")))


@case("t03_bind_code_ok")
def _(side):
    st, body, d = dispatch(side, upd(3, pmsg(3, 333333, 333333, "654321")))
    user = side.q("SELECT telegram_id FROM web_users WHERE id = 3",
                  one=True)
    code = side.q("SELECT used_at IS NOT NULL AS used FROM tg_bind_codes"
                  " WHERE id = 1", one=True)
    d.update({"user_tg": user["telegram_id"], "code_used": code["used"]})
    return st, body, d


@case("t04_bind_wrong_five")
def _(side):
    texts = []
    m = side.fake_marker()
    for i in range(5):
        st, body = post(side, "/__parity/s4/tg-dispatch", {
            "update": upd(10 + i, pmsg(10 + i, 555555, 555555, "999999"))})
    seg = side.fake_segment(m)
    return 200, {"ok": True}, {"fake": seg}


@case("t05_group_start")
def _(side):
    return dispatch(side, upd(20, gmsg(20, 222222, GROUP, "/start")))


@case("t06_group_not_whitelisted")
def _(side):
    return dispatch(side, upd(21, gmsg(21, 222222, -999888, "/start")))


@case("t07_unknown_command")
def _(side):
    return dispatch(side, upd(22, pmsg(22, 222222, 222222, "/foobar")))


@case("t08_me_bound")
def _(side):
    return dispatch(side, upd(23, pmsg(23, 222222, 222222, "/me")))


@case("t09_callback_account")
def _(side):
    m = side.fake_marker()
    update = {"update_id": 24, "callback_query": {
        "id": "cbq-1", "from": {"id": 222222, "first_name": "T"},
        "data": "menu:account",
        "message": {"message_id": 77,
                    "chat": {"id": 222222, "type": "private"},
                    "text": "旧面板"}}}
    st, body = post(side, "/__parity/s4/tg-dispatch", {"update": update})
    return st, body, {"fake": side.fake_segment(m)}


@case("t10_group_bind_code_void")
def _(side):
    st, body, d = dispatch(side, upd(25, gmsg(25, 222222, GROUP, "222222")))
    code = side.q("SELECT used_at IS NOT NULL AS used FROM tg_bind_codes"
                  " WHERE id = 2", one=True)
    d.update({"code_used": code["used"]})
    return st, body, d


@case("t11_anon_identity_cmd")
def _(side):
    msg = gmsg(26, 1087968824, GROUP, "/me",
               sender_chat={"id": GROUP, "type": "supergroup",
                            "title": "夹具群"})
    return dispatch(side, upd(26, msg))


@case("t12_private_only_in_group")
def _(side):
    return dispatch(side, upd(27, gmsg(27, 222222, GROUP, "/request")))


# ---------------- poller ----------------

@case("p01_poller_flow")
def _(side):
    side.q(
        "INSERT INTO tg_bind_codes (id, code, user_id, created_at,"
        " expires_at, fail_count) VALUES (9, '777777', 3, now(),"
        " now() + interval '1 day', 0) ON CONFLICT (id) DO NOTHING")
    batches = [
        [upd(9001, pmsg(1, 333333, 333333, "777777"))],
        [upd(9002, pmsg(2, 222222, 222222, "/start"))],
    ]
    http_post(PYBASE, "/__parity/s4/set-updates",
              {"batches": batches, "fail_first": 0})
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/poller-loop", {})
    cfg = {r["key"]: r["value"] for r in side.q(
        "SELECT key, value FROM system_configs WHERE key IN"
        " ('tg_bot_update_offset', 'tg_bot_poller_last_error')")}
    hb = side.get_cfg("tg_bot_poller_heartbeat")
    return st, body, {
        "fake": side.fake_segment(m),
        "offset_cfg": cfg.get("tg_bot_update_offset"),
        "last_error": cfg.get("tg_bot_poller_last_error"),
        "heartbeat_set": bool(hb),
    }


@case("p02_poller_error")
def _(side):
    http_post(PYBASE, "/__parity/s4/set-updates",
              {"batches": [], "fail_first": 1})
    st, body = post(side, "/__parity/s4/poller-loop", {})
    err = side.get_cfg("tg_bot_poller_last_error") or ""
    return st, {"offset": body.get("offset"),
                "error_has_http500": "getUpdates HTTP 500" in (body.get("error") or "")}, \
        {"last_error_has_http500": "getUpdates HTTP 500" in err}


# ---------------- ticks ----------------

@case("r01_rankpush_day")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/tick",
                    {"kind": "rankpush", "now": NOW_TICK})
    seg = side.fake_segment(m)
    for entry in seg:
        if isinstance(entry.get("payload"), dict):
            entry["payload"].pop("photo", None)
    return st, body, {"fake": seg,
                      "last_daily": side.get_cfg("bot_rankpush_last_daily")}


@case("r02_rankpush_again")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/tick",
                    {"kind": "rankpush", "now": NOW_TICK})
    return st, body, {"fake": side.fake_segment(m)}


@case("r03_playrank_text")
def _(side):
    side.set_cfg("bot_playrank_poster_enabled", "0")
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/tick",
                    {"kind": "playrank", "now": NOW_PLAY})
    return st, body, {"fake": side.fake_segment(m),
                      "last_run": side.get_cfg("bot_playrank_last_run")}


@case("r04_playrank_again")
def _(side):
    st, body = post(side, "/__parity/s4/tick",
                    {"kind": "playrank", "now": NOW_PLAY})
    return st, body, {}


@case("d01_digest_push")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/tick",
                    {"kind": "digest", "now": NOW_TICK})
    sent = side.q("SELECT item_id, kind FROM tg_update_digest_sent"
                  " ORDER BY item_id")
    wm = side.get_cfg("bot_update_digest_watermark")
    return st, body, {"fake": side.fake_segment(m), "sent": sent,
                      "watermark": json.loads(wm) if wm else None,
                      "last_run": side.get_cfg("bot_update_digest_last_run")}


@case("d02_digest_again")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/tick",
                    {"kind": "digest", "now": NOW_TICK})
    return st, body, {"fake": side.fake_segment(m)}


@case("d03_digest_chunk_4096")
def _(side):
    # 清掉种子 digest 素材，改用 52 个短名剧组凑长：preview 实测
    # 后微调第一组剧名长度，把整条文本调到恰 4096 / 4097 两档
    # 分别验分片（name 列 varchar(300)，单名凑不到 4096）。
    side.q("DELETE FROM tg_update_digest_sent")
    side.q("DELETE FROM emby_items WHERE id IN (301,302,401,411,421,422,423)")
    for g in range(52):
        sid = 701 + g * 10
        nm = "凑长剧" + "剧" * 57
        side.q(
            "INSERT INTO emby_items (id, guid, name, item_type, library_id,"
            " date_added, has_identity, is_hidden, sort_name, production_year)"
            " VALUES (%s, %s, %s, 'series', 2,"
            " '2026-01-04 09:00:00', true, false, %s, 2025)",
            (sid, f"guid-{sid}", nm, nm))
        side.q(
            "INSERT INTO emby_items (id, guid, name, item_type, library_id,"
            " date_added, has_identity, is_hidden, sort_name, series_id,"
            " season_number) VALUES (%s, %s, %s, 'season', 2,"
            " '2026-01-04 09:00:00', true, false, %s, %s, 1)",
            (sid + 1, f"guid-{sid + 1}", nm + " 第 1 季", nm + " 第 1 季", sid))
        side.q(
            "INSERT INTO emby_items (id, guid, name, item_type, library_id,"
            " date_added, has_identity, is_hidden, sort_name, series_id,"
            " parent_id, season_number, episode_number)"
            " VALUES (%s, %s, %s, 'episode', 2, '2026-01-04 11:00:00',"
            " true, false, %s, %s, %s, 1, 1)",
            (sid + 2, f"guid-{sid + 2}", nm + " S01E1", nm + " S01E1",
             sid, sid + 1))
    side.set_cfg("bot_update_digest_watermark",
                 '{"t": "2026-01-03T00:00:00", "id": 0}')
    side.set_cfg("bot_update_digest_last_run", "2026-01-01T00:00:00")

    def preview_len():
        st, body = post(side, "/__parity/s4/digest-preview",
                        {"now": NOW_TICK})
        return len(body["text"]), body["text"]

    length, _ = preview_len()
    pad = 4096 - length
    cur = side.q("SELECT name FROM emby_items WHERE id = 701",
                 one=True)["name"]
    if pad >= 0:
        name = cur + "剧" * pad
    else:
        name = cur[:len(cur) + pad]
    assert 0 < len(name) <= 300, f"name len {len(name)} out of range"
    side.q("UPDATE emby_items SET name = %s WHERE id = 701", (name,))
    length, text = preview_len()
    assert length == 4096, f"preview len {length} != 4096"
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/tick",
                    {"kind": "digest", "now": NOW_TICK})
    seg1 = side.fake_segment(m)
    texts1 = [e["payload"].get("text") for e in seg1
              if e["method"] == "sendMessage"]
    # 再加一字 → 4097 → 必须切成两条。
    side.q("UPDATE emby_items SET name = name || '剧' WHERE id = 701")
    side.q("DELETE FROM tg_update_digest_sent")
    side.set_cfg("bot_update_digest_watermark",
                 '{"t": "2026-01-03T00:00:00", "id": 0}')
    side.set_cfg("bot_update_digest_last_run", "2026-01-01T00:00:00")
    length, _ = preview_len()
    assert length == 4097, f"preview len {length} != 4097"
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/tick",
                    {"kind": "digest", "now": NOW_TICK})
    seg2 = side.fake_segment(m)
    texts2 = [e["payload"].get("text") for e in seg2
              if e["method"] == "sendMessage"]
    return st, {"len4096_chunks": len(texts1),
                "len4096_lens": [len(t) for t in texts1],
                "len4097_chunks": len(texts2),
                "len4097_lens": [len(t) for t in texts2]}, {}


@case("m01_newmedia_movie_lib")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/newmedia", {
        "library_id": 1, "library_name": "电影库",
        "started_at": "2026-01-05T09:00:00", "now": NOW_TICK})
    return st, body, {"fake": side.fake_segment(m)}


@case("m02_newmedia_series_lib")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/newmedia", {
        "library_id": 2, "library_name": "剧集库",
        "started_at": "2026-01-05T09:00:00", "now": NOW_TICK})
    return st, body, {"fake": side.fake_segment(m)}


@case("a01_announce_short")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/announce", {
        "title": "维护通知", "content": "今晚 23 点维护半小时。"})
    return st, body, {"fake": side.fake_segment(m)}


@case("a02_announce_long")
def _(side):
    m = side.fake_marker()
    st, body = post(side, "/__parity/s4/announce", {
        "title": "长公告", "content": "长" * 4000})
    seg = side.fake_segment(m)
    texts = [e["payload"].get("text", "") for e in seg
             if e["method"] == "sendMessage"]
    return st, body, {"text_lens": [len(t) for t in texts],
                      "text_tail": [t[-3:] for t in texts]}


@case("l01_login_token")
def _(side):
    st, body = post(side, "/__parity/s4/login-token", {
        "user_id": 2, "telegram_id": 222222})
    return st, body, {}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True)
    ap.add_argument("--db", required=True)
    ap.add_argument("--fakedb", required=True)
    ap.add_argument("--smtplog", required=True)
    ap.add_argument("--out", required=True)
    args = ap.parse_args()
    side = Side(args.base, args.db, args.fakedb, args.smtplog)
    results = []
    for name, fn in CASES:
        try:
            status, body, derived = fn(side)
        except Exception as exc:  # noqa: BLE001
            status, body, derived = -1, {"driver_error": repr(exc)}, {}
        results.append({"name": name, "status": status, "body": body,
                        "derived": derived})
        print(f"case {name}: status={status}")
    with open(args.out, "w", encoding="utf-8") as fh:
        json.dump({"cases": results}, fh, ensure_ascii=False, default=str)
    return 0


if __name__ == "__main__":
    sys.exit(main())
