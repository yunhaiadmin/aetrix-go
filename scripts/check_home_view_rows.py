#!/usr/bin/env python3
"""片库首页逐库行全量契约检查：Views 有多少库就出多少行，不许再截断。

事故史：
  - 2026-12-04（用户点名「首页媒体库没有显示完全」）：生产 15 个库全部
    启用，但 StreamHomeView.vue 三条路径各自把 Views 列表 `.slice(0, 8)`
    截到 8 行——实时加载（load 的 views 腿）、整腿重试（retryViews）、
    缓存秒画（paintFromCache）——后 7 个库（动画电影、演唱会、影库、
    高分电影、热门剧集等）永远上不了首页。数据层（emby_libraries /
    home sections）查实完整，截断纯在前端，且三处口径一致地错，
    改一处漏两处就会出现「冷启动 8 行、缓存画 15 行」之类的撕裂。

复发机制：行数上限是「首屏性能」的默认加法，单看某一处像是无害的
防御性截断；三条路径（实时/重试/缓存）各存一份，审查时极易只改一处。
只有 CI 里的硬断言能把三处一起钉死。

检查规则（对象是源码，先剥块注释与模板注释再查，注释里提及不算违规）：
  1. StreamHomeView.vue 内不许出现对 views 的任何 `.slice(...)` 截断
     （`views.slice(`、`d.views.slice(`、`(views || []).slice(`、
     `viewList = ....slice(` 任一形态）；
  2. 不许出现 `.slice(0, 8)`（当年的硬上限指纹；本文件其余 slice
     口径是题材 2 / Hero 5 / 分区行内 14，都不是 8）；
  3. 三条路径的全量接线必须在：load 与 retryViews 的
     `const viewList = views || []`（至少两处）、paintFromCache 的
     `d.views.map(`——防止有人把整条路径删掉来「绕过」规则 1/2。

用法：python3 scripts/check_home_view_rows.py
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
HOME_VIEW = ROOT / "user_frontend" / "src" / "views" / "panel" / "StreamHomeView.vue"

CSS_COMMENT_RE = re.compile(r"/\*.*?\*/", re.S)
TEMPLATE_COMMENT_RE = re.compile(r"<!--.*?-->", re.S)

failures: list[str] = []
checks = 0


def strip_comments(text: str) -> str:
    text = TEMPLATE_COMMENT_RE.sub("", text)
    return CSS_COMMENT_RE.sub("", text)


def expect_absent_re(src: str, pattern: str, label: str) -> None:
    global checks
    checks += 1
    for m in re.finditer(pattern, src):
        line = src[: m.start()].count("\n") + 1
        failures.append(f"{label}: 第 {line} 行又出现截断 '{m.group(0)}'")


def main() -> int:
    global checks
    checks += 1
    if not HOME_VIEW.exists():
        failures.append(f"文件不存在（{HOME_VIEW.relative_to(ROOT)}），契约对象缺失")
        src = ""
    else:
        src = strip_comments(HOME_VIEW.read_text(encoding="utf-8"))

    if src:
        # 规则 1：views 不许被 slice（任何上限数字都算）
        expect_absent_re(src, r"\(views\s*\|\|\s*\[\]\)\s*\.slice\s*\(", "views 全量")
        expect_absent_re(src, r"\bviews\s*\.slice\s*\(", "views 全量")
        expect_absent_re(src, r"\bd\.views\s*\.slice\s*\(", "views 全量")
        expect_absent_re(src, r"viewList\s*=[^\n]*\.slice\s*\(", "views 全量")
        # 规则 2：当年的硬上限指纹
        expect_absent_re(src, r"\.slice\s*\(\s*0\s*,\s*8\s*\)", "行数硬上限")
        # 规则 3：三条路径的全量接线必须在
        checks += 1
        n_view_list = len(re.findall(r"const viewList = views \|\| \[\]", src))
        if n_view_list < 2:
            failures.append(
                f"全量接线: `const viewList = views || []` 只找到 {n_view_list} 处"
                "（load 与 retryViews 应各一处），路径可能被改形或删失"
            )
        checks += 1
        if "d.views.map(" not in src:
            failures.append("全量接线: paintFromCache 缺少 `d.views.map(`，缓存秒画路径可能被改形或删失")

    print("=" * 60)
    if failures:
        print(f"❌ 片库首页逐库行全量契约检查失败（检查了 {checks} 项）")
        for item in failures:
            print(f"   - {item}")
        return 1

    print(f"✅ 片库首页逐库行全量契约检查通过（{checks} 项：views 零截断＋三路径全量接线）")
    return 0


if __name__ == "__main__":
    sys.exit(main())
