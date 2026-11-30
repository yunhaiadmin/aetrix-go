"""S4 基准：同请求集打 Python harness 与 Go proto，比延迟/吞吐/写次数。

用法：bench_s4.py <py_base> <go_base>
口径（沿 S3 bench）：每端点先顺序热身 20 次，再顺序采样 200 次
报中位/P90；随后并发扫荡（并发 10/50/200，各 500 次）报总吞吐
与非 200 数。写端点重复调用是安全的：
  - playing-new / stopped-new：每调用一个新会话键（新行 + feed 行）；
  - progress-seek：同一会话、位置单调递增（每步 >= seek 阈值，
    恒材质写；条目 s2-102 无时长，finished 恒 false）；
  - progress-throttle：同一会话、同一位置（节流跳过，不写库）；
  - delete：同一已结束会话反复停播（ended_at/last_update_at 重置）；
  - list/capabilities：只读/空壳。
数据 = run-proto-parity-s4.sh 的夹具；每侧跑前由 setup() 重置
（s4_seed.py，守卫全关）。

末尾另有写次数 burst（§8 强化验收）：同 session 200 并发
Progress（单调位置），量 pg_stat_user_tables 的 n_tup_upd 增量
（Go 有界合并应显著低于 Python）+ 终态 max_position（须等于
最大发送位置，两侧一致）。
"""
import json
import os
import statistics
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request

import psycopg2

REPO = os.environ.get("REPO", "/data/home/worktrees/step5-s4")
SEED = os.path.join(REPO, "tools/proto-parity/harness/s4_seed.py")
PY = "/data/home/smoke-venv/bin/python"
CEDAR_REF = os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo")
USER = "proto-token-user"

SEQ_N = 200
SEQ_WARMUP = 20
CONC_LEVELS = (10, 50, 200)
CONC_N = 500

SEEK = 400000000  # > PROGRESS_SEEK_TICKS(300000000)，每步恒材质写


def reset():
    subprocess.run([PY, SEED], check=True, capture_output=True,
                   cwd=CEDAR_REF,
                   env={**os.environ, "S4_ENTITLEMENT": "0"})


def one(base, method, path, token, body, headers=None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(base + path, data=data, method=method)
    if token:
        req.add_header("X-Emby-Token", token)
    if data is not None:
        req.add_header("Content-Type", "application/json")
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    t0 = time.perf_counter()
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            resp.read()
            status = resp.status
    except urllib.error.HTTPError as e:
        e.read()
        status = e.code
    return time.perf_counter() - t0, status


def run_seq(base, call, base_idx=0):
    # 热身与采样用不同下标：playing-new / stopped-new 每调用须是
    # 新键，否则采样会撞上热身建好的行、走节流分支。
    for i in range(SEQ_WARMUP):
        call(base, base_idx + i)
    lat, bad = [], 0
    for i in range(SEQ_N):
        dt, status = call(base, base_idx + SEQ_WARMUP + i)
        lat.append(dt)
        if status != 200 and status != 204:
            bad += 1
    lat.sort()
    return {"median_ms": statistics.median(lat) * 1000,
            "p90_ms": lat[int(len(lat) * 0.9)] * 1000, "bad": bad}


def run_conc(base, call, conc, base_idx=0):
    lat, bad = [], 0
    lock = threading.Lock()
    barrier = threading.Barrier(conc)
    nonlocal_bad = [0]

    def worker(start, count):
        barrier.wait()
        local, lbad = [], 0
        for j in range(count):
            dt, status = call(base, base_idx + start + j)
            local.append(dt)
            if status != 200 and status != 204:
                lbad += 1
        with lock:
            lat.extend(local)
            nonlocal_bad[0] += lbad

    per, rem = divmod(CONC_N, conc)
    counts = [per + (1 if i < rem else 0) for i in range(conc)]
    t0 = time.perf_counter()
    threads = [threading.Thread(target=worker, args=(sum(counts[:i]), c))
               for i, c in enumerate(counts) if c > 0]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    wall = time.perf_counter() - t0
    return {"rps": len(lat) / wall, "bad": nonlocal_bad[0]}


# ---- 端点定义：call(base, i) -> (dt, status) ----

def ep_playing_new(base, i):
    return one(base, "POST", "/emby/Sessions/Playing", USER,
               {"ItemId": "s2-101", "PositionTicks": 0,
                "PlaySessionId": f"bench-play-{i}"})


def ep_progress_seek(base, i):
    return one(base, "POST", "/emby/Sessions/Playing/Progress", USER,
               {"ItemId": "s2-102", "PositionTicks": (i + 1) * SEEK,
                "PlaySessionId": "bench-seek"})


def ep_progress_throttle(base, i):
    return one(base, "POST", "/emby/Sessions/Playing/Progress", USER,
               {"ItemId": "s2-101", "PositionTicks": 100,
                "PlaySessionId": "bench-thr"})


def ep_list(base, i):
    return one(base, "GET", "/emby/Sessions", USER, None)


def ep_capabilities(base, i):
    return one(base, "POST", "/emby/Sessions/Capabilities", USER, {})


def ep_stopped_new(base, i):
    return one(base, "POST", "/emby/Sessions/Playing/Stopped", USER,
               {"ItemId": "s2-101", "PositionTicks": 0,
                "PlaySessionId": f"bench-stop-{i}"})


def ep_delete(base, i):
    return one(base, "DELETE", "/emby/Sessions/bench-del", USER, None)


def setup_side(base):
    """每侧跑前重置 + 预建基准会话（不计时）。"""
    reset()
    one(base, "POST", "/emby/Sessions/Playing", USER,
        {"ItemId": "s2-102", "PositionTicks": 0,
         "PlaySessionId": "bench-seek"})
    one(base, "POST", "/emby/Sessions/Playing", USER,
        {"ItemId": "s2-101", "PositionTicks": 0,
         "PlaySessionId": "bench-thr"})
    one(base, "POST", "/emby/Sessions/Playing/Progress", USER,
        {"ItemId": "s2-101", "PositionTicks": 100,
         "PlaySessionId": "bench-thr"})
    for k in ("bench-list-1", "bench-list-2", "bench-list-3"):
        one(base, "POST", "/emby/Sessions/Playing", USER,
            {"ItemId": "s2-101", "PositionTicks": 0, "PlaySessionId": k})
    one(base, "POST", "/emby/Sessions/Playing", USER,
        {"ItemId": "s2-101", "PositionTicks": 0,
         "PlaySessionId": "bench-del"})


ENDPOINTS = [
    ("POST playing-new", ep_playing_new),
    ("POST progress-seek", ep_progress_seek),
    ("POST progress-throttle", ep_progress_throttle),
    ("GET sessions", ep_list),
    ("POST capabilities", ep_capabilities),
    ("POST stopped-new", ep_stopped_new),
    ("DELETE session", ep_delete),
]


def tup_upd():
    with psycopg2.connect(os.environ["DATABASE_URL"]) as conn:
        cur = conn.cursor()
        cur.execute(
            "SELECT relname, n_tup_upd FROM pg_stat_user_tables"
            " WHERE relname IN ('emby_playback_sessions',"
            " 'emby_user_media_data')")
        return dict(cur.fetchall())


def burst_side(base):
    """200 并发同 session 单调 Progress：写次数 + 终态。"""
    reset()
    one(base, "POST", "/emby/Sessions/Playing", USER,
        {"ItemId": "s2-102", "PositionTicks": 0,
         "PlaySessionId": "bench-burst"})
    before = tup_upd()
    n = 200
    statuses = []
    lock = threading.Lock()
    barrier = threading.Barrier(n)

    def worker(i):
        barrier.wait()
        _, status = one(base, "POST", "/emby/Sessions/Playing/Progress",
                        USER,
                        {"ItemId": "s2-102",
                         "PositionTicks": (i + 1) * SEEK,
                         "PlaySessionId": "bench-burst"})
        with lock:
            statuses.append(status)

    threads = [threading.Thread(target=worker, args=(i,)) for i in range(n)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    # pg_stat_user_tables 由统计收集器异步刷新：Go 的 burst 几十毫秒
    # 跑完，立即读会低估增量；等 1.5 秒再读 after。
    time.sleep(1.5)
    after = tup_upd()
    with psycopg2.connect(os.environ["DATABASE_URL"]) as conn:
        cur = conn.cursor()
        cur.execute("SELECT position_ticks FROM emby_playback_sessions"
                    " WHERE session_key='bench-burst'")
        sess_pos = cur.fetchone()[0]
        cur.execute("SELECT playback_position_ticks, max_position_ticks"
                    " FROM emby_user_media_data WHERE user_id=2 AND item_id=102")
        umd = cur.fetchone()
    from collections import Counter
    print(f"burst {base}: statuses={dict(Counter(statuses))} "
          f"session_upd=+{after['emby_playback_sessions'] - before['emby_playback_sessions']} "
          f"umd_upd=+{after['emby_user_media_data'] - before['emby_user_media_data']} "
          f"session_pos={sess_pos} umd_pos={umd[0]} umd_max={umd[1]} "
          f"(expect umd_max={n * SEEK})")


def main():
    py_base, go_base = sys.argv[1], sys.argv[2]
    print(f"{'endpoint':22} {'side':6} {'seq_med':>8} {'seq_p90':>8} "
          f"{'c10_rps':>8} {'c50_rps':>8} {'c200_rps':>8} {'bad':>4}")
    for name, call in ENDPOINTS:
        for side, base in (("python", py_base), ("go", go_base)):
            setup_side(base)
            seq = run_seq(base, call)
            concs = {}
            bad_total = seq["bad"]
            for c in CONC_LEVELS:
                r = run_conc(base, call, c, base_idx=10000)
                concs[c] = r["rps"]
                bad_total += r["bad"]
            print(f"{name:22} {side:6} {seq['median_ms']:8.2f} "
                  f"{seq['p90_ms']:8.2f} {concs[10]:8.1f} "
                  f"{concs[50]:8.1f} {concs[200]:8.1f} {bad_total:4d}",
                  flush=True)
    print("--- write-count burst: 200 concurrent monotonic Progress ---")
    burst_side(py_base)
    burst_side(go_base)


if __name__ == "__main__":
    main()
