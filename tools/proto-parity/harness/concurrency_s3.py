"""S3 并发写对照（DV-13 证据）：10 并发对同一 UMD 行打
mark_played（POST PlayedItems），记各侧状态码分布与终态
play_count 增量。

用法：concurrency_s3.py <base> [concurrency]
  跑之前先由调用方重置夹具（s3_seed.py）；终态直接读库。
  预期：Go 全 200 且 play_count 恰 +N（单条 INSERT ... ON
  CONFLICT 原子 +1）；Python 的 ORM 先查后写在并发下可能丢
  更新或报唯一冲突 500——如实记录，不作优劣断言之外的加工。
"""
import os
import subprocess
import sys
import threading
import urllib.error
import urllib.request

import psycopg2

REPO = os.environ.get("REPO", "/data/home/worktrees/step5-s3")
SEED = os.path.join(REPO, "tools/proto-parity/harness/s3_seed.py")
PY = "/data/home/smoke-venv/bin/python"
CEDAR_REF = os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo")


def reset():
    subprocess.run([PY, SEED], check=True, capture_output=True, cwd=CEDAR_REF)


def play_count():
    with psycopg2.connect(os.environ["DATABASE_URL"]) as conn:
        cur = conn.cursor()
        cur.execute("SELECT play_count FROM emby_user_media_data"
                    " WHERE user_id=2 AND item_id=101")
        row = cur.fetchone()
        return None if row is None else row[0]


def one(base):
    req = urllib.request.Request(
        base + "/emby/Users/2/PlayedItems/s2-101", method="POST")
    req.add_header("X-Emby-Token", "proto-token-user")
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            resp.read()
            return resp.status
    except urllib.error.HTTPError as e:
        e.read()
        return e.code


def main():
    base = sys.argv[1]
    n = int(sys.argv[2]) if len(sys.argv) > 2 else 10
    reset()
    before = play_count()
    statuses = []
    lock = threading.Lock()
    barrier = threading.Barrier(n)

    def worker():
        barrier.wait()
        s = one(base)
        with lock:
            statuses.append(s)

    threads = [threading.Thread(target=worker) for _ in range(n)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    after = play_count()
    from collections import Counter
    b = 0 if before is None else before
    a = 0 if after is None else after
    print(f"{base}: n={n} statuses={dict(Counter(statuses))} "
          f"play_count {before} -> {after} (delta=+{a - b})")


if __name__ == "__main__":
    main()
