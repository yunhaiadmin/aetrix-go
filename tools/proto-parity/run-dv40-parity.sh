#!/usr/bin/env bash
# DV-40 失败路对拍（第 6 步 S2 补跑）：同构种子双库，Python
# _apply_refresh_failure 与 Go applyRefreshFailure 各跑一遍，
# 终态（绑定/凭据落态 + 变体行收回/登记标记）深比。
# 两格：expired（落态+登记）、throttled（全无动作）。
#
# 环境：便携 PG 127.0.0.1:54399（parity 角色）；venv
# ~/workspace/.s7venv；CEDAR_REF 默认 ~/workspace/tmp/cedar-ref。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy no_proxy NO_PROXY

REPO=$(cd "$(dirname "$0")/../.." && pwd)
cd "$REPO"
FIX=$HOME/workspace/.parity-dv40
PY=$HOME/workspace/.s7venv/bin/python
GO=$HOME/workspace/tools/go1.27.1/bin/go
export CEDAR_REF=${CEDAR_REF:-$HOME/workspace/tmp/cedar-ref}
export TMPDIR=$HOME/workspace/.gotmp GOTMPDIR=$HOME/workspace/.gotmp
export GOCACHE=$HOME/workspace/.gocache GOPATH=$HOME/workspace/.gopath
export SECRET_KEY=proto-parity-secret
mkdir -p "$FIX"

PGBIN=$HOME/workspace/.pgsys/root/usr/lib/postgresql/16/bin
export LD_LIBRARY_PATH=$HOME/workspace/.pgsys/root/usr/lib/x86_64-linux-gnu
$PGBIN/pg_isready -h 127.0.0.1 -p 54399 > /dev/null 2>&1 || {
  echo "fixture PG not running on 54399 (start it via a parity run.sh first)"; exit 1; }
for db in dv40_parity_py dv40_parity_go; do
  $PGBIN/psql -h 127.0.0.1 -p 54399 -U postgres -d postgres -tAc \
    "SELECT 1 FROM pg_database WHERE datname='$db'" | grep -q 1 || \
    $PGBIN/psql -h 127.0.0.1 -p 54399 -U postgres -d postgres -c \
      "CREATE DATABASE $db OWNER parity" > /dev/null
done

PLAIN="postgresql://parity:x@127.0.0.1:54399"
BASE="postgresql+psycopg2://parity:x@127.0.0.1:54399"
FAIL=0
for kind in expired throttled; do
  DATABASE_URL="$BASE/dv40_parity_py" PYTHONPATH="$CEDAR_REF" \
    $PY "$REPO/tools/proto-parity/harness/dv40.py" seed > /dev/null || exit 1
  DATABASE_URL="$BASE/dv40_parity_go" PYTHONPATH="$CEDAR_REF" \
    $PY "$REPO/tools/proto-parity/harness/dv40.py" seed > /dev/null || exit 1

  DATABASE_URL="$BASE/dv40_parity_py" PYTHONPATH="$CEDAR_REF" \
    $PY "$REPO/tools/proto-parity/harness/dv40.py" run "$kind" > /dev/null || exit 1
  DATABASE_URL="$PLAIN/dv40_parity_go" DV40_KIND="$kind" \
    DV40_PARITY_OUT="$FIX/go-$kind.json" \
    $GO test ./internal/proto/ -run TestDV40RefreshFailureParity -count=1 \
    > "$FIX/go-test-$kind.log" 2>&1 || { echo "go dv40 $kind failed"; tail -5 "$FIX/go-test-$kind.log"; exit 1; }

  DATABASE_URL="$BASE/dv40_parity_py" PYTHONPATH="$CEDAR_REF" \
    $PY "$REPO/tools/proto-parity/harness/dv40.py" dump > "$FIX/py-$kind.json" || exit 1

  $PY - "$FIX/py-$kind.json" "$FIX/go-$kind.json" "$kind" <<'EOF' || FAIL=1
import json, sys
py = json.load(open(sys.argv[1])); go = json.load(open(sys.argv[2])); kind = sys.argv[3]
def norm(st):
    for v in st["variants"]:
        # 新落的标记时间双侧必然不同，只比有无；种子既有时间
        # （id=2 revoked / id=3 pending）必须逐字不变、比原文。
        if v["id"] != 2: v["revoked_ts"] = "<ts>" if v["revoked_ts"] else None
        if v["id"] != 3: v["pending_ts"] = "<ts>" if v["pending_ts"] else None
    return st
if norm(py) == norm(go):
    print(f"DV40 {kind}: PARITY OK")
else:
    print(f"DV40 {kind}: PARITY FAIL\n  py={json.dumps(py, ensure_ascii=False)}\n  go={json.dumps(go, ensure_ascii=False)}")
    sys.exit(1)
EOF
done
[ $FAIL -eq 0 ] && echo "DV40 ALL OK" || echo "DV40 FAILURES"
exit $FAIL
