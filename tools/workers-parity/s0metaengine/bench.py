#!/usr/bin/env python3
"""基准：Python 侧 engine._merge 1 万次耗时（与 Go BenchmarkMerge 同输入）。"""
import json
import os
import sys
import time

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))
from backend.emby_server.metasources import engine, sources  # noqa: E402


def main() -> None:
    with open(os.path.join(os.path.dirname(__file__), "scenario.json"),
              encoding="utf-8") as f:
        scenario = json.load(f)
    case = scenario["cases"][0]
    hits = [sources.Hit(
        source=h["source"], title=h.get("title", ""),
        original_title=h.get("original_title", ""),
        overview=h.get("overview", ""), genres=h.get("genres") or [],
        rating=h.get("rating"), year=h.get("year"), poster=h.get("poster"),
        lang=h.get("lang", "en"), external_ids=h.get("external_ids") or {},
    ) for h in case["hits"]]
    n = 10000
    started = time.perf_counter()
    for _ in range(n):
        result = engine.CollectResult(prefer_chinese=True)
        engine._merge(result, hits)
    elapsed = time.perf_counter() - started
    print(f"python merge x{n}: {elapsed:.3f}s ({elapsed / n * 1e6:.1f} us/op)")


if __name__ == "__main__":
    main()
