"""定位两个 result 文件中指定 case 的首个 JSON 差异路径。"""
import json
import sys

sys.path.insert(0, "tools/biz-parity-s5a")
from compare import norm  # noqa: E402


def walk(a, b, path):
    if type(a) is not type(b) and not (
            isinstance(a, (int, float)) and isinstance(b, (int, float))
            and not isinstance(a, bool) and not isinstance(b, bool)):
        return f"{path}: type py={type(a).__name__} go={type(b).__name__} py={a!r:.200} go={b!r:.200}"
    if isinstance(a, dict):
        for k in list(a) + [k for k in b if k not in a]:
            if k not in a:
                return f"{path}.{k}: only in go: {b[k]!r:.200}"
            if k not in b:
                return f"{path}.{k}: only in py: {a[k]!r:.200}"
            r = walk(a[k], b[k], f"{path}.{k}")
            if r:
                return r
        return ""
    if isinstance(a, list):
        if len(a) != len(b):
            return f"{path}: len py={len(a)} go={len(b)}"
        for i, (x, y) in enumerate(zip(a, b)):
            r = walk(x, y, f"{path}[{i}]")
            if r:
                return r
        return ""
    if a != b:
        return f"{path}: py={a!r:.300} go={b!r:.300}"
    return ""


def main():
    py = {c["name"]: c for c in
          json.load(open(sys.argv[1]))["cases"]}
    go = {c["name"]: c for c in
          json.load(open(sys.argv[2]))["cases"]}
    for name in sys.argv[3:]:
        a, b = py[name], go[name]
        if a["status"] != b["status"]:
            print(f"{name}: status py={a['status']} go={b['status']}")
            print("  py body:", json.dumps(a.get("body"),
                  ensure_ascii=False, default=str)[:300])
            print("  go body:", json.dumps(b.get("body"),
                  ensure_ascii=False, default=str)[:300])
            continue
        for field in ("body", "derived"):
            r = walk(norm(a.get(field)), norm(b.get(field)), field)
            if r:
                print(f"{name}: {r}")
                break
        else:
            print(f"{name}: equal after norm")


if __name__ == "__main__":
    main()
