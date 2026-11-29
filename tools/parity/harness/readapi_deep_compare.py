"""详情端点深比对：把各自 base URL 归一化后逐字段比对。"""
import json
import urllib.request

TOK = {"X-Emby-Token": "parity-token-a"}
GUIDS = [
    "2b6f98ddcd09b8a473256990ce88293a",  # M1
    "1cb44dd18391012e23d8c553b2a33d7e",  # M3
    "97661154a5d5ce589e934823f80a318c",  # EP1
    "520644832bebd18d24ca0a5883864871",  # S1 详情
]


def fetch(base, path):
    req = urllib.request.Request(base + path, headers=TOK)
    with urllib.request.urlopen(req) as resp:
        return json.loads(resp.read().decode())


def norm(obj, base):
    if isinstance(obj, str):
        return obj.replace(base, "http://BASE")
    if isinstance(obj, list):
        return [norm(x, base) for x in obj]
    if isinstance(obj, dict):
        return {k: norm(v, base) for k, v in obj.items()}
    return obj


def diff(a, b, path=""):
    out = []
    if type(a) is not type(b):
        if isinstance(a, (int, float)) and isinstance(b, (int, float)):
            if float(a) != float(b):
                out.append(f"{path}: {a!r} != {b!r}")
            return out
        return [f"{path}: type {type(a).__name__} vs {type(b).__name__} ({a!r} vs {b!r})"]
    if isinstance(a, dict):
        for k in sorted(set(a) | set(b)):
            if k not in a:
                out.append(f"{path}.{k}: only in GO ({b[k]!r})")
            elif k not in b:
                out.append(f"{path}.{k}: only in PY ({a[k]!r})")
            else:
                out += diff(a[k], b[k], f"{path}.{k}")
    elif isinstance(a, list):
        if len(a) != len(b):
            out.append(f"{path}: len {len(a)} vs {len(b)}")
        for i, (x, y) in enumerate(zip(a, b)):
            out += diff(x, y, f"{path}[{i}]")
    elif a != b:
        out.append(f"{path}: {a!r} != {b!r}")
    return out


fails = 0
for g in GUIDS:
    py = norm(fetch("http://127.0.0.1:18090", f"/emby/Items/{g}"), "http://127.0.0.1:18090")
    go = norm(fetch("http://127.0.0.1:18082", f"/emby/Items/{g}"), "http://127.0.0.1:18082")
    ds = diff(py, go)
    if ds:
        fails += 1
        print(f"DIFF {g}:")
        for d in ds:
            print("  ", d)
    else:
        print(f"EQUAL {g}")
print("deep-compare fails:", fails)
