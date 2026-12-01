"""S5 基准：同夹具同请求打 Python harness 与 Go proto 的
PlaybackInfo，比延迟/吞吐。用法：bench_s5.py <py_base> <go_base>。

口径（沿 S4 bench）：每端点先顺序热身 20 次，再顺序采样 200 次
报中位/P90；随后并发扫荡（并发 10/50/200，各 500 次）报总吞吐
与非 200 数。每侧跑前 reset()（s5_seed 复位 + FLUSHDB 清 PI 缓存，
两侧同起点；稳态缓存命中在热身后建立，两侧同口径）。

端点集：
  - pi-local-501：本地片全编排（门禁+组装+签发）；
  - pi-mount-502：挂载片（五信号+交付计划腿）；
  - pi-gate-reject：无订阅用户打 501（第一层门禁拒绝路径，
    近似纯门禁判定成本）；
  - pi-series-504：剧级落集路径。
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

REPO = os.environ.get("REPO", "/data/home/worktrees/step5-s5")
SEED = os.path.join(REPO, "tools/proto-parity/harness/s5_seed.py")
PY = "/data/home/smoke-venv/bin/python"
CEDAR_REF = os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo")

SEQ_N = 200
SEQ_WARMUP = 20
CONC_LEVELS = (10, 50, 200)
CONC_N = 500

T102 = "proto-token-s5-102"
T101 = "proto-token-s5-101"

CASES = [
    ("pi-local-501", lambda base, i: one(
        base, "POST", "/emby/Items/s5-501/PlaybackInfo", T102, {})),
    ("pi-mount-502", lambda base, i: one(
        base, "POST", "/emby/Items/s5-502/PlaybackInfo", T102, {})),
    ("pi-gate-reject", lambda base, i: one(
        base, "POST", "/emby/Items/s5-501/PlaybackInfo", T101, {})),
    ("pi-series-504", lambda base, i: one(
        base, "POST", "/emby/Items/s5-504/PlaybackInfo?IsPlayback=true",
        T102, {})),
]


def reset():
    subprocess.run([PY, SEED], check=True, capture_output=True,
                   cwd=CEDAR_REF, env={**os.environ})
    import redis
    redis.Redis.from_url(os.environ["REDIS_URL"]).flushdb()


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


def run_seq(base, call):
    for i in range(SEQ_WARMUP):
        call(base, i)
    lat, bad = [], 0
    for i in range(SEQ_N):
        dt, status = call(base, SEQ_WARMUP + i)
        lat.append(dt)
        if status not in (200, 403):
            bad += 1
    lat.sort()
    med = statistics.median(lat) * 1000
    p90 = lat[int(len(lat) * 0.9)] * 1000
    return med, p90, bad


def run_conc(base, call, conc):
    results = []
    lock = threading.Lock()

    def worker(n):
        local = []
        for i in range(n):
            dt, status = call(base, i)
            local.append(status)
        with lock:
            results.extend(local)

    per = CONC_N // conc
    threads = [threading.Thread(target=worker, args=(per,))
               for _ in range(conc)]
    t0 = time.perf_counter()
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    elapsed = time.perf_counter() - t0
    total = per * conc
    bad = sum(1 for s in results if s not in (200, 403))
    return total / elapsed, bad


def main():
    py_base, go_base = sys.argv[1], sys.argv[2]
    for name, call in CASES:
        row = [name]
        for label, base in (("py", py_base), ("go", go_base)):
            reset()
            med, p90, bad = run_seq(base, call)
            row.append(f"{label} med {med:.2f}ms p90 {p90:.2f}ms bad {bad}")
            concs = []
            for conc in CONC_LEVELS:
                thr, badc = run_conc(base, call, conc)
                concs.append(f"c{conc} {thr:.0f}/s bad {badc}")
            row.append(" | ".join(concs))
        print(" ;; ".join(row), flush=True)


if __name__ == "__main__":
    main()
