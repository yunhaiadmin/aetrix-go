"""S2 基准：同请求集打 Python harness 与 Go proto，比延迟/吞吐。

用法：bench_s2.py <py_base> <go_base>
口径与 S1 的 bench.py 一致：每端点先热身 100 次，再以并发 50
跑固定 2000 次请求，报中位/P90 延迟与总吞吐；进程 RSS 由
runner 另行采集。数据 = run-proto-parity-s2.sh 阶段 A 的夹具
（facets 就绪、3000 填充行在库）。
"""
import statistics
import sys
import threading
import time
import urllib.request

ENDPOINTS = [
    ("GET /Items/{id}/Similar", "/Items/s2-101/Similar", "proto-token-user"),
    ("GET /Genres", "/Genres", "proto-token-user"),
    ("GET /Persons", "/Persons", "proto-token-user"),
    ("GET /Users/{id}/Suggestions", "/Users/2/Suggestions", "proto-token-user"),
    ("GET /MediaSegments/{id}", "/MediaSegments/s2-101", "proto-token-user"),
    ("GET /UserViews", "/UserViews", "proto-token-user"),
]
N = 2000
CONC = 50


def one(base, path, token):
    req = urllib.request.Request(base + path)
    if token:
        req.add_header("X-Emby-Token", token)
    t0 = time.perf_counter()
    with urllib.request.urlopen(req) as resp:
        resp.read()
    return time.perf_counter() - t0


def run(base, path, token):
    for _ in range(100):
        one(base, path, token)
    lat = []
    lock = threading.Lock()
    barrier = threading.Barrier(CONC)

    def worker(count):
        barrier.wait()
        local = [one(base, path, token) for _ in range(count)]
        with lock:
            lat.extend(local)

    per = N // CONC
    t0 = time.perf_counter()
    threads = [threading.Thread(target=worker, args=(per,)) for _ in range(CONC)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    wall = time.perf_counter() - t0
    lat.sort()
    return {
        "rps": len(lat) / wall,
        "median_ms": statistics.median(lat) * 1000,
        "p90_ms": lat[int(len(lat) * 0.9)] * 1000,
    }


def main():
    py_base, go_base = sys.argv[1], sys.argv[2]
    print(f"{'endpoint':34} {'side':6} {'rps':>9} {'median':>8} {'p90':>8}")
    for name, path, token in ENDPOINTS:
        for side, base in (("python", py_base), ("go", go_base)):
            r = run(base, path, token)
            print(f"{name:34} {side:6} {r['rps']:9.1f} "
                  f"{r['median_ms']:7.2f}m {r['p90_ms']:7.2f}m")


if __name__ == "__main__":
    main()
