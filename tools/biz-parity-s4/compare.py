"""S4 对拍结果比对：两份 driver 结果 JSON 深比（状态码 +
body + derived）。归一化：ISO 时间戳与 epoch 浮点时间戳 → <ts>；
web 会话 id（随机 hex）→ web:<sid>；数字 int/float 形态等价。
driver 侧已 scrub 掉 JWT/哈希/随机码等不可比值。

用法：python compare.py result-py.json result-go.json
退出码 0 = 全等。
"""
import json
import re
import sys

TS_RE = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?$")
WEB_SID_RE = re.compile(r"^web:[0-9a-f]{32}$")


TOKEN_RE = re.compile(r"(tg-login\?token=)[A-Za-z0-9_\-\.]+")

def norm(v):
    if isinstance(v, str):
        if "tg-login?token=" in v:
            return TOKEN_RE.sub(r"\1<tok>", v)
        if TS_RE.match(v):
            return "<ts>"
        if WEB_SID_RE.match(v):
            # 会话 id 为服务端随机生成（web:<32位hex>），双侧必然
            # 不同；driver 用列表返回的 id 续调 lock/rename，功能
            # 一致性已由调用成功本身验证，此处只比形状。
            return "web:<sid>"
        return v
    if isinstance(v, bool):
        return v
    if isinstance(v, float) and abs(v) >= 1e9:
        # epoch 秒级浮点时间戳（wt 状态 ts 等）：双侧执行间隔
        # 必然不同，与 ISO 串同口径归一。
        return "<ts>"
    if isinstance(v, (int, float)):
        return float(v)
    if isinstance(v, list):
        return [norm(x) for x in v]
    if isinstance(v, dict):
        return {k: norm(x) for k, x in v.items()}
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
                    f"{json.dumps(a.get(field), ensure_ascii=False, default=str)[:600]}\n  go="
                    f"{json.dumps(b.get(field), ensure_ascii=False, default=str)[:600]}")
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
