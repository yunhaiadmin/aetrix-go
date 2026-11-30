"""S3 基准：同请求集打 Python harness 与 Go proto，比延迟/吞吐。

用法：bench_s3.py <py_base> <go_base>
口径：每端点先顺序热身 20 次，再顺序采样 200 次报中位/P90；
随后并发扫荡（并发 10/50/200，各 500 次）报总吞吐与非 200 数。
写端点重复调用是安全的：收藏/评分/片段创建是 upsert（终态
不变），已看每次 play_count+1（UPDATE 代价与计数值无关），
偏好/策略/转码空壳无持久写；库刷新第二次起走 Redis 去重分支
（already），表中另注。数据 = run-proto-parity-s3.sh 的夹具。
"""
import json
import statistics
import sys
import threading
import time
import urllib.error
import urllib.request

ENDPOINTS = [
    ("POST fav", "POST", "/emby/Users/2/FavoriteItems/s2-101",
     "proto-token-user", None),
    ("POST played", "POST", "/emby/Users/2/PlayedItems/s2-101",
     "proto-token-user", None),
    ("POST rating", "POST", "/emby/Users/2/Items/s2-101/Rating",
     "proto-token-user", {"IsFavorite": True}),
    ("POST dispprefs", "POST", "/emby/DisplayPreferences/users",
     "proto-token-user", {}),
    ("POST policy", "POST", "/emby/Users/2/Policy",
     "proto-token-user", None),
    ("POST marker", "POST", "/emby/Items/s2-101/IntroMarkers",
     "proto-token-super",
     {"segment_type": "intro", "start_ticks": 100, "end_ticks": 200}),
    ("DELETE encodings", "DELETE", "/emby/Videos/ActiveEncodings",
     "proto-token-super", None),
    ("POST refresh", "POST", "/emby/Library/Refresh",
     "proto-token-super", None),
]
SEQ_N = 200
SEQ_WARMUP = 20
CONC_LEVELS = (10, 50, 200)
CONC_N = 500


def one(base, method, path, token, body):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(base + path, data=data, method=method)
    if token:
        req.add_header("X-Emby-Token", token)
    if data is not None:
        req.add_header("Content-Type", "application/json")
    t0 = time.perf_counter()
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            resp.read()
            status = resp.status
    except urllib.error.HTTPError as e:
        e.read()
        status = e.code
    return time.perf_counter() - t0, status


def run_seq(base, method, path, token, body):
    for _ in range(SEQ_WARMUP):
        one(base, method, path, token, body)
    lat, bad = [], 0
    for _ in range(SEQ_N):
        dt, status = one(base, method, path, token, body)
        lat.append(dt)
        if status != 200 and status != 204:
            bad += 1
    lat.sort()
    return {"median_ms": statistics.median(lat) * 1000,
            "p90_ms": lat[int(len(lat) * 0.9)] * 1000, "bad": bad}


def run_conc(base, method, path, token, body, conc):
    lat, bad = [], 0
    lock = threading.Lock()
    barrier = threading.Barrier(conc)

    def worker(count):
        barrier.wait()
        local, lbad = [], 0
        for _ in range(count):
            dt, status = one(base, method, path, token, body)
            local.append(dt)
            if status != 200 and status != 204:
                lbad += 1
        with lock:
            lat.extend(local)
            nonlocal_bad[0] += lbad

    nonlocal_bad = [0]
    per, rem = divmod(CONC_N, conc)
    counts = [per + (1 if i < rem else 0) for i in range(conc)]
    t0 = time.perf_counter()
    threads = [threading.Thread(target=worker, args=(c,))
               for c in counts if c > 0]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    wall = time.perf_counter() - t0
    return {"rps": len(lat) / wall, "bad": nonlocal_bad[0]}


def main():
    py_base, go_base = sys.argv[1], sys.argv[2]
    print(f"{'endpoint':18} {'side':6} {'seq_med':>8} {'seq_p90':>8} "
          f"{'c10_rps':>8} {'c50_rps':>8} {'c200_rps':>8} {'bad':>4}")
    for name, method, path, token, body in ENDPOINTS:
        for side, base in (("python", py_base), ("go", go_base)):
            seq = run_seq(base, method, path, token, body)
            concs = {}
            bad_total = seq["bad"]
            for c in CONC_LEVELS:
                r = run_conc(base, method, path, token, body, c)
                concs[c] = r["rps"]
                bad_total += r["bad"]
            print(f"{name:18} {side:6} {seq['median_ms']:8.2f} "
                  f"{seq['p90_ms']:8.2f} {concs[10]:8.1f} "
                  f"{concs[50]:8.1f} {concs[200]:8.1f} {bad_total:4d}",
                  flush=True)


if __name__ == "__main__":
    main()
