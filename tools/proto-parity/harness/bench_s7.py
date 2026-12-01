"""S7 基准：流面 TTFB 对比（规格 §7/§8）。

同夹具同请求打 Python harness 与 Go cmd/proto，量首字节时间
（TTFB：发出请求到读到第一个字节）与整段耗时。每端点先顺序
热身 20 次，再顺序采样 200 次，报中位/P90。

端点集：
  - local-range：本地 serve_file 区间读（bytes=0-1023）；
  - relay-range：挂载中继区间读（bytes=0-1023，经假 rcd）——
    §8 强化点：Python 链是编排→内网转发→中继两跳，Go 是编排
    与中继同进程直调；
  - relay-start：挂载中继起播读（bytes=0-，读前 64KiB 即停）。

用法：bench_s7.py <py_base> <go_base>
"""
import http.client
import os
import statistics
import sys
import time
import urllib.parse

TOKEN = "s7-token-alice"


def one(base, path, range_header, read_bytes):
    parts = urllib.parse.urlsplit(base)
    conn = http.client.HTTPConnection(parts.hostname, parts.port,
                                      timeout=30)
    headers = {"X-Emby-Token": TOKEN}
    if range_header:
        headers["Range"] = range_header
    t0 = time.perf_counter()
    conn.request("GET", path, headers=headers)
    resp = conn.getresponse()
    first = resp.read(1)
    ttfb = time.perf_counter() - t0
    got = len(first)
    while read_bytes is None or got < read_bytes:
        chunk = resp.read(65536)
        if not chunk:
            break
        got += len(chunk)
        if read_bytes is not None and got >= read_bytes:
            break
    total = time.perf_counter() - t0
    status = resp.status
    conn.close()
    return status, ttfb, total


CASES = [
    ("local-range", "/emby/Videos/s7-701/stream", "bytes=0-1023", None),
    ("relay-range", "/emby/Videos/s7-702/stream", "bytes=0-1023", None),
    ("relay-start", "/emby/Videos/s7-702/stream", "bytes=0-", 65536),
    ("relay-full", "/emby/Videos/s7-702/stream", "bytes=0-", None),
]

WARMUP = 20
SAMPLES = 200


def run(base):
    out = {}
    for name, path, rng, read_bytes in CASES:
        for _ in range(WARMUP):
            one(base, path, rng, read_bytes)
        ttfbs, totals = [], []
        for _ in range(SAMPLES):
            status, ttfb, total = one(base, path, rng, read_bytes)
            assert status in (200, 206), (name, status)
            ttfbs.append(ttfb * 1000)
            totals.append(total * 1000)
        out[name] = (statistics.median(ttfbs),
                     sorted(ttfbs)[int(len(ttfbs) * 0.9)],
                     statistics.median(totals))
    return out


def main():
    py_base, go_base = sys.argv[1], sys.argv[2]
    print(f"{'case':<14} {'side':<5} {'ttfb_med':>9} {'ttfb_p90':>9}"
          f" {'total_med':>10}")
    results = {}
    for side, base in (("py", py_base), ("go", go_base)):
        results[side] = run(base)
        for name, (med, p90, tot) in results[side].items():
            print(f"{name:<14} {side:<5} {med:>8.2f}ms {p90:>8.2f}ms"
                  f" {tot:>9.2f}ms")
    for name, _, _, _ in CASES:
        pm, gm = results["py"][name][0], results["go"][name][0]
        ratio = pm / gm if gm else float("inf")
        print(f"TTFB {name}: py {pm:.2f}ms -> go {gm:.2f}ms"
              f" ({ratio:.1f}x faster)" if gm < pm else
              f"TTFB {name}: py {pm:.2f}ms -> go {gm:.2f}ms"
              f" ({pm / gm:.2f}x)")


if __name__ == "__main__":
    main()
