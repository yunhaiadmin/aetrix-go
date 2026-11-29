#!/bin/bash
# episode_still 基准：bench 30（亮场 mp4 ×30，同图队列），两侧 /usr/bin/time -v。
# Python：run_round 循环至无进展（串行、条间 1s）；Go：ONCE 两轮（20+10，串行、条间 1s）。
# 两边同口径，耗时差只反映 ffmpeg/落图/DB 环节。
set -euo pipefail
P=/data/home/worktrees/go-step3-episode-still/tools/workers-parity/episodestill
PY=/data/home/smoke-venv/bin/python
PW=$(docker inspect pg-repro --format '{{json .Config.Env}}' | python3 -c 'import json,sys; print([e.split("=",1)[1] for e in json.load(sys.stdin) if e.startswith("POSTGRES_PASSWORD=")][0])')
for db in workers_es_bench_py workers_es_bench_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db"
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db"
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm"
done
rm -rf /data/home/es-parity/bench-py-images /data/home/es-parity/bench-go-images
mkdir -p /data/home/es-parity/bench-py-images /data/home/es-parity/bench-go-images
cd "$P"
for side in py go; do
  DATABASE_URL="postgresql://repro:$PW@127.0.0.1:54399/workers_es_bench_$side" \
    MEDIA_DIR=/data/home/es-parity/media CEDAR_REF=/data/home/worktrees/cedar-tip \
    EMBY_LOCALIZE_IMAGES=1 EMBY_IMAGE_DIR="/data/home/es-parity/bench-$side-images" \
    "$PY" seed.py bench 30
done
echo "=== PYTHON bench 30 ==="
DATABASE_URL="postgresql://repro:$PW@127.0.0.1:54399/workers_es_bench_py" \
  CEDAR_REF=/data/home/worktrees/cedar-tip \
  EMBY_LOCALIZE_IMAGES=1 EMBY_IMAGE_DIR=/data/home/es-parity/bench-py-images \
  /usr/bin/time -v "$PY" -c "
import os, sys
sys.path.insert(0, os.environ['CEDAR_REF'])
from backend.emby_server import episode_still_worker as es
for i in range(5):
    c = es.run_round()
    print('round', i, c, flush=True)
    if sum(c.values()) == 0: break
" 2>&1 | grep -E "round|Elapsed|Maximum resident|Exit"
echo "=== GO bench 30 (ONCE x2) ==="
BIN=/tmp/es-parity/aetrix-worker
for i in 1 2; do
  GO_WORKER_EPISODE_STILL_ENABLED=1 GO_WORKER_ONCE=1 \
    EMBY_LOCALIZE_IMAGES=1 EMBY_IMAGE_DIR=/data/home/es-parity/bench-go-images \
    DATABASE_URL="postgresql://repro:$PW@127.0.0.1:54399/workers_es_bench_go" \
    /usr/bin/time -v "$BIN" 2>&1 | grep -E "episode still round|Elapsed|Maximum resident|Exit"
done
echo "=== COUNTS ==="
for db in workers_es_bench_py workers_es_bench_go; do
  echo "-- $db"
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -t -c "SELECT count(*) FROM emby_items WHERE poster_path IS NOT NULL"
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -t -c "SELECT count(*) FROM emby_episode_still_attempts WHERE status='done'"
done
echo BENCH-DONE
