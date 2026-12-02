#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""账本影子增量重放的水位切分（G9b，配合 replay_incremental.sh）。

消费模型（与 G9a 轮转脚本 rotate_ledger_shadow.py 的口径对齐）：
操作流目录里有当前文件 ``ops.jsonl`` 与已轮转文件
``ops-YYYY-Www.jsonl`` / ``ops-YYYYMMDD-HHMMSS.jsonl``（轮转永不
删除）。消费顺序＝已轮转文件按文件名升序、``ops.jsonl`` 最后。

水位（state 文件，JSON）：``{"file": <basename>, "line": <n>}``
表示该文件前 n 行（1-based 计数）及其之前全部文件均已消费完。

本脚本只做切分：把水位之后的新行按消费顺序拼进 --out 指定的
增量文件，并把候选新水位写到 --out-state；**不改水位原件**——
由包装脚本在驱动重放成功（failed=0）后才把候选水位扶正，
failed>0 时下轮重喂同一增量（账本 op 幂等，重喂安全）。

细节：
- 文件末行无换行符视为尚未写完（捕获方整行单次 write，理论上
  不出现），本轮不消费、下轮重读；
- 水位指向的文件在目录里找不到 → 报错退出（轮转永不删文件，
  出现即异常，宁可停住也不静默跳过未重放段）；
- 水位文件不存在 → 报错并提示先 --init（初始水位取播种记录的
  L0：播种快照已含 L0 及之前的写，只从 L0 之后开始消费）。

用法：
    slice_ops.py --dir /data/ledger-shadow \
        --state /data/ledger-shadow-watermark.json \
        --out inc.jsonl --out-state state.json
    slice_ops.py --state <file> --init <L0>   # 初始化水位
"""
import argparse
import json
import os
import sys

CURRENT = "ops.jsonl"


def ordered_files(ops_dir):
    """消费顺序：已轮转文件（文件名升序）在前，当前文件最后。"""
    try:
        names = os.listdir(ops_dir)
    except FileNotFoundError:
        return []
    rotated = sorted(
        n for n in names
        if n.startswith("ops") and n.endswith(".jsonl") and n != CURRENT)
    files = rotated
    if CURRENT in names:
        files = files + [CURRENT]
    return files


def complete_lines(path):
    """读文件并只返回以换行结尾的完整行（不含换行符）。"""
    with open(path, "rb") as fh:
        data = fh.read()
    if not data:
        return []
    parts = data.split(b"\n")
    # split 后最后一段：文件以 \n 结尾时为空串；否则是未写完的半行。
    # 两种情况都丢弃最后一段。
    parts = parts[:-1]
    return [p.decode("utf-8", errors="replace") for p in parts]


def slice_increment(ops_dir, state):
    """按水位切增量。返回 (增量行列表, 候选新水位)。"""
    files = ordered_files(ops_dir)
    if state["file"] not in files:
        raise ValueError(
            f"watermark file {state['file']} not found in {ops_dir} "
            f"(files: {files}); refusing to skip unreplayed ops")
    start = files.index(state["file"])
    increment = []
    new_state = dict(state)
    for idx in range(start, len(files)):
        name = files[idx]
        lines = complete_lines(os.path.join(ops_dir, name))
        skip = state["line"] if idx == start else 0
        if len(lines) < skip:
            raise ValueError(
                f"{name} has {len(lines)} complete lines, "
                f"watermark says {skip} consumed")
        increment.extend(lines[skip:])
        new_state = {"file": name, "line": len(lines)}
    return increment, new_state


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dir", help="操作流目录")
    parser.add_argument("--state", required=True, help="水位文件路径")
    parser.add_argument("--out", help="增量 JSONL 输出路径")
    parser.add_argument("--out-state", help="候选新水位输出路径")
    parser.add_argument("--init", type=int, default=None,
                        help="初始化水位：ops.jsonl 已消费行数（播种 L0）")
    args = parser.parse_args()

    if args.init is not None:
        state = {"file": CURRENT, "line": args.init}
        with open(args.state, "w", encoding="utf-8") as fh:
            json.dump(state, fh)
            fh.write("\n")
        print(f"watermark initialized: {state}")
        return 0

    if not args.dir or not args.out or not args.out_state:
        parser.error("--dir/--out/--out-state are required unless --init")
    if not os.path.exists(args.state):
        print(f"watermark file {args.state} missing; initialize it first "
              f"with --init <L0 from the seed record>", file=sys.stderr)
        return 3
    with open(args.state, encoding="utf-8") as fh:
        state = json.load(fh)
    try:
        increment, new_state = slice_increment(args.dir, state)
    except ValueError as exc:
        print(f"slice failed: {exc}", file=sys.stderr)
        return 4
    with open(args.out, "w", encoding="utf-8") as fh:
        for line in increment:
            fh.write(line + "\n")
    with open(args.out_state, "w", encoding="utf-8") as fh:
        json.dump(new_state, fh)
        fh.write("\n")
    print(f"increment_lines={len(increment)} "
          f"from={state['file']}:{state['line']} "
          f"to={new_state['file']}:{new_state['line']}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
