"""S1 基准：插件分发延迟 Python vs Go。

同一用例（GET /api/plugins/aetrix.tickets/tickets，用户 alice）
预热 20 次后打 300 次，报 mean/median/p95 与吞吐。两侧同机同库
结构、串行单连接测量（Connection: close 避免连接池差异）。

用法：python bench.py http://127.0.0.1:18091 http://127.0.0.1:18092
"""
import json
import statistics
import sys
import time

import httpx

sys.path.insert(0, ".")
from driver import mint_token  # noqa: E402

ALICE = {"Authorization": "Bearer " + mint_token(2)}
PATH = "/api/plugins/aetrix.tickets/tickets"


def bench(base):
    client = httpx.Client(timeout=30, headers={"Connection": "close"})
    for _ in range(20):
        client.get(base + PATH, headers=ALICE)
    samples = []
    for _ in range(300):
        t0 = time.perf_counter()
        r = client.get(base + PATH, headers=ALICE)
        samples.append((time.perf_counter() - t0) * 1000)
        assert r.status_code == 200, r.status_code
    samples.sort()
    return {
        "n": len(samples),
        "mean_ms": round(statistics.mean(samples), 3),
        "median_ms": round(samples[len(samples) // 2], 3),
        "p95_ms": round(samples[int(len(samples) * 0.95)], 3),
        "min_ms": round(samples[0], 3),
        "max_ms": round(samples[-1], 3),
        "rps": round(1000 / statistics.mean(samples), 1),
    }


if __name__ == "__main__":
    out = {}
    for label, base in (("python", sys.argv[1]), ("go", sys.argv[2])):
        out[label] = bench(base)
    print(json.dumps(out, indent=1))
