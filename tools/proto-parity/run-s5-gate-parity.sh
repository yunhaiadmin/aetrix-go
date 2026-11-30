#!/usr/bin/env bash
# S5 决策级对拍：Python 真实门禁函数导出 vs Go 探针导出，逐格深比。
# 四轮配置：默认 / subscription_required=false / 授权闸 token /
# 授权闸 expired。每轮重种子（配置经种子与进程 env 切换）。
set -u
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy
export CEDAR_REF=${CEDAR_REF:-/data/home/gate-shell-repo}
REPO=${REPO:-/data/home/worktrees/step5-s5}
FIX=${FIXTURE_DIR:-/data/home/proto-fixture}
PY=/data/home/smoke-venv/bin/python
source /data/home/parity-fixture/env.sh
export SECRET_KEY=proto-parity-secret EMBY_PUBLIC_URL=http://parity.local:8080
export REDIS_URL=redis://127.0.0.1:16399/0 REDIS_ENABLED=true AETRIX_ROLE=api
export REPO

seed_all() {
  (cd "$CEDAR_REF" && S5_PRECLEAN=1 $PY "$REPO/tools/proto-parity/harness/s5_seed.py" && \
   S2_CLEAN_ONLY=1 $PY "$REPO/tools/proto-parity/harness/s2_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/proto_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/s2_seed.py" && \
   $PY "$REPO/tools/proto-parity/harness/s5_seed.py") > /dev/null || return 1
  $PY -c "import redis; redis.Redis.from_url('redis://127.0.0.1:16399/0').flushdb()"
}

run_round() {
  local name=$1; shift
  echo "=== gate round: $name ==="
  (
    export "$@"
    seed_all || exit 1
    (cd "$CEDAR_REF" && $PY "$REPO/tools/proto-parity/harness/s5_gate_export.py" "$FIX/gate-py-$name.json") || exit 1
    (cd "$REPO" && S5_GATEPROBE_OUT="$FIX/gate-go-$name.json" \
       go test ./internal/proto/ -run TestS5GateProbe -count=1 > /dev/null) || exit 1
  ) || return 1
  $PY - "$FIX/gate-py-$name.json" "$FIX/gate-go-$name.json" <<'PYEOF'
import json, sys
a = json.load(open(sys.argv[1]))
b = json.load(open(sys.argv[2]))
diffs = []
def walk(x, y, path):
    if type(x) is not type(y):
        if isinstance(x, (int, float)) and isinstance(y, (int, float)):
            if x != y:
                diffs.append(f"{path}: {x!r} != {y!r}")
            return
        diffs.append(f"{path}: type {type(x).__name__} != {type(y).__name__} ({x!r} vs {y!r})")
        return
    if isinstance(x, dict):
        for k in sorted(set(x) | set(y)):
            if k not in x or k not in y:
                diffs.append(f"{path}.{k}: missing")
            else:
                walk(x[k], y[k], f"{path}.{k}")
    elif isinstance(x, list):
        if len(x) != len(y):
            diffs.append(f"{path}: len {len(x)} != {len(y)}")
        for i, (u, v) in enumerate(zip(x, y)):
            walk(u, v, f"{path}[{i}]")
    elif x != y:
        diffs.append(f"{path}: {x!r} != {y!r}")
walk(a, b, "$")
if diffs:
    print(f"DIFFS ({len(diffs)}):")
    for d in diffs[:20]:
        print("  ", d)
    sys.exit(1)
print("gate parity equal")
PYEOF
}

# 授权令牌公钥先行生成（token 种子写 license_pub.txt）。
(cd "$CEDAR_REF" && S5_LICENSE_MODE=token $PY "$REPO/tools/proto-parity/harness/s5_seed.py" > /dev/null) || exit 1
PUB=$(cat "$FIX/license_pub.txt")

fail=0
run_round default || fail=1
run_round suboff S5_SUB_REQUIRED=false || fail=1
run_round lictoken S5_LICENSE_MODE=token AETRIX_LICENSE_ENFORCE=1 AETRIX_LICENSE_PUBKEY="$PUB" || fail=1
run_round licexpired S5_LICENSE_MODE=expired AETRIX_LICENSE_ENFORCE=1 AETRIX_LICENSE_PUBKEY="$PUB" || fail=1
if [ $fail -eq 0 ]; then echo "S5 gate parity: all rounds equal"; else echo "S5 gate parity FAILED"; exit 1; fi
