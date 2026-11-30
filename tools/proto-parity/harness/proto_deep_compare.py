"""S1 深比对：EMBY_PUBLIC_URL 未设时 System/Info 的 LocalAddress /
WanAddress 只差各自监听的 host:port（与第 2 步 DirectPlayUrl 的
归一化口径一致）——把两边各自的 base 归一化为占位后逐字段深比。

用法：proto_deep_compare.py <py_base> <go_base>
"""
import json
import sys
import urllib.request

TOKEN = "proto-token-user"


def get(base, path, token=None):
    req = urllib.request.Request(base + path)
    if token:
        req.add_header("X-Emby-Token", token)
    with urllib.request.urlopen(req) as resp:
        return resp.status, json.loads(resp.read().decode())


def main():
    py_base, go_base = sys.argv[1], sys.argv[2]
    failures = 0

    for path in ("/emby/System/Info", "/System/Info/Public"):
        ps, pj = get(py_base, path)
        gs, gj = get(go_base, path)
        for doc, base in ((pj, py_base), (gj, go_base)):
            for key in ("LocalAddress", "WanAddress"):
                if doc.get(key, "").startswith(base):
                    doc[key] = "<BASE>" + doc[key][len(base):]
        if ps != gs or pj != gj:
            failures += 1
            print(f"DIFF {path}: py={ps} {pj} go={gs} {gj}")
        else:
            print(f"OK   {path} (host 归一化后逐字段全等)")

    # /Users 列表：Python 无 ORDER BY，两边同库同计划通常同序；
    # 这里按 Id 排序后比，顺序差异单独报告不算失败。
    ps, pj = get(py_base, "/Users", token="proto-token-admin")
    gs, gj = get(go_base, "/Users", token="proto-token-admin")
    if [u["Id"] for u in pj] != [u["Id"] for u in gj]:
        print("NOTE /Users 两边行序不同（Python 无 ORDER BY，既有口径）:",
              [u["Id"] for u in pj], "vs", [u["Id"] for u in gj])
    pj_sorted = sorted(pj, key=lambda u: u["Id"])
    gj_sorted = sorted(gj, key=lambda u: u["Id"])
    if ps != gs or pj_sorted != gj_sorted:
        failures += 1
        print(f"DIFF /Users sorted: py={ps} go={gs}")
    else:
        print("OK   /Users (按 Id 排序后逐字段全等)")

    print("FAILURES:", failures)
    sys.exit(1 if failures else 0)


if __name__ == "__main__":
    main()
