#!/usr/bin/env python3
"""Python 侧驱动：直调 cedar-stack metasources.engine._merge 对
scenario.json 的每组 Hit 输入做归并，输出结果 JSON。

用法: run_python.py <scenario.json> <out.json>
环境: CEDAR_REF 指向 cedar-stack 检出（默认 /data/home/gate-shell-repo）。
"""
import json
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.emby_server.metasources import engine, sources  # noqa: E402


def main() -> None:
    scenario_path, out_path = sys.argv[1], sys.argv[2]
    with open(scenario_path, encoding="utf-8") as f:
        scenario = json.load(f)
    results = []
    for case in scenario["cases"]:
        hits = []
        for h in case["hits"]:
            hits.append(sources.Hit(
                source=h["source"], title=h.get("title", ""),
                original_title=h.get("original_title", ""),
                overview=h.get("overview", ""),
                genres=h.get("genres") or [],
                rating=h.get("rating"), year=h.get("year"),
                poster=h.get("poster"), lang=h.get("lang", "en"),
                external_ids=h.get("external_ids") or {},
            ))
        result = engine.CollectResult(prefer_chinese=case["prefer_chinese"])
        engine._merge(result, hits)
        results.append({
            "name": case["name"],
            "fields": result.fields,
            "external_ids": result.external_ids,
        })
    with open(out_path, "w", encoding="utf-8") as f:
        json.dump(results, f, ensure_ascii=False, indent=1, sort_keys=True)
    print(f"python merge: {len(results)} cases -> {out_path}")


if __name__ == "__main__":
    main()
