#!/usr/bin/env bash
# s0mountcreds 对拍一键复跑（在测试机 muse 上）。
set -euo pipefail
cd "$(dirname "$0")"
ROOT=$(cd ../../.. && pwd)
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
export SECRET_KEY="s0-parity-secret-0123456789abcdef"
export MOUNT_KEK_DIR="$WORK/kek"
mkdir -p "$MOUNT_KEK_DIR"
# 合成测试 KEK（非真实凭据）：一行 urlsafe-b64 Fernet 密钥，0600。
/data/home/smoke-venv/bin/python -c \
  "from cryptography.fernet import Fernet; open('$MOUNT_KEK_DIR/testkey.b64','wb').write(Fernet.generate_key())"
chmod 600 "$MOUNT_KEK_DIR/testkey.b64"
PY=/data/home/smoke-venv/bin/python
$PY run_python.py seal "$WORK/samples.json"
(cd "$ROOT" && go run ./tools/workers-parity/s0mountcreds/godriver open \
  "$WORK/samples.json" "$WORK/py_opened.json")
(cd "$ROOT" && go run ./tools/workers-parity/s0mountcreds/godriver seal \
  "$WORK/go_samples.json")
$PY run_python.py open "$WORK/go_samples.json" "$WORK/go_opened.json"
$PY compare.py "$WORK/samples.json" "$WORK/py_opened.json" \
  "$WORK/go_samples.json" "$WORK/go_opened.json"
