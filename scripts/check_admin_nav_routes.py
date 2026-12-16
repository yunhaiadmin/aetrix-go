#!/usr/bin/env python3
"""管理端导航契约检查：侧栏/标签条入口与 router 声明必须 1:1 对得上。

起因：管理端导航真源（`admin_frontend/src/composables/adminNav.ts`）决定侧栏五个
中心与页内标签条的全部入口，路由声明在 `admin_frontend/src/router/index.ts`。
这两份清单以前各改各的：

  - 删了页面却忘了删导航项 → 入口点进去落到 catch-all，回到总览（看起来「点了没反应」）；
  - 加了页面忘了加导航项 → 新页面只有知道 URL 的人能进，⌘K 里也搜不到；
  - 复制粘贴导航项时复制出两个同 path、同 tab 的入口 → 标签条里出现两个一样的按钮，
    高亮互相抢。

类型检查看不出这些：`path` 就是字符串，写错一个字母也照样通过。所以只能在这里
用文本契约兜住。

检查规则：
  1. 每个导航项的 path 必须是 router 里声明过的路由（标签条注释里承诺「路径一律不变」）；
  2. 带跳转目标（`to`）的入口，`to` 的 path 部分也必须是已声明路由；带 `tab` 的入口
     `to` 必须带 `?tab=<tab>`，且指向自己的 path（宿主页标签的写法）；
  3. 同一 (path, tab) 只许出现一次；同一 path 最多一个不带 tab 的入口；
  4. 每个管理端页面路由都必须有导航入口；不是页面的路由（登录 / 初始化 / 纯跳转 /
     通配）逐条在 ALLOWLIST 里写明理由，新增豁免要在这里补一行。

用法：python3 scripts/check_admin_nav_routes.py
在 CI 里由 `scripts/check_frontend_routes.py`（「路由契约检查」步骤）同名调用——
该步骤已经在两个前端的 CI job 里，不用另加 workflow step。
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
NAV_FILE = ROOT / "admin_frontend" / "src" / "composables" / "adminNav.ts"
ROUTER_FILE = ROOT / "admin_frontend" / "src" / "router" / "index.ts"

# 不是「管理端页面」的路由：没有导航入口是应该的。路径 → 理由（新豁免必须写明）。
ROUTE_ALLOWLIST: dict[str, str] = {
    "/login": "管理员登录页（未登录时的哨兵路由，不进导航）",
    "/setup": "首次运行向导（setup_completed 决定可不可见，不进导航）",
    "/audit": "旧地址跳转：redirect 到 /logs?tab=audit，导航里以「双盘审计」标签入口出现",
    "/sample-hash-progress": "旧地址跳转：redirect 到 /tasks",
    "/health-board": "旧地址跳转：redirect 到 /health",
}

failures: list[str] = []
checks = 0


def strip_comments(src: str) -> str:
    """去掉 // 行注释，避免注释里的示例路径被当成声明。"""
    return "\n".join(re.sub(r"//.*$", "", line) for line in src.splitlines())


def nav_items(src: str) -> list[dict[str, str | None]]:
    """解析导航真源里的全部入口。每个入口在真源里写成一行对象字面量。

    2026-12-16 菜单归并后真源是「中心 → 工作台 → 入口」三层：入口字面量
    写在 HUB_DEFS 里，ADMIN_HUBS 是摊平派生。解析起点跟字面量走。
    """
    start = src.find("const HUB_DEFS")
    if start < 0:
        start = src.find("export const ADMIN_HUBS")
    if start < 0:
        failures.append(f"{NAV_FILE.relative_to(ROOT)}: 找不到 HUB_DEFS / ADMIN_HUBS 声明（导航真源结构变了）")
        return []
    items: list[dict[str, str | None]] = []
    # 入口对象：{ path: '...', label: '...', icon: ..., to?: '...', tab?: '...' }
    for m in re.finditer(r"\{[^{}]*?\bpath:\s*'([^']+)'[^{}]*\}", src[start:]):
        body = m.group(0)
        items.append(
            {
                "path": m.group(1),
                "label": (re.search(r"\blabel:\s*'([^']*)'", body) or [None, ""])[1],
                "to": (re.search(r"\bto:\s*'([^']+)'", body) or [None, None])[1],
                "tab": (re.search(r"\btab:\s*'([^']+)'", body) or [None, None])[1],
            }
        )
    return items


def router_paths(src: str) -> set[str]:
    """router/index.ts 里 Layout children 下声明的全部页面路径（统一成 /x 形态）。

    redirect 对象里的 path 是跳转目标，不是路由，先整段去掉再解析。
    """
    src = strip_comments(src)
    src = re.sub(r"redirect:\s*\{[^{}]*\}", "", src)
    start = src.find("children: [")
    if start < 0:
        failures.append(f"{ROUTER_FILE.relative_to(ROOT)}: 找不到 Layout 的 children 数组（路由表结构变了）")
        return set()
    i = src.index("[", start)
    depth = 0
    end = -1
    for j in range(i, len(src)):
        if src[j] == "[":
            depth += 1
        elif src[j] == "]":
            depth -= 1
            if depth == 0:
                end = j
                break
    if end < 0:
        failures.append(f"{ROUTER_FILE.relative_to(ROOT)}: children 数组没有闭合")
        return set()

    paths: set[str] = set()
    for raw in re.findall(r"\bpath:\s*'([^']*)'", src[i:end]):
        if raw.startswith("/"):
            paths.add(raw)
        elif raw == "":
            paths.add("/")
        else:
            paths.add(f"/{raw}")
    return paths


def main() -> int:
    global checks
    for f in (NAV_FILE, ROUTER_FILE):
        if not f.exists():
            print(f"❌ 找不到 {f.relative_to(ROOT)}")
            return 1

    nav_src = NAV_FILE.read_text(encoding="utf-8")
    router_src = ROUTER_FILE.read_text(encoding="utf-8")

    items = nav_items(nav_src)
    routes = router_paths(router_src)
    if not items or not routes:
        # 结构解析失败的原因已写进 failures
        for msg in failures:
            print(f"   - {msg}")
        return 1

    seen: dict[tuple[str, str], int] = {}
    plain_seen: dict[str, int] = {}
    for idx, item in enumerate(items, start=1):
        checks += 1
        path = item["path"] or ""
        label = item["label"] or ""
        to = item["to"]
        tab = item["tab"]

        if not path.startswith("/"):
            failures.append(f"导航第 {idx} 项（{label or '无名称'}）path='{path}' 不是绝对路径")
            continue
        if not label:
            failures.append(f"导航项 path='{path}' 没有 label（标签条会渲染成空气泡）")
        if path not in routes:
            failures.append(f"导航项「{label}」指向 '{path}'，但 router 里没有声明这个路由")
            continue

        if to:
            target = to.split("?", 1)[0].split("#", 1)[0]
            checks += 1
            if target not in routes:
                failures.append(f"导航项「{label}」的 to='{to}'，但 router 里没有声明 '{target}'")
            if target != path:
                failures.append(
                    f"导航项「{label}」的 to='{to}' 与自身 path='{path}' 不一致（宿主页标签必须落在自己这一页）"
                )
            if tab and f"tab={tab}" not in to:
                failures.append(f"导航项「{label}」标了 tab='{tab}'，但 to='{to}' 里没有 tab={tab}")
        elif tab:
            failures.append(f"导航项「{label}」只写了 tab='{tab}' 没写 to（标签条的跳转目标无从计算）")

        key = (path, tab or "")
        if key in seen:
            failures.append(
                f"导航项「{label}」与第 {seen[key]} 项重复：path='{path}'"
                + (f" tab='{tab}'" if tab else "")
                + "（标签条里会出现两个一样的入口）"
            )
        seen[key] = idx

        if not tab:
            if path in plain_seen:
                failures.append(
                    f"导航项「{label}」与第 {plain_seen[path]} 项重复：path='{path}' 有两个不带 tab 的入口"
                )
            plain_seen[path] = idx

    # 反向：每个页面路由都要有入口，否则「加页面忘了加入口」
    for route in sorted(routes):
        checks += 1
        if route in ROUTE_ALLOWLIST:
            continue
        if route not in plain_seen:
            failures.append(
                f"路由 '{route}' 没有任何导航入口（侧栏与标签条都进不去；"
                f"如果它不是管理页面，请在 ROUTE_ALLOWLIST 写明理由）"
            )

    print("=" * 60)
    if failures:
        print(f"❌ 管理端导航契约检查失败（检查了 {checks} 处，{len(items)} 个入口 / {len(routes)} 条路由）")
        for item in failures:
            print(f"   - {item}")
        return 1

    print(
        f"✅ 管理端导航契约检查通过（{len(items)} 个入口 ↔ {len(routes)} 条路由一一对齐，"
        f"{checks} 处断言）"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
