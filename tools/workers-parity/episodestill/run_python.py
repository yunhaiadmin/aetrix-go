"""驱动 Python 现行 episode_still 工人跑满两轮（21 种子 > 单轮 20 条
上限，第二轮只剩 id 21）→ 导出终态 JSON。

用法：run_python.py <out.json>
Env: DATABASE_URL, CEDAR_REF, EMBY_LOCALIZE_IMAGES=1,
     EMBY_IMAGE_DIR（当侧图床目录）。
"""
import os
import sys

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-tip"))

from backend.emby_server import episode_still_worker as es  # noqa: E402


def main():
    for i in range(5):
        counts = es.run_round()
        print("round", i, counts, flush=True)
        if sum(counts.values()) == 0:
            break
    sys.argv = [sys.argv[0], sys.argv[1]]
    import dump as d
    d.main()


if __name__ == "__main__":
    main()
