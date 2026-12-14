#!/usr/bin/env python3
"""总览就地批处理防复发契约检查（#358 深审 P2 六项）。

事故史（2026-12-14 深审 #358）：
  1. 确认类动作的防重锁在确认框之后才上：连点叠两个确认框，逐个确认
     对同一行发两次处置（后端工单关单还会重复通知用户）。
  2. 处理中能关抽屉，closeFlow 把 busy 锁一起清掉，重开后与在飞请求
     并发处置同一行。
  3. busy 期间点其他行：确认框弹完、确认后静默无事（withFlowBusy
     直接 return），用户以为处理了。
  4. 四类待办只取前 20 条，处理完显示「本分类已清空」，与右列真实
     计数（>20）自相矛盾——假清空。
  5. 求片列表不传 status_filter，后端 LIMIT 200 全量拉回前端过滤，
     pending 会被已处理行挤出 200 窗口。
  6. 放映带无轮询是快照却叫「实时」，场数取 now_playing.length，
     后端 LIMIT 10 截断后 >10 场少报。

检查规则（对象是源码，先剥注释再查，注释里提及不算数）：
  1. 每个带确认框的处置函数里，withFlowBusy 必须出现在
     ElMessageBox.confirm/prompt 之前（锁在点击时上，不在确认后）；
  2. closeFlow 必须有 flowBusy 守卫（busy 期间禁关）；
  3. withFlowBusy 的 busy 分支必须给用户提示（ElMessage），不许静默；
  4. 必须有加载下一批（loadMoreFlow）且页脚剩余数走 flowRemaining
     真实口径，不许只按已加载行数报「已清空」；
  5. 求片拉取必须传 status_filter: 'pending'，且不许前端再按
     status === 'pending' 过滤全量列表；
  6. 放映带必须有克制轮询（setInterval + document.hidden 跳过 +
     fetchNowPlaying 轻量接口），场数必须走 now_playing_total，
     不许再用 now_playing.length 当场数。

用法：python3 scripts/check_dashboard_flow_guards.py
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DASH = ROOT / "admin_frontend" / "src" / "views" / "Dashboard.vue"

BLOCK_COMMENT_RE = re.compile(r"/\*.*?\*/", re.S)
TEMPLATE_COMMENT_RE = re.compile(r"<!--.*?-->", re.S)
LINE_COMMENT_RE = re.compile(r"(?m)^\s*//.*$")

failures: list[str] = []
checks = 0


def strip_comments(text: str) -> str:
    text = TEMPLATE_COMMENT_RE.sub("", text)
    text = BLOCK_COMMENT_RE.sub("", text)
    return LINE_COMMENT_RE.sub("", text)


def expect(cond: bool, label: str) -> None:
    global checks
    checks += 1
    if not cond:
        failures.append(label)


def func_body(src: str, name: str) -> str:
    """取 async function name(...) { ... } 的函数体（按花括号配平）。"""
    m = re.search(r"(?:async\s+)?function\s+" + re.escape(name) + r"\s*\(", src)
    if not m:
        return ""
    i = src.find("{", m.end())
    if i < 0:
        return ""
    depth = 0
    for j in range(i, len(src)):
        if src[j] == "{":
            depth += 1
        elif src[j] == "}":
            depth -= 1
            if depth == 0:
                return src[i : j + 1]
    return src[i:]


def main() -> int:
    src = strip_comments(DASH.read_text(encoding="utf-8"))

    # 1. 确认类处置：锁必须在确认框之前
    for fn in (
        "flowCloseTicket",
        "flowRejectSeek",
        "flowMarkPaid",
        "flowCloseOrder",
        "flowIgnoreIdentify",
        "flowRerunIdentify",
    ):
        body = func_body(src, fn)
        expect(bool(body), f"{fn} 不存在（处置函数被删？）")
        if not body:
            continue
        lock_at = body.find("withFlowBusy")
        box_at = min(
            [p for p in (body.find("ElMessageBox.confirm"), body.find("ElMessageBox.prompt")) if p >= 0],
            default=-1,
        )
        expect(
            lock_at >= 0 and box_at >= 0 and lock_at < box_at,
            f"{fn} 防重锁不在确认框之前（连点会叠确认框、重复处置）",
        )

    # 2. busy 期间禁关抽屉
    close_body = func_body(src, "closeFlow")
    expect(
        "if (flowBusy" in close_body,
        "closeFlow 无 flowBusy 守卫（处理中可关抽屉清锁）",
    )

    # 3. busy 期间点其他行必须有提示
    busy_body = func_body(src, "withFlowBusy")
    expect(
        "ElMessage" in busy_body,
        "withFlowBusy busy 分支静默 return（确认完无事发生，用户被误导）",
    )

    # 4. 加载下一批 + 真实剩余口径
    expect("loadMoreFlow" in src, "无 loadMoreFlow（>20 条处理完假清空）")
    expect("flowRemaining" in src, "页脚剩余数未走 flowRemaining 真实口径")

    # 5. 求片传 status_filter，不许前端全量过滤
    expect(
        re.search(r"fetchMediaSeeks\(\{[^}]*status_filter:\s*'pending'", src) is not None,
        "求片拉取未传 status_filter: 'pending'",
    )
    expect(
        ".filter((s) => s.status === 'pending')" not in src,
        "求片仍在前端过滤全量列表（pending 会被后端 200 窗口挤出）",
    )

    # 6. 放映带轮询 + 场数真实口径
    expect("fetchNowPlaying" in src, "放映带未走轻量轮询接口 fetchNowPlaying（快照冒充实时）")
    expect("setInterval" in src, "放映带无轮询定时器")
    expect("document.hidden" in src, "放映带轮询未在页面不可见时跳过")
    expect("now_playing_total" in src, "放映带场数未走 now_playing_total（LIMIT 10 少报）")
    expect(
        "now_playing.length" not in src,
        "仍用 now_playing.length 当场数（后端 LIMIT 10 截断少报）",
    )

    if failures:
        print(f"check_dashboard_flow_guards: {len(failures)} 项不通过（共 {checks} 项）")
        for f in failures:
            print(f"  - {f}")
        return 1
    print(f"check_dashboard_flow_guards: {checks} 项全过")
    return 0


if __name__ == "__main__":
    sys.exit(main())
