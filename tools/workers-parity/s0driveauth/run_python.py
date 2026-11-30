#!/usr/bin/env python3
"""Python 侧驱动：脚本化时钟/随机下直调 cedar-stack drive_auth 的
公开函数跑固定场景，事件日志写 JSON lines。

环境: CEDAR_REF、SA_DIR（gen_sa.py 产物）、TOKEN_URL（假端点）、
MINT_LOG（端点铸币日志）、OUT（事件日志输出路径）。
脚本化口径（两侧同值，消除随机源差异）:
- random.uniform(a, b) = 中点；random.randint(1, n) = 1（轮换步长 1）
- monotonic 时钟从 1000.0 起，场景中途 +4000s
- time.sleep 置空（premint 错峰不影响计数口径）
"""
import json
import os
import random
import sys
import time

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

CLOCK = {"now": 1000.0}
time.monotonic = lambda: CLOCK["now"]  # noqa: E731
time.time = lambda: 1_700_000_000.0 + CLOCK["now"]  # noqa: E731
time.sleep = lambda _s: None  # noqa: E731
random.uniform = lambda a, b: a + 0.5 * (b - a)  # noqa: E731
random.randint = lambda a, b: a  # noqa: E731

os.environ["RCLONE_SA_DIR"] = os.environ["SA_DIR"]

from backend.emby_server import drive_auth, drive_changes  # noqa: E402

drive_changes.TOKEN_URL = os.environ["TOKEN_URL"]

MINT_LOG = os.environ["MINT_LOG"]
OUT = os.environ["OUT"]
DRIVE_URL = "https://www.googleapis.com/drive/v3/files?pageSize=1"


def mint_count() -> int:
    try:
        with open(MINT_LOG, encoding="utf-8") as f:
            return len(f.read().splitlines())
    except FileNotFoundError:
        return 0


def sa_of(token: str) -> str:
    # 假端点 token 形态 tok-<seq>-<iss>
    return token.split("-", 2)[2] if token else ""


def main() -> None:
    events = []

    def log(step, **kw):
        events.append({"step": step, **kw})

    before = mint_count()
    tok_a = drive_auth.get_drive_bearer_token("fileA")
    log("bearer_fileA_1", sa=sa_of(tok_a), minted=mint_count() - before)

    before = mint_count()
    tok_a2 = drive_auth.get_drive_bearer_token("fileA")
    log("bearer_fileA_2", sa=sa_of(tok_a2), minted=mint_count() - before,
        same_token=tok_a2 == tok_a)

    before = mint_count()
    tok_b = drive_auth.get_drive_bearer_token("fileB")
    log("bearer_fileB", sa=sa_of(tok_b), minted=mint_count() - before)

    email_a = sa_of(tok_a)
    registered = drive_auth.note_sa_cooldown(email_a, status=403,
                                             detail="downloadQuotaExceeded")
    log("cooldown", registered=bool(registered))

    before = mint_count()
    tok_c = drive_auth.get_drive_bearer_token("fileC")
    log("bearer_fileC", sa=sa_of(tok_c), minted=mint_count() - before,
        avoids_cooled=sa_of(tok_c) != email_a)

    invalidated = drive_auth.note_drive_unauthorized(DRIVE_URL, f"Bearer {tok_a}")
    log("unauthorized", invalidated=bool(invalidated))

    before = mint_count()
    tok_a3 = drive_auth.get_drive_bearer_token("fileA")
    log("bearer_fileA_3", sa=sa_of(tok_a3), minted=mint_count() - before)

    CLOCK["now"] += 4000.0
    before = mint_count()
    tok_a4 = drive_auth.get_drive_bearer_token("fileA")
    log("bearer_fileA_4", sa=sa_of(tok_a4), minted=mint_count() - before)

    before = mint_count()
    result = drive_auth.premint_tokens(max_workers=2, stagger_seconds=0.0)
    log("premint", total=result.get("total"), ok=result.get("ok"),
        failed=result.get("failed"), minted=mint_count() - before)

    with open(OUT, "w", encoding="utf-8") as f:
        for e in events:
            f.write(json.dumps(e, ensure_ascii=False, sort_keys=True) + "\n")
    print(f"python driveauth: {len(events)} events -> {OUT}")


if __name__ == "__main__":
    main()
