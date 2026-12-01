#!/usr/bin/env bash
# scanner 对拍一键复跑（本机版）：rerun.sh 的基础设施适配。
# 与 rerun.sh 的唯一区别是基建来源——便携 PG 16 自举（与
# biz-parity-s2/run.sh 同法：~/workspace/.pgsys 拷到 /tmp 后以
# nobody 身份跑、trust 认证、127.0.0.1:54399）、本机 venv
# （~/workspace/.s7venv）、本机 cedar 参照检出、WORK 目录放
# ~/workspace 下（/tmp 只有 512M 且会被清理）、go 用钉住的
# 工具链。用例、种子、轮次与比对口径与 rerun.sh 原样一致：
# 三轮：首扫对账 → 二扫（增量秒跳）对账 → 删一文件+改名一文件
# 后三扫对账。
set -eu
unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY ALL_PROXY all_proxy no_proxy NO_PROXY || true

HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/../../.." && pwd)
WORK=$HOME/workspace/.parity-scanner
PY=$HOME/workspace/.s7venv/bin/python
GO=$HOME/workspace/tools/go1.27.1/bin/go
export TMPDIR=$HOME/workspace/.gotmp GOTMPDIR=$HOME/workspace/.gotmp
export GOCACHE=$HOME/workspace/.gocache
export GOPATH=$HOME/workspace/.gopath
mkdir -p "$WORK" "$TMPDIR"

# ---- 夹具 PG：54399 无响应时自举（与 biz-parity-s2/run.sh 同法） ----
PGBIN=$HOME/workspace/.pgsys/root/usr/lib/postgresql/16/bin
export LD_LIBRARY_PATH=$HOME/workspace/.pgsys/root/usr/lib/x86_64-linux-gnu
if ! "$PGBIN/pg_isready" -h 127.0.0.1 -p 54399 > /dev/null 2>&1; then
  PGSYS=/tmp/pgsys-s1
  if [ ! -x "$PGSYS/usr/lib/postgresql/16/bin/initdb" ]; then
    rm -rf "$PGSYS"
    cp -r $HOME/workspace/.pgsys/root "$PGSYS"
    chmod -R a+rX "$PGSYS"
  fi
  PGBIN=$PGSYS/usr/lib/postgresql/16/bin
  export LD_LIBRARY_PATH=$PGSYS/usr/lib/x86_64-linux-gnu
  PGDATA=/tmp/pgdata-s1
  PGRUN=/tmp/pgrun-s1
  mkdir -p "$PGRUN"
  chmod 777 "$PGRUN"
  if [ ! -f "$PGDATA/PG_VERSION" ]; then
    rm -rf "$PGDATA"
    setpriv --reuid=65534 --regid=65534 --clear-groups \
      "$PGBIN/initdb" -D "$PGDATA" --auth=trust -U postgres --locale=C.UTF-8 > /tmp/pgscan-initdb.log 2>&1 || { tail -5 /tmp/pgscan-initdb.log; exit 1; }
  fi
  setpriv --reuid=65534 --regid=65534 --clear-groups \
    "$PGBIN/pg_ctl" -D "$PGDATA" -l /tmp/pgscan-pg.log \
    -o "-p 54399 -h 127.0.0.1 -k $PGRUN" start || { tail -5 /tmp/pgscan-pg.log; exit 1; }
  for _ in $(seq 1 20); do
    "$PGBIN/pg_isready" -h 127.0.0.1 -p 54399 > /dev/null 2>&1 && break
    sleep 0.5
  done
fi
PSQL="$PGBIN/psql -h 127.0.0.1 -p 54399 -U postgres"
# rerun.sh 的 DSN 角色是 repro（docker 侧用户）；本机 trust 认证下
# 建同名超级用户角色，DSN 形态保持不变（密码不被校验）。
$PSQL -d postgres -tAc "SELECT 1 FROM pg_roles WHERE rolname = 'repro'" 2>/dev/null | grep -q 1 || \
  $PSQL -d postgres -c "CREATE ROLE repro LOGIN SUPERUSER" > /dev/null

PW=fixture
PY_DB="postgresql://repro:${PW}@localhost:54399/workers_scanner_py"
GO_DB="postgresql://repro:${PW}@localhost:54399/workers_scanner_go"
for db in workers_scanner_py workers_scanner_go; do
  $PSQL -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db" >/dev/null
  $PSQL -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db" >/dev/null
  $PSQL -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm" >/dev/null
done
rm -rf "$WORK/tree_py" "$WORK/tree_go" "$WORK/img_py" "$WORK/img_go"
mkdir -p "$WORK/img_py" "$WORK/img_go"
export CEDAR_REF="${CEDAR_REF:-$HOME/workspace/tmp/cedar-ref}"
export SECRET_KEY=fixture-secret
export TZ=UTC
export SCAN_MISSING_GRACE_SCANS=1

echo "== seed python side =="
DATABASE_URL="${PY_DB}" "$PY" "$HERE/seed.py" "$WORK/tree_py"
# rerun.sh 用 cp -a；本机沙箱禁 chown，cp -a 会因保 ownership 失败
# 返回非零被 set -e 打断。对拍只依赖 mtime 保真（指纹配方含
# mtime_ns），改用只保时间戳的复制，语义等价。
cp -r --preserve=timestamps "$WORK/tree_py" "$WORK/tree_go"
echo "== seed go side =="
DATABASE_URL="${GO_DB}" SKIP_TREE=1 "$PY" "$HERE/seed.py" "$WORK/tree_go"

echo "== build godriver =="
(cd "$ROOT" && "$GO" build -o "$WORK/godriver" ./tools/workers-parity/scanner/godriver)

run_round() {
  round=$1
  echo "== round $round: python =="
  DATABASE_URL="${PY_DB}" EMBY_IMAGE_DIR="$WORK/img_py" \
    "$PY" "$HERE/run_python.py" 1 2 > "$WORK/stats_py_$round.jsonl"
  cat "$WORK/stats_py_$round.jsonl"
  echo "== round $round: go =="
  DATABASE_URL="${GO_DB}" EMBY_IMAGE_DIR="$WORK/img_go" \
    "$WORK/godriver" 1 2 > "$WORK/stats_go_$round.jsonl"
  cat "$WORK/stats_go_$round.jsonl"
  echo "== round $round: compare =="
  "$PY" "$HERE/compare.py" "$PY_DB" "$GO_DB" "$WORK/tree_py" "$WORK/tree_go" \
    --stats-py "$WORK/stats_py_$round.jsonl" --stats-go "$WORK/stats_go_$round.jsonl"
}

run_round 1
run_round 2

echo "== mutate: delete S01E02 + rename dirty-title file =="
rm "$WORK/tree_py/shows/庆余年 (2019)/Season 1/庆余年 S01E02.mkv" \
   "$WORK/tree_go/shows/庆余年 (2019)/Season 1/庆余年 S01E02.mkv"
mv "$WORK/tree_py/movies/脏标题.WEB-DL.2160p.H265-GRP.mkv" "$WORK/tree_py/movies/脏标题.1080p.WEB-DL.mkv"
mv "$WORK/tree_go/movies/脏标题.WEB-DL.2160p.H265-GRP.mkv" "$WORK/tree_go/movies/脏标题.1080p.WEB-DL.mkv"

# 变异动了目录 mtime：两侧冻结回同值，目录指纹才可比（配方含 dir mtime_ns）
"$PY" - "$WORK/tree_py" "$WORK/tree_go" <<'PYEOF'
import os, sys
for tree in sys.argv[1:]:
    for dirpath, _dirs, _files in os.walk(tree):
        os.utime(dirpath, (1700000000, 1700000000))
PYEOF

run_round 3
echo "ALL ROUNDS PASS"
