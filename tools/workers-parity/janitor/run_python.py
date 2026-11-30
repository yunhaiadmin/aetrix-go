#!/usr/bin/env python3
"""Run the Python janitor tick once and dump the rounds dict."""
import json
import sys

sys.path.insert(0, "/data/home/gate-shell-repo")

from backend.emby_server import maintenance  # noqa: E402


def main():
    result = maintenance.janitor_tick(heavy=True)
    out = sys.argv[1]
    with open(out, "w") as fh:
        json.dump(result, fh, sort_keys=True, default=str)
    print("python rounds:", json.dumps(result, sort_keys=True, default=str))


if __name__ == "__main__":
    main()
