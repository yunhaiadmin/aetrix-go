#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""slice_ops.py 的单元测试（标准库 unittest，无外部依赖）。

运行：python3 -m unittest slice_ops_test.py（在本目录下）
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SLICE = os.path.join(HERE, "slice_ops.py")


def write(path, text):
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(text)


class SliceOpsTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.ops_dir = os.path.join(self.tmp, "ops")
        os.makedirs(self.ops_dir)
        self.state = os.path.join(self.tmp, "watermark.json")
        self.out = os.path.join(self.tmp, "inc.jsonl")
        self.out_state = os.path.join(self.tmp, "state.json")

    def run_slice(self, *extra):
        return subprocess.run(
            [sys.executable, SLICE, "--dir", self.ops_dir,
             "--state", self.state, "--out", self.out,
             "--out-state", self.out_state, *extra],
            capture_output=True, text=True)

    def set_state(self, file, line):
        write(self.state, json.dumps({"file": file, "line": line}))

    def out_lines(self):
        with open(self.out, encoding="utf-8") as fh:
            return fh.read().splitlines()

    def new_state(self):
        with open(self.out_state, encoding="utf-8") as fh:
            return json.load(fh)

    def test_plain_increment(self):
        write(os.path.join(self.ops_dir, "ops.jsonl"),
              "l1\nl2\nl3\nl4\nl5\n")
        self.set_state("ops.jsonl", 2)
        r = self.run_slice()
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.out_lines(), ["l3", "l4", "l5"])
        self.assertEqual(self.new_state(), {"file": "ops.jsonl", "line": 5})

    def test_rotation_pending(self):
        # 水位停在已轮转文件中间：先吃完旧文件尾巴，再吃新文件。
        write(os.path.join(self.ops_dir, "ops-2026-W49.jsonl"),
              "a1\na2\na3\na4\na5\n")
        write(os.path.join(self.ops_dir, "ops.jsonl"), "b1\nb2\n")
        self.set_state("ops-2026-W49.jsonl", 3)
        r = self.run_slice()
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.out_lines(), ["a4", "a5", "b1", "b2"])
        self.assertEqual(self.new_state(), {"file": "ops.jsonl", "line": 2})

    def test_trailing_partial_line_dropped(self):
        # 捕获方单次 write 整行，理论上不会有半行；仍防一手：末行
        # 无换行符视为未写完，本轮不消费、下轮重读。
        write(os.path.join(self.ops_dir, "ops.jsonl"), "l1\nl2\nl3-part")
        self.set_state("ops.jsonl", 1)
        r = self.run_slice()
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.out_lines(), ["l2"])
        self.assertEqual(self.new_state(), {"file": "ops.jsonl", "line": 2})

    def test_empty_increment_keeps_position(self):
        write(os.path.join(self.ops_dir, "ops.jsonl"), "l1\nl2\n")
        self.set_state("ops.jsonl", 2)
        r = self.run_slice()
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.out_lines(), [])
        self.assertEqual(self.new_state(), {"file": "ops.jsonl", "line": 2})

    def test_missing_state_requires_init(self):
        write(os.path.join(self.ops_dir, "ops.jsonl"), "l1\n")
        r = self.run_slice()
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("init", r.stderr)

    def test_init_writes_state(self):
        write(os.path.join(self.ops_dir, "ops.jsonl"), "l1\nl2\n")
        r = subprocess.run(
            [sys.executable, SLICE, "--state", self.state, "--init", "2"],
            capture_output=True, text=True)
        self.assertEqual(r.returncode, 0, r.stderr)
        with open(self.state, encoding="utf-8") as fh:
            self.assertEqual(json.load(fh), {"file": "ops.jsonl", "line": 2})

    def test_state_file_vanished_is_error(self):
        # 水位指向的文件不见了（轮转脚本永不删文件，出现即异常）：
        # 宁可报错停住，也不许静默跳过未重放段。
        write(os.path.join(self.ops_dir, "ops.jsonl"), "l1\n")
        self.set_state("ops-2026-W48.jsonl", 10)
        r = self.run_slice()
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("ops-2026-W48.jsonl", r.stderr)


if __name__ == "__main__":
    unittest.main()
