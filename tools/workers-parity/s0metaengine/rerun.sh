#!/usr/bin/env bash
# s0metaengine 对拍一键复跑（在测试机 muse 上）。
set -euo pipefail
cd "$(dirname "$0")"
ROOT=$(cd ../../.. && pwd)
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
/data/home/smoke-venv/bin/python run_python.py scenario.json "$WORK/py.json"
(cd "$ROOT" && go run ./tools/workers-parity/s0metaengine/godriver \
  "$OLDPWD/scenario.json" "$WORK/go.json")
/data/home/smoke-venv/bin/python compare.py "$WORK/py.json" "$WORK/go.json"
