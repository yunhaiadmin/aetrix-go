"""S1 对拍结果比对：两份 driver 结果 JSON 深比。

归一化：ISO 时间戳字符串 → "<ts>"（插件行 installed_at /
工单时间等运行期生成值两侧必然不同数值、只需同形态）；
JSON 对象键序无关（解析后比）；数字 int/float 形态等价
（1 与 1.0 视为相等，Python JSON 常把整数计数渲染为 int、
Go 侧同）。

compare 模式：
- full：状态码 + 体全等
- status_detail_prefix：状态码相等 + 两侧 detail 同为
  「启用验签失败」开头（原因尾文由各自 verify_installed 生成，
  只钉前缀与状态机后果，后果另由快照 status=error 钉住）

用法：python compare.py result-py.json result-go.json [result-py-f.json result-go-f.json]
退出码 0 = 全等。
"""
import json
import re
import sys

TS_RE = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?$")


def norm(v):
    if isinstance(v, str):
        if TS_RE.match(v):
            return "<ts>"
        return v
    if isinstance(v, bool):
        return v
    if isinstance(v, (int, float)):
        return float(v)
    if isinstance(v, list):
        return [norm(x) for x in v]
    if isinstance(v, dict):
        return {k: norm(x) for k, x in v.items()}
    return v


def diff(path, a, b, out):
    if norm(a) != norm(b):
        out.append(f"{path}: py={json.dumps(a, ensure_ascii=False, default=str)[:300]}"
                   f" != go={json.dumps(b, ensure_ascii=False, default=str)[:300]}")


def compare_results(py, go, label, problems):
    py_cases = {c["name"]: c for c in py["cases"]}
    go_cases = {c["name"]: c for c in go["cases"]}
    for name in sorted(set(py_cases) | set(go_cases)):
        if name not in py_cases or name not in go_cases:
            problems.append(f"[{label}] case {name}: missing on one side")
            continue
        a, b = py_cases[name], go_cases[name]
        mode = a.get("compare", "full")
        if mode not in ("dv43_dispatch",) and a["status"] != b["status"]:
            problems.append(f"[{label}] {name}: status py={a['status']} go={b['status']}")
            continue
        if mode == "status_only":
            continue
        if mode == "dv43_dispatch":
            # DV-43：Python 包插件可装载执行、Go 不能。钉死两侧
            # 各自的预期形态。
            if not (a["status"] == 200 and a["body"] == {"hello": "from-live-plugin"}):
                problems.append(f"[{label}] {name}: py expected 200 live payload, got {a['status']} {a['body']!r}")
            if not (b["status"] == 404 and isinstance(b["body"], dict)
                    and b["body"].get("detail") == "插件路由不存在"):
                problems.append(f"[{label}] {name}: go expected 404 插件路由不存在, got {b['status']} {b['body']!r}")
            continue
        if mode == "dv43_detail":
            ab, bb = dict(a["body"] or {}), dict(b["body"] or {})
            if not (ab.get("error_count") == 0 and ab.get("last_error") is None):
                problems.append(f"[{label}] {name}: py error fields {ab.get('error_count')!r}/{ab.get('last_error')!r}")
            gle = bb.get("last_error") or ""
            if not (isinstance(bb.get("error_count"), (int, float)) and bb["error_count"] >= 1
                    and isinstance(gle, str) and gle.startswith("装载失败")):
                problems.append(f"[{label}] {name}: go error fields {bb.get('error_count')!r}/{gle!r}")
            for d in (ab, bb):
                d.pop("error_count", None)
                d.pop("last_error", None)
            diff(f"[{label}] {name}.body(rest)", ab, bb, problems)
            continue
        if mode == "status_detail_prefix":
            da = (a["body"] or {}).get("detail", "") if isinstance(a["body"], dict) else ""
            db = (b["body"] or {}).get("detail", "") if isinstance(b["body"], dict) else ""
            if not (isinstance(da, str) and isinstance(db, str)
                    and da.startswith("启用验签失败") and db.startswith("启用验签失败")):
                problems.append(f"[{label}] {name}: detail prefix py={da!r} go={db!r}")
            continue
        diff(f"[{label}] {name}.body", a["body"], b["body"], problems)
    if py.get("snapshot") is not None or go.get("snapshot") is not None:
        diff(f"[{label}] snapshot", py.get("snapshot"), go.get("snapshot"), problems)


def main():
    args = sys.argv[1:]
    problems = []
    total = 0
    py = json.load(open(args[0]))
    go = json.load(open(args[1]))
    total += len(py["cases"])
    compare_results(py, go, "main", problems)
    if len(args) >= 4:
        pyf = json.load(open(args[2]))
        gof = json.load(open(args[3]))
        total += len(pyf["cases"])
        compare_results(pyf, gof, "phaseF", problems)
    if problems:
        print(f"DIFFS ({len(problems)}):")
        for p in problems:
            print(" -", p)
        sys.exit(1)
    print(f"PARITY OK: {total} cases + snapshots all equal")


if __name__ == "__main__":
    main()
