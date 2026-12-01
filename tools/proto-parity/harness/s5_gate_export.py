"""S5 决策级对拍·Python 侧导出：在 cedar 环境内调用真实门禁函数，
把逐格判定（can_play / 两层门禁 / 签名消费 / get_play_user /
raise_for_transfer_gate / 签名向量）导出为 JSON，与 Go 侧
s5_gateprobe_test 的同构导出深比。

用法（环境与 s5_seed 相同，另加 AETRIX_LICENSE_ENFORCE 等轮次 env）：
  s5_gate_export.py <out.json>
"""
import json
import os
import sys
import time

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from fastapi import HTTPException
from starlette.requests import Request

from backend.database import SessionLocal
from backend import models as webmodels
from backend.emby_server import models as em
from backend import subscriptions
from backend.emby_server import playback_gate, play_sign
from backend.emby_server.auth import get_play_user

USERS = [101, 102, 103, 104, 105, 106, 107, 108, 109, 110, 111, 112,
         113, 114, 2]
ITEM_GUID = "s5-501"
FIXED_EXP = 1893456000


def make_request(query=None, path_params=None, headers=None):
    qs = ""
    if query:
        qs = "&".join(f"{k}={v}" for k, v in query.items())
    scope = {
        "type": "http", "method": "GET", "path": "/emby/Items/x/PlaybackInfo",
        "query_string": qs.encode(),
        "headers": [(k.lower().encode(), v.encode())
                    for k, v in (headers or {}).items()],
        "path_params": path_params or {},
    }
    return Request(scope)


def outcome(fn):
    try:
        r = fn()
        return {"ok": True, "value": r}
    except HTTPException as e:
        return {"ok": False, "status": e.status_code, "detail": e.detail}
    except Exception as e:  # noqa: BLE001
        return {"ok": False, "error": f"{type(e).__name__}: {e}"}


def main():
    db = SessionLocal()
    out = {"users": {}, "transfer_raise": {}, "vectors": {},
           "play_user": {}}
    try:
        item = db.query(em.MediaItem).filter(em.MediaItem.id == 501).first()
        now = int(time.time())
        exp_valid = now + 4500
        signs = {}
        for uid in (101, 102, 99999):
            signs[f"valid-{uid}"] = play_sign.make_play_sign(
                uid, ITEM_GUID, exp_valid)
        exp_expired = now - 100
        sign_expired = play_sign.make_play_sign(102, ITEM_GUID, exp_expired)

        def sign_query(uid, exp, sign):
            return {"uid": str(uid), "exp": str(exp), "sign": sign}

        sign_states = {
            "none": None,
            "valid-self": "SELF",
            "valid-102": sign_query(102, exp_valid, signs["valid-102"]),
            "forged": sign_query(102, exp_valid, "0" * 32),
            "expired": sign_query(102, exp_expired, sign_expired),
            "baduid": {"uid": "abc", "exp": str(exp_valid),
                       "sign": signs["valid-102"]},
        }
        for uid in USERS:
            user = db.query(webmodels.WebUser).filter(webmodels.WebUser.id == uid).first()
            cell = {}
            cell["can_play"] = outcome(
                lambda u=user: bool(subscriptions.can_play(db, u)))
            cell["ensure1"] = outcome(
                lambda u=user: subscriptions.ensure_playback_allowed(
                    db, u) or "ok")
            cell["gate2_none"] = outcome(
                lambda u=user: playback_gate.
                ensure_binding_playback_allowed_for_item(
                    db, u, item, None) or "ok")
            for state, q in sign_states.items():
                if q == "SELF":
                    s = play_sign.make_play_sign(uid, ITEM_GUID, exp_valid)
                    q = sign_query(uid, exp_valid, s)
                req = (make_request(q, {"item_id": ITEM_GUID})
                       if q else None)
                cell[f"gate2_{state}"] = outcome(
                    lambda u=user, r=req: playback_gate.
                    ensure_binding_playback_allowed_for_item(
                        db, u, item, r) or "ok")
            out["users"][str(uid)] = cell

        for verdict in ("proceed", "preparing", "failed", "error",
                        "serve_115_copy"):
            for dtag, detail in (("nodetail", None), ("detail", "自定义说明")):
                gr = {"verdict": verdict}
                if detail:
                    gr["detail"] = detail
                out["transfer_raise"][f"{verdict}-{dtag}"] = outcome(
                    lambda g=gr: playback_gate.raise_for_transfer_gate(g)
                    or "ok")

        fixed_sign = play_sign.make_play_sign(102, ITEM_GUID, FIXED_EXP)
        out["vectors"] = {
            "fixed_sign": fixed_sign,
            "verify_fixed": play_sign.verify_play_sign(
                102, ITEM_GUID, FIXED_EXP, fixed_sign),
            "verify_wrong_item": play_sign.verify_play_sign(
                102, "s5-502", FIXED_EXP, fixed_sign),
            "verify_forged": play_sign.verify_play_sign(
                102, ITEM_GUID, FIXED_EXP, "f" * 32),
            "verify_expired": play_sign.verify_play_sign(
                102, ITEM_GUID, exp_expired, sign_expired),
        }

        def pu(req):
            u = get_play_user(req, db, None)
            return u.id

        out["play_user"] = {
            "token-102": outcome(lambda: pu(make_request(
                None, {"item_id": ITEM_GUID},
                {"X-Emby-Token": "proto-token-s5-102"}))),
            "token-none": outcome(lambda: pu(make_request(
                None, {"item_id": ITEM_GUID}))),
            "sign-valid-notoken": outcome(lambda: pu(make_request(
                sign_query(102, exp_valid, signs["valid-102"]),
                {"item_id": ITEM_GUID}))),
            "sign-forged": outcome(lambda: pu(make_request(
                sign_query(102, exp_valid, "0" * 32),
                {"item_id": ITEM_GUID}))),
            "sign-expired": outcome(lambda: pu(make_request(
                sign_query(102, exp_expired, sign_expired),
                {"item_id": ITEM_GUID}))),
            "sign-uid-missing": outcome(lambda: pu(make_request(
                sign_query(99999, exp_valid, signs["valid-99999"]),
                {"item_id": ITEM_GUID}))),
            "sign-hotlink-off-token": outcome(lambda: pu(make_request(
                None, {"item_id": ITEM_GUID},
                {"X-Emby-Token": "proto-token-s5-102"}))),
        }
    finally:
        db.close()
    with open(sys.argv[1], "w", encoding="utf-8") as f:
        json.dump(out, f, ensure_ascii=False, indent=1, sort_keys=True)
    print("gate export ok ->", sys.argv[1])


if __name__ == "__main__":
    main()
