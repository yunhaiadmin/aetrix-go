"""S4 并发写对照：10 并发同键 Playing（撞键合并）与 10 并发同体
Progress（同位置/同暂停），记各侧状态码分布与终态。

用法：concurrency_s4.py <base> [concurrency]
  跑之前先由调用方重置夹具（s4_seed.py）；终态直接读库。
  预期（两侧一致）：
  - 同键 Playing：会话行恰 1 行（确定性键 savepoint 合并），全 200；
  - 同体 Progress：会话 position_ticks=100、UMD pos=100，全 200，
    play_count 不多不少（finished 恒 false，item s2-101 需 pos>=9000
    才 finished，本用例 pos=100 不触发）。
"""
import json
import os
import subprocess
import sys
import threading
import urllib.error
import urllib.request
from collections import Counter

import psycopg2

REPO = os.environ.get("REPO", "/data/home/worktrees/step5-s4")
SEED = os.path.join(REPO, "tools/proto-parity/harness/s4_seed.py")
PY = "/data/home/smoke-venv/bin/python"
CEDAR_REF = os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo")
USER = "proto-token-user"


def reset():
    subprocess.run([PY, SEED], check=True, capture_output=True,
                   cwd=CEDAR_REF,
                   env={**os.environ, "S4_ENTITLEMENT": "0"})


def one(base, method, path, body):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(base + path, data=data, method=method)
    req.add_header("X-Emby-Token", USER)
    if data is not None:
        req.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            resp.read()
            return resp.status
    except urllib.error.HTTPError as e:
        e.read()
        return e.code


def burst(base, n, method, path, body):
    statuses = []
    lock = threading.Lock()
    barrier = threading.Barrier(n)

    def worker():
        barrier.wait()
        s = one(base, method, path, body)
        with lock:
            statuses.append(s)

    threads = [threading.Thread(target=worker) for _ in range(n)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    return statuses


def query(sql):
    with psycopg2.connect(os.environ["DATABASE_URL"]) as conn:
        cur = conn.cursor()
        cur.execute(sql)
        return cur.fetchall()


def main():
    base = sys.argv[1]
    n = int(sys.argv[2]) if len(sys.argv) > 2 else 10
    # 场景 1：10 并发同键 Playing。
    reset()
    st = burst(base, n, "POST", "/emby/Sessions/Playing",
               {"ItemId": "s2-101", "PositionTicks": 0,
                "PlaySessionId": "conc-play"})
    rows = query("SELECT count(*) FROM emby_playback_sessions"
                 " WHERE session_key='conc-play'")
    print(f"{base}: same-key Playing n={n} statuses={dict(Counter(st))} "
          f"session_rows={rows[0][0]} (expect 1)")
    # 场景 2：10 并发同体 Progress（先建会话）。
    reset()
    one(base, "POST", "/emby/Sessions/Playing",
        {"ItemId": "s2-101", "PositionTicks": 0,
         "PlaySessionId": "conc-prog"})
    st = burst(base, n, "POST", "/emby/Sessions/Playing/Progress",
               {"ItemId": "s2-101", "PositionTicks": 100,
                "PlaySessionId": "conc-prog"})
    sess = query("SELECT position_ticks, is_paused FROM emby_playback_sessions"
                 " WHERE session_key='conc-prog'")
    umd = query("SELECT playback_position_ticks, play_count"
                " FROM emby_user_media_data WHERE user_id=2 AND item_id=101")
    print(f"{base}: same-body Progress n={n} statuses={dict(Counter(st))} "
          f"session={sess} umd={umd} (expect pos=100)")


if __name__ == "__main__":
    main()
