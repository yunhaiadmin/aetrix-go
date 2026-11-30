"""S1 基准：同请求集打 Python harness 与 Go proto，比延迟/吞吐。

用法：bench.py <py_base> <go_base>
口径：每端点先热身 100 次，再以并发 50 跑固定 2000 次请求，
报中位/P90 延迟与总吞吐；进程 RSS 由 runner 另行采集。
"""
import statistics
import sys
import threading
import time
import urllib.request

ENDPOINTS = [
    ("GET /emby/System/Ping", "/emby/System/Ping", None),
    ("GET /emby/System/Info", "/emby/System/Info", None),
    ("GET /Users/Me (auth)", "/Users/Me", "proto-token-user"),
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
    for name, path, token in ENDPOINTS:
        p = run(py_base, path, token)
        g = run(go_base, path, token)
        print(f"{name}:")
        print(f"  python: {p['rps']:.0f} rps, median {p['median_ms']:.2f} ms, p90 {p['p90_ms']:.2f} ms")
        print(f"  go    : {g['rps']:.0f} rps, median {g['median_ms']:.2f} ms, p90 {g['p90_ms']:.2f} ms")


if __name__ == "__main__":
    main()
