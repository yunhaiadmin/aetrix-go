"""S1 对拍 driver：对一个 base URL 跑完整用例序列并落结果 JSON。

同一 driver 分别打 Python harness 与 Go biz（各自同构种子库），
结果由 compare.py 深比（状态码 + 响应体 + 终态 DB 快照 + TG 桩
请求日志）。

用法：python driver.py --base http://127.0.0.1:18091 \
    --db postgresql://.../biz_parity_py --stub http://127.0.0.1:18093 \
    --plugin-dir /path/plugins_data --pkg-priv <b64> --pkg-pub <b64> \
    --out result-py.json [--phase-f]
"""
import argparse
import base64
import hashlib
import hmac
import json
import os
import sys
import time

sys.path.insert(0, os.environ.get("CEDAR_REF", os.path.expanduser("~/workspace/tmp/cedar-ref")))

import httpx  # noqa: E402
import psycopg2  # noqa: E402

SECRET = os.environ.get("SECRET_KEY", "biz-parity-secret")


def mint_token(user_id, tv=0):
    def b64(b):
        return base64.urlsafe_b64encode(b).rstrip(b"=").decode()
    header = b64(json.dumps({"alg": "HS256", "typ": "JWT"}, separators=(",", ":")).encode())
    payload = b64(json.dumps({
        "sub": str(user_id), "tv": tv, "type": "access",
        "exp": int(time.time()) + 3600, "jti": "parityjti%d" % user_id,
    }, separators=(",", ":")).encode())
    sig = hmac.new(SECRET.encode(), f"{header}.{payload}".encode(),
                   hashlib.sha256).digest()
    return f"{header}.{payload}.{b64(sig)}"


ADMIN = {"Authorization": "Bearer " + mint_token(1)}
ALICE = {"Authorization": "Bearer " + mint_token(2)}
BOB = {"Authorization": "Bearer " + mint_token(3)}


class Driver:
    def __init__(self, args):
        self.base = args.base.rstrip("/")
        self.stub = args.stub.rstrip("/")
        self.plugin_dir = args.plugin_dir
        self.pkg_priv = args.pkg_priv
        self.pkg_pub = args.pkg_pub
        self.conn = psycopg2.connect(args.db)
        self.conn.autocommit = True
        self.cases = []
        self.client = httpx.Client(timeout=30, headers={"Connection": "close"})

    def rec(self, name, status, body, compare="full"):
        body = body.replace(self.plugin_dir, "<plugdir>")
        try:
            parsed = json.loads(body)
        except Exception:
            parsed = None
        self.cases.append({"name": name, "status": status,
                           "body": parsed if parsed is not None else body,
                           "compare": compare})
        return parsed

    def call(self, name, method, path, headers=None, json_body=None,
             raw=None, files=None, compare="full"):
        kw = {}
        if headers:
            kw["headers"] = dict(headers)  # 拷贝：raw 分支会写 Content-Type，不许污染共享 dict
        if json_body is not None:
            kw["json"] = json_body
        if raw is not None:
            kw["content"] = raw
            kw.setdefault("headers", {})["Content-Type"] = "application/json"
        if files:
            kw["files"] = files
        r = self.client.request(method, self.base + path, **kw)
        return self.rec(name, r.status_code, r.text, compare)

    # ---------------- Phase A：鉴权与分发基础 ----------------
    def phase_a(self):
        self.call("A1-no-token", "GET", "/api/plugins/aetrix.tickets/tickets")
        self.call("A2-bad-token", "GET", "/api/plugins/aetrix.tickets/tickets",
                  headers={"Authorization": "Bearer bogus.token.here"})
        self.call("A3-alice-list", "GET", "/api/plugins/aetrix.tickets/tickets", ALICE)
        self.call("A4-alice-list-closed", "GET",
                  "/api/plugins/aetrix.tickets/tickets?status_filter=closed", ALICE)
        self.call("A5-bob-list", "GET", "/api/plugins/aetrix.tickets/tickets", BOB)
        self.call("A6-alice-detail", "GET", "/api/plugins/aetrix.tickets/tickets/1", ALICE)
        self.call("A7-alice-foreign", "GET", "/api/plugins/aetrix.tickets/tickets/2", ALICE)
        self.call("A8-alice-msgs", "GET",
                  "/api/plugins/aetrix.tickets/tickets/1/messages", ALICE)
        self.call("A9-bob-msgs", "GET",
                  "/api/plugins/aetrix.tickets/tickets/2/messages", BOB)
        self.call("A10-unknown-plugin", "GET", "/api/plugins/aetrix.unknown/x", ALICE)
        self.call("A11-unknown-route", "GET", "/api/plugins/aetrix.tickets/nope", ALICE)
        self.call("A12-user-on-admin-ext", "GET",
                  "/api/admin/plugins/aetrix.tickets/ext/tickets", ALICE)
        self.call("A13-admin-ext-list", "GET",
                  "/api/admin/plugins/aetrix.tickets/ext/tickets", ADMIN)
        self.call("A14-admin-ext-msgs", "GET",
                  "/api/admin/plugins/aetrix.tickets/ext/tickets/2/messages", ADMIN)
        self.call("A15-head-mgmt", "HEAD", "/api/admin/plugins", ADMIN)
        self.call("A16-options-dispatch", "OPTIONS",
                  "/api/plugins/aetrix.tickets/tickets", ALICE)

    # ---------------- Phase B：工单写路径 ----------------
    def phase_b(self):
        self.call("B1-create", "POST", "/api/plugins/aetrix.tickets/tickets", ALICE,
                  json_body={"title": "新工单", "message": "内容一二三",
                             "category": "playback"})
        self.call("B2-create-missing", "POST", "/api/plugins/aetrix.tickets/tickets",
                  ALICE, json_body={"title": "缺内容"})
        self.call("B3-user-reply", "POST",
                  "/api/plugins/aetrix.tickets/tickets/1/messages", ALICE,
                  json_body={"message": "还是卡"})
        self.call("B4-user-reply-empty", "POST",
                  "/api/plugins/aetrix.tickets/tickets/1/messages", ALICE,
                  json_body={"message": "   "})
        self.call("B5-reply-closed", "POST",
                  "/api/plugins/aetrix.tickets/tickets/2/messages", BOB,
                  json_body={"message": "再看看"})
        self.call("B6-close-closed", "POST",
                  "/api/plugins/aetrix.tickets/tickets/2/close", BOB,
                  json_body={})
        self.call("B7-admin-reply", "POST",
                  "/api/admin/plugins/aetrix.tickets/ext/tickets/1/reply", ADMIN,
                  json_body={"message": "已定位，重启试试"})
        self.poll_dispatch_audit()
        self.call("B8-admin-update", "PUT",
                  "/api/admin/plugins/aetrix.tickets/ext/tickets/1", ADMIN,
                  json_body={"status": "processing", "priority": "high"})
        self.call("B9-admin-close", "POST",
                  "/api/admin/plugins/aetrix.tickets/ext/tickets/3/close", ADMIN,
                  json_body={})
        self.call("B10-admin-list-keyword", "GET",
                  "/api/admin/plugins/aetrix.tickets/ext/tickets?keyword=卡顿", ADMIN)

    def poll_dispatch_audit(self):
        cur = self.conn.cursor()
        n = 0
        for _ in range(50):
            cur.execute("SELECT COUNT(*) FROM admin_logs "
                        "WHERE action = 'plugin_admin_dispatch'")
            n = cur.fetchone()[0]
            if n >= 1:
                break
            time.sleep(0.1)
        self.cases.append({"name": "B7b-dispatch-audit-landed",
                           "status": 200, "body": {"count_at_least_1": n >= 1},
                           "compare": "full"})

    # ---------------- Phase C：插件管理端 ----------------
    def phase_c(self):
        self.call("C1-list", "GET", "/api/admin/plugins", ADMIN)
        self.call("C2-detail-tickets", "GET", "/api/admin/plugins/aetrix.tickets", ADMIN)
        self.call("C3-detail-unknown", "GET", "/api/admin/plugins/aetrix.unknown", ADMIN)
        self.call("C4-config-empty", "PUT", "/api/admin/plugins/aetrix.tickets/config",
                  ADMIN, json_body={})
        self.call("C5-config-unknown-key", "PUT",
                  "/api/admin/plugins/aetrix.tickets/config", ADMIN,
                  json_body={"bogus": 1})
        self.call("C6-config-badjson", "PUT",
                  "/api/admin/plugins/aetrix.tickets/config", ADMIN, raw="not json")
        self.call("C7-config-list", "PUT",
                  "/api/admin/plugins/aetrix.tickets/config", ADMIN, raw="[1,2]")
        self.call("C8-config-empty-body", "PUT",
                  "/api/admin/plugins/aetrix.tickets/config", ADMIN, raw="")
        self.call("C9-disable", "POST", "/api/admin/plugins/aetrix.tickets/disable",
                  ADMIN, json_body={})
        self.call("C10-dispatch-while-disabled", "GET",
                  "/api/plugins/aetrix.tickets/tickets", ALICE)
        self.call("C11-enable", "POST", "/api/admin/plugins/aetrix.tickets/enable",
                  ADMIN, json_body={})
        self.call("C12-purge-preview", "GET",
                  "/api/admin/plugins/aetrix.tickets/purge-preview", ADMIN)
        self.call("C13-purge-wrong-confirm", "POST",
                  "/api/admin/plugins/aetrix.tickets/purge-data", ADMIN,
                  json_body={"confirm_id": "nope"})
        self.call("C14-purge-while-enabled", "POST",
                  "/api/admin/plugins/aetrix.tickets/purge-data", ADMIN,
                  json_body={"confirm_id": "aetrix.tickets"})
        self.call("C15-uninstall-builtin", "DELETE", "/api/admin/plugins/aetrix.tickets",
                  ADMIN)
        self.call("C16-detail-tombstone", "GET", "/api/admin/plugins/aetrix.tickets",
                  ADMIN)
        self.call("C17-dispatch-tombstone", "GET",
                  "/api/plugins/aetrix.tickets/tickets", ALICE)
        self.call("C18-reinstall", "POST", "/api/admin/plugins/aetrix.tickets/reinstall",
                  ADMIN, json_body={})
        self.call("C19-disable-again", "POST",
                  "/api/admin/plugins/aetrix.tickets/disable", ADMIN, json_body={})
        # Python 现行实现按 data_scope 声明序删表（tickets 先于
        # ticket_messages）撞 FK → 500（真 bug，见 DV-45）；Go 同序
        # 同失败。只比状态码。
        self.call("C20-purge-data", "POST",
                  "/api/admin/plugins/aetrix.tickets/purge-data", ADMIN,
                  json_body={"confirm_id": "aetrix.tickets"},
                  compare="status_only")
        self.call("C21-enable-again", "POST", "/api/admin/plugins/aetrix.tickets/enable",
                  ADMIN, json_body={})

    # ---------------- Phase D：签名包 ----------------
    def build_pkg(self, priv, tamper=False, extra_files=None,
                  plugin_id="example.demo", name="演示插件"):
        from backend.plugins import packages
        files = {"plugin/__init__.py": b"# fixture plugin\n",
                 "plugin/main.py": b"X = 1\n"}
        if extra_files:
            files.update(extra_files)
        manifest = {
            "id": plugin_id, "name": name, "version": "1.0.0",
            "core_api": ">=1.0 <2.0", "runtime": "inprocess",
            "entry": "plugin", "capabilities": ["routes"],
            "permissions": [], "config_spec": [], "data_scope": [],
            "default_enabled": True,
        }
        data = packages.build_package(manifest, files, priv)
        if tamper:
            data = self._tamper(data)
        return data

    def _tamper(self, data):
        import io
        import zipfile
        zin = zipfile.ZipFile(io.BytesIO(data))
        buf = io.BytesIO()
        zout = zipfile.ZipFile(buf, "w", zipfile.ZIP_DEFLATED)
        for item in zin.namelist():
            content = zin.read(item)
            if item == "plugin/main.py":
                content = b"X = 2\n"
            zout.writestr(item, content)
        zout.close()
        return buf.getvalue()

    def phase_d(self):
        good = self.build_pkg(self.pkg_priv)
        self.call("D1-install", "POST", "/api/admin/plugins/install", ADMIN,
                  files={"file": ("demo.aetrixpkg", good, "application/octet-stream")})
        tampered = self.build_pkg(self.pkg_priv, tamper=True)
        self.call("D2-install-tampered", "POST", "/api/admin/plugins/install", ADMIN,
                  files={"file": ("demo.aetrixpkg", tampered, "application/octet-stream")})
        # 换一把钥匙打包（签名对不上官方公钥）
        from backend.signing_util import generate_keypair as gen
        wrong_priv, _ = gen()
        wrong = self.build_pkg(wrong_priv)
        self.call("D3-install-wrong-key", "POST", "/api/admin/plugins/install", ADMIN,
                  files={"file": ("demo.aetrixpkg", wrong, "application/octet-stream")})
        self.call("D4-install-nonzip", "POST", "/api/admin/plugins/install", ADMIN,
                  files={"file": ("demo.aetrixpkg", b"not a zip", "application/octet-stream")})
        self.call("D5-dispatch-pkg", "GET", "/api/plugins/example.demo/anything", ALICE)
        self.call("D6a-disable-pkg", "POST", "/api/admin/plugins/example.demo/disable",
                  ADMIN, json_body={})
        self.corrupt_installed()
        self.call("D6b-enable-tampered", "POST",
                  "/api/admin/plugins/example.demo/enable", ADMIN, json_body={},
                  compare="status_detail_prefix")
        self.call("D7-uninstall-pkg", "DELETE", "/api/admin/plugins/example.demo", ADMIN)
        self.call("D8-detail-gone", "GET", "/api/admin/plugins/example.demo", ADMIN)
        # 带真实 register 的包：Python 侧可装载执行、Go 侧无法执行
        # Python 代码（DV-43）——分歧显式钉住，不掩盖。
        live_init = (
            b"def register(ctx):\n"
            b"    def hello(request):\n"
            b"        return 200, {'hello': 'from-live-plugin'}\n"
            b"    ctx.route('GET', 'hello', hello, scope='user')\n"
        )
        live = self.build_pkg(self.pkg_priv, plugin_id="example.live",
                              name="活插件",
                              extra_files={"plugin/__init__.py": live_init})
        self.call("D9-install-live", "POST", "/api/admin/plugins/install", ADMIN,
                  files={"file": ("live.aetrixpkg", live, "application/octet-stream")},
                  compare="status_only")
        self.call("D10-dispatch-live", "GET", "/api/plugins/example.live/hello",
                  ALICE, compare="dv43_dispatch")
        self.call("D11-detail-live", "GET", "/api/admin/plugins/example.live",
                  ADMIN, compare="dv43_detail")
        self.call("D12-uninstall-live", "DELETE",
                  "/api/admin/plugins/example.live", ADMIN)

    def corrupt_installed(self):
        target = None
        for root, _dirs, fnames in os.walk(self.plugin_dir):
            if "main.py" in fnames and "example.demo" in root:
                target = os.path.join(root, "main.py")
                break
        if target is None:
            self.cases.append({"name": "D6x-corrupt", "status": 0,
                               "body": {"found": False}, "compare": "full"})
            return
        with open(target, "ab") as f:
            f.write(b"# tampered\n")
        self.cases.append({"name": "D6x-corrupt", "status": 200,
                           "body": {"found": True}, "compare": "full"})

    # ---------------- Phase E：事件与 proactive ----------------
    def phase_e(self):
        self.call("E1-state", "GET", "/__parity/state")
        self.client.post(self.stub + "/__reset")
        self.call("E2-publish-seek", "POST", "/__parity/publish",
                  json_body={"event_type": "seek.fulfilled",
                             "payload": {"request_id": 100}})
        self.call("E3-flush", "POST", "/__parity/flush-proactive", json_body={})
        self.call("E4-publish-transfer", "POST", "/__parity/publish",
                  json_body={"event_type": "transfer.terminal",
                             "payload": {"job_id": 100}})
        self.call("E5-flush2", "POST", "/__parity/flush-proactive", json_body={})
        self.call("E6-publish-bogus", "POST", "/__parity/publish",
                  json_body={"event_type": "bogus.event", "payload": {}})
        self.call("E7-metadata-unknown", "POST", "/__parity/metadata",
                  json_body={"op": "search", "source_id": "nope",
                             "title": "x", "kind": "series"})
        log = self.client.get(self.stub + "/__log").json()
        self.cases.append({"name": "E8-stub-log", "status": 200,
                           "body": log, "compare": "full"})

    # ---------------- Phase F：墓碑跨重启 ----------------
    def phase_f_pre(self):
        self.call("F0-uninstall-builtin", "DELETE",
                  "/api/admin/plugins/aetrix.tickets", ADMIN)

    def phase_f(self):
        self.call("F1-detail-after-restart", "GET",
                  "/api/admin/plugins/aetrix.tickets", ADMIN)
        self.call("F2-dispatch-after-restart", "GET",
                  "/api/plugins/aetrix.tickets/tickets", ALICE)
        self.call("F3-reinstall", "POST",
                  "/api/admin/plugins/aetrix.tickets/reinstall", ADMIN, json_body={})

    # ---------------- 快照 ----------------
    def snapshot(self):
        cur = self.conn.cursor()

        def q(sql):
            cur.execute(sql)
            cols = [d.name for d in cur.description]
            return [dict(zip(cols, row)) for row in cur.fetchall()]

        snap = {}
        snap["plugin_registry"] = q(
            "SELECT id, name, version, status, runtime, signature_status,"
            " source, config_json, error_count FROM plugin_registry ORDER BY id")
        snap["plugin_kv"] = q(
            "SELECT plugin_id, key, value FROM plugin_kv ORDER BY 1, 2")
        snap["tickets"] = q(
            "SELECT id, user_id, title, category, priority, status, admin_id"
            " FROM tickets ORDER BY id")
        snap["ticket_messages"] = q(
            "SELECT id, ticket_id, user_id, admin_id, message, is_admin"
            " FROM ticket_messages ORDER BY id")
        snap["station_messages"] = q(
            "SELECT id, from_user_id, to_user_id, title, content,"
            " message_type, related_id FROM station_messages ORDER BY id")
        snap["admin_logs"] = q(
            "SELECT id, admin_user_id, action, target_type, target_id,"
            " details, ip_address FROM admin_logs ORDER BY id")
        for row in snap["admin_logs"]:
            if isinstance(row["details"], str):
                row["details"] = json.loads(row["details"])
        snap["tg_notices"] = q(
            "SELECT id, kind, subject_id, user_id, title, detail, status,"
            " attempts FROM tg_proactive_notices ORDER BY id")
        return snap

    def run(self, phase_f=False, phase_f_pre=False):
        if phase_f_pre:
            self.phase_f_pre()
            return {"cases": self.cases, "snapshot": None}
        if phase_f:
            self.phase_f()
            return {"cases": self.cases, "snapshot": None}
        self.phase_a()
        self.phase_b()
        self.phase_c()
        self.phase_d()
        self.phase_e()
        return {"cases": self.cases, "snapshot": self.snapshot()}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True)
    ap.add_argument("--db", required=True)
    ap.add_argument("--stub", required=True)
    ap.add_argument("--plugin-dir", required=True)
    ap.add_argument("--pkg-priv", default="")
    ap.add_argument("--pkg-pub", default="")
    ap.add_argument("--out", required=True)
    ap.add_argument("--phase-f", action="store_true")
    ap.add_argument("--phase-f-pre", action="store_true")
    args = ap.parse_args()
    d = Driver(args)
    result = d.run(phase_f=args.phase_f, phase_f_pre=args.phase_f_pre)
    with open(args.out, "w") as f:
        json.dump(result, f, ensure_ascii=False, indent=1, default=str)
    print("driver done:", len(result["cases"]), "cases ->", args.out)


if __name__ == "__main__":
    main()
