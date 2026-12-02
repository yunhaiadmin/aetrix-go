#!/usr/bin/env bash
# 账本影子增量重放包装（灰度接线 G9b，设计稿 §4.5）。
#
# 每 30 分钟由宿主机 cron/systemd timer 跑一次：
#   1. slice_ops.py 按水位切出增量 JSONL（不改驱动本体）；
#   2. 原样喂 cmd/ledger-shadow 驱动（驱动内含自签扩展，op 带
#      user_id 时按影子库 token_version 现签 access JWT）；
#   3. 一行摘要追加进 runs 日志（时刻、重放 ops 数、failed 数、
#      total_diff、水位）；diff 非 0 或 failed 非 0 时把驱动完整
#      输出一并附在摘要行之后，供巡检/审计轮带出；
#   4. failed=0 才把候选水位扶正；failed>0 保持旧水位，下轮重喂
#      同一增量（账本 op 幂等，重喂安全）。
# 增量为空也照样跑驱动：全表 diff 每轮都做（设计稿 §4.5）。
#
# 环境（均可覆盖；凭据只走 env、绝不回显）：
#   LEDGER_SHADOW_BIN  驱动二进制（必填，无默认——由部署时构建指定）
#   DATABASE_URL / LEDGER_SHADOW_DATABASE_URL / SECRET_KEY
#                      驱动所需三件（真实库只读地用、影子库、签名密钥）
#   OPS_DIR            操作流目录（默认 /data/ledger-shadow）
#   STATE_FILE         水位文件（默认 /data/ledger-shadow-watermark.json；
#                      首次运行前用 slice_ops.py --init <L0> 初始化，
#                      L0 取播种记录，见 scripts/ledger-shadow-seed）
#   RUNS_LOG           运行日志（默认 portal/monitoring/ledger-shadow-runs.log）
#   TS_MODE            驱动 -ts 模式（默认 minute）
#
# 退出码：与本轮结论一致——diff=0 且 failed=0 为 0，其余为 1；
# 切分失败等前置错误为 2。
set -uo pipefail

BIN=${LEDGER_SHADOW_BIN:-}
OPS_DIR=${OPS_DIR:-/data/ledger-shadow}
STATE_FILE=${STATE_FILE:-/data/ledger-shadow-watermark.json}
RUNS_LOG=${RUNS_LOG:-/opt/aetrix-backend-stage/portal/monitoring/ledger-shadow-runs.log}
TS_MODE=${TS_MODE:-minute}
HERE=$(cd "$(dirname "$0")" && pwd)

if [ -z "$BIN" ] || [ ! -x "$BIN" ]; then
  echo "LEDGER_SHADOW_BIN missing or not executable: '$BIN'" >&2
  exit 2
fi
for v in DATABASE_URL LEDGER_SHADOW_DATABASE_URL SECRET_KEY; do
  if [ -z "${!v:-}" ]; then
    echo "env $v is required (not printed)" >&2
    exit 2
  fi
done

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

SLICE_OUT=$(python3 "$HERE/slice_ops.py" --dir "$OPS_DIR" \
  --state "$STATE_FILE" --out "$TMP/inc.jsonl" \
  --out-state "$TMP/state.json" 2>"$TMP/slice.err")
if [ $? -ne 0 ]; then
  echo "slice failed: $(cat "$TMP/slice.err")" >&2
  exit 2
fi
INC_LINES=$(wc -l < "$TMP/inc.jsonl" | tr -d ' ')
wm_of() { python3 -c 'import json,sys; s=json.load(open(sys.argv[1])); print("%s:%s" % (s["file"], s["line"]))' "$1"; }
NEW_WM=$(wm_of "$TMP/state.json")

"$BIN" -ts "$TS_MODE" "$TMP/inc.jsonl" > "$TMP/driver.out" 2>&1
DRIVER_RC=$?
REPLAYED=$(grep -oE 'replayed=[0-9]+' "$TMP/driver.out" | tail -1 | cut -d= -f2)
FAILED=$(grep -oE 'failed=[0-9]+' "$TMP/driver.out" | tail -1 | cut -d= -f2)
TOTAL_DIFF=$(grep -oE 'total_diff=[0-9]+' "$TMP/driver.out" | tail -1 | cut -d= -f2)
REPLAYED=${REPLAYED:-?}; FAILED=${FAILED:-?}; TOTAL_DIFF=${TOTAL_DIFF:-?}

# failed=0 才扶正候选水位；否则保持旧水位（摘要里如实记旧水位）。
if [ "$FAILED" = "0" ]; then
  cp "$TMP/state.json" "$STATE_FILE"
  WM_NOW=$NEW_WM
else
  WM_NOW=$(wm_of "$STATE_FILE")
fi

mkdir -p "$(dirname "$RUNS_LOG")"
{
  printf '%s ops=%s replayed=%s failed=%s total_diff=%s driver_rc=%s watermark=%s\n' \
    "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$INC_LINES" "$REPLAYED" "$FAILED" \
    "$TOTAL_DIFF" "$DRIVER_RC" "$WM_NOW"
  if [ "$TOTAL_DIFF" != "0" ] || [ "$FAILED" != "0" ] || [ "$DRIVER_RC" -gt 1 ]; then
    echo "--- driver output (abnormal run) ---"
    cat "$TMP/driver.out"
    echo "--- end driver output ---"
  fi
} >> "$RUNS_LOG"

if [ "$FAILED" != "0" ]; then
  echo "watermark held at previous position (failed=$FAILED); increment will be re-fed next run" >&2
fi

if [ "$TOTAL_DIFF" = "0" ] && [ "$FAILED" = "0" ] && [ "$DRIVER_RC" = "0" ]; then
  exit 0
fi
exit 1
