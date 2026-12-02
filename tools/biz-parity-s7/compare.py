"""S5b 对拍结果比对：两份 driver 结果 JSON 深比（状态码 +
body + derived）。归一化：ISO 时间戳（独立串或串内子串，含
微秒/时区偏移）→ <ts>；epoch 秒（int/float，>=1e9）→ <ts>；
数字 int/float 形态等价。

用法：python compare.py result-py.json result-go.json
退出码 0 = 全等。
"""
import json
import re
import sys

ISO_SUB = re.compile(
    r"\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?([+-]\d{2}:?\d{2}|Z)?"
    r"|\d{4}-\d{2}-\d{2} \d{2}:\d{2}(?![\d:])")

# 随机批次标识（uuid4 hex，逐运行必不同，不对拍其值本身）
HEX32 = re.compile(r"^[0-9a-f]{32}$")


def norm(v):
    if isinstance(v, str):
        if HEX32.match(v):
            return "<id32>"
        return ISO_SUB.sub("<ts>", v)
    if isinstance(v, bool):
        return v
    if isinstance(v, (int, float)):
        if abs(v) >= 1e9:
            return "<ts>"
        return float(v)
    if isinstance(v, list):
        return [norm(x) for x in v]
    if isinstance(v, dict):
        return {k: ("<elapsed>" if k in ("uptime_seconds", "lag_seconds")
                    # 密钥池 current 是 Python 客户端启动随机选钥的
                    # 指针（反风控设计），逐运行随机，不对拍该位
                    else "<current>" if k == "current" and isinstance(x, bool)
                    else norm(x))
                for k, x in v.items()}
    return v


def main():
    py = json.load(open(sys.argv[1]))
    go = json.load(open(sys.argv[2]))
    py_cases = {c["name"]: c for c in py["cases"]}
    go_cases = {c["name"]: c for c in go["cases"]}
    problems = []
    for name in sorted(set(py_cases) | set(go_cases)):
        if name not in py_cases or name not in go_cases:
            problems.append(f"case {name}: missing on one side")
            continue
        a, b = py_cases[name], go_cases[name]
        if a["status"] != b["status"]:
            problems.append(
                f"{name}: status py={a['status']} go={b['status']}")
            continue
        for field in ("body", "derived"):
            if norm(a.get(field)) != norm(b.get(field)):
                problems.append(
                    f"{name}: {field} differs\n  py="
                    f"{json.dumps(a.get(field), ensure_ascii=False, default=str)[:800]}\n  go="
                    f"{json.dumps(b.get(field), ensure_ascii=False, default=str)[:800]}")
    total = len(set(py_cases) & set(go_cases))
    if problems:
        print(f"PARITY FAIL ({len(problems)} problems / {total} cases)")
        for p in problems:
            print(" -", p)
        return 1
    print(f"PARITY OK: {total}/{total} cases equal")
    return 0


if __name__ == "__main__":
    sys.exit(main())
