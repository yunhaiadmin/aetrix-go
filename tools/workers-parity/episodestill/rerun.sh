#!/bin/bash
# episode_still 对拍重跑：重建两库 → 播种 → Python 两轮 → Go 两轮 → 对比。
# 密码只经 shell 变量流转，不打印。
set -euo pipefail
P=/data/home/worktrees/go-step3-episode-still/tools/workers-parity/episodestill
PY=/data/home/smoke-venv/bin/python
PW=$(docker inspect pg-repro --format '{{json .Config.Env}}' | python3 -c 'import json,sys; print([e.split("=",1)[1] for e in json.load(sys.stdin) if e.startswith("POSTGRES_PASSWORD=")][0])')
export PGPASSWORD="$PW"
for db in workers_es_py workers_es_go; do
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "DROP DATABASE IF EXISTS $db"
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d postgres -v ON_ERROR_STOP=1 -c "CREATE DATABASE $db"
  docker exec -e PGPASSWORD="$PW" pg-repro psql -U repro -d "$db" -v ON_ERROR_STOP=1 -c "CREATE EXTENSION IF NOT EXISTS pg_trgm"
done
rm -rf /data/home/es-parity/py-images /data/home/es-parity/go-images
mkdir -p /data/home/es-parity/py-images /data/home/es-parity/go-images
for side in py go; do
  DATABASE_URL="postgresql://repro:$PW@127.0.0.1:54399/workers_es_$side" MEDIA_DIR=/data/home/es-parity/media CEDAR_REF=/data/home/worktrees/cedar-tip $PY $P/seed.py parity
done
cd "$P"
DATABASE_URL="postgresql://repro:$PW@127.0.0.1:54399/workers_es_py" EMBY_LOCALIZE_IMAGES=1 EMBY_IMAGE_DIR=/data/home/es-parity/py-images CEDAR_REF=/data/home/worktrees/cedar-tip $PY run_python.py /data/home/es-parity/py.json
GO_REF=/data/home/worktrees/go-step3-episode-still DATABASE_URL="postgresql://repro:$PW@127.0.0.1:54399/workers_es_go" EMBY_IMAGE_DIR=/data/home/es-parity/go-images bash run_go.sh /data/home/es-parity/go.json
$PY compare.py /data/home/es-parity/py.json /data/home/es-parity/go.json
echo RERUN-DONE
