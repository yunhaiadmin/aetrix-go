#!/usr/bin/env python3
"""前端首屏体积预算守卫：首屏 JS/CSS 与最大单 chunk 超预算直接失败。

起因：
  - 2026-12-26 前端大梳理（PR #473 / #474）把用户端首屏 JS+CSS 压到 283,085 B、
    管理端 /admin/login 首屏压到 428,281 B（gzip 分别 −14% / −61%）；但 scripts/
    里的 12 个 check_* 没有包体检查，这份成果没有任何 CI 守卫——以后谁再写一条
    `import ElementPlus from 'element-plus'` 把全量库塞回首屏，构建成功、类型检查
    也通过，线上用户直接多下几百 KB，CI 不会红（M-9 就是这样复发过一次）。

统计口径（直接读 `vite build` 产出的 dist，不做估算）：
  - 首屏 JS  = dist/index.html 中 `<script type="module" src>` 与
    `<link rel="modulepreload" href>` 指向的 JS 字节数之和（浏览器首屏必下）；
  - 首屏 CSS = dist/index.html 中 `<link rel="stylesheet" href>` 指向的 CSS
    字节数之和（渲染阻塞）；
  - 最大单 chunk = dist/assets 下体积最大的单个 JS / CSS 文件（含懒加载块，
    防止把巨型单文件从首屏挪进懒路由就当优化——用户点进去还是要下）。
    例外：经登记的「超大懒加载引擎块」（LAZY_CHUNK_BUDGETS，用户端 L1 无损
    remux 的 media-remux-*.js = mediabunny，以及 Phase 2 按需音频 WASM 解码
    扩展 media-audio-ac3-*.js / media-audio-dts-*.js / media-audio-truehd-*.js；
    四者均为动态 import 分包，灰度开关关 / 普通 AAC/MP4 播放时零加载）不进
    通用「最大单 JS」，各自另有独立基线与上限；首屏 JS/CSS 上限绝不放宽。

阈值：以 2026-12-29 main `3c6bf4f7`（step158）本地真实构建产物体积为基线，
预留约 10~15% 余量并取整到 5,000 B 档，正常迭代不误报，又能拦住量级回归
（本脚本由 #507 新增、此前未接 CI；接线时按现值把余量从 15~20% 收紧到此档）：

  目标               首屏 JS 基线 / 上限      首屏 CSS 基线 / 上限
  user_frontend       204,439 → 230,000        78,835 →  90,000
  admin_frontend      210,526 → 235,000       217,755 → 245,000
  目标               最大单 JS 基线 / 上限    最大单 CSS 基线 / 上限
  user_frontend       112,924 → 125,000        78,835 →  90,000
  admin_frontend      149,121 → 170,000       217,755 → 245,000

用法（必须在目标前端完成 `npm run build` 之后运行）：
  python3 scripts/check_frontend_bundle_budget.py
  python3 scripts/check_frontend_bundle_budget.py --frontend user_frontend
  python3 scripts/check_frontend_bundle_budget.py --frontend admin_frontend
退出码：0 = 全部在上限内；1 = 有指标超预算 / dist 缺失 / 入口资源解析不到。
"""

from __future__ import annotations

import argparse
import re
import sys
from dataclasses import dataclass
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent


@dataclass(frozen=True)
class Budget:
    # 2026-12-29 step158 实测基线（字节）
    baseline_first_screen_js: int
    baseline_first_screen_css: int
    baseline_max_single_js: int
    baseline_max_single_css: int
    # 上限（约 baseline + 10~15%，取整到 5,000 B 档）
    first_screen_js: int
    first_screen_css: int
    max_single_js: int
    max_single_css: int


BUDGETS: dict[str, Budget] = {
    "user_frontend": Budget(
        baseline_first_screen_js=204_439,
        baseline_first_screen_css=78_835,
        baseline_max_single_js=112_924,
        baseline_max_single_css=78_835,
        first_screen_js=230_000,
        first_screen_css=90_000,
        max_single_js=125_000,
        max_single_css=90_000,
    ),
    "admin_frontend": Budget(
        baseline_first_screen_js=210_526,
        baseline_first_screen_css=217_755,
        baseline_max_single_js=149_121,
        baseline_max_single_css=217_755,
        first_screen_js=235_000,
        first_screen_css=245_000,
        max_single_js=170_000,
        max_single_css=245_000,
    ),
}

# 超大懒加载引擎块单列预算：{前端: {文件名前缀: (显示标签, 基线字节, 上限字节)}}。
# media-remux-*.js = mediabunny（MPL-2.0）独立懒加载分包：vite.config.ts 的
# media-remux 手动分包 + mseRemuxPlayer 的严格动态 import，开关关时零加载。
# media-audio-ac3/dts/truehd-*.js = Phase 2 官方音频 WASM 解码扩展（均 MPL-2.0：
# @mediabunny/ac3|dts|truehd）各自独立懒加载分包：只在 L1 remux 选中该片且碰到
# 浏览器 MSE 解不了的对应音轨（ac3/eac3、dts、truehd）时才由 audioWasmDecoders
# 动态 import，普通 AAC/MP4 与开关关时零加载。基线为 2026-12-29 本地真实构建
# 实测字节数，上限按 ~+10% 取整到 5,000 B 档，只防异常膨胀、绝不放宽首屏。
LAZY_CHUNK_BUDGETS: dict[str, dict[str, tuple[str, int, int]]] = {
    "user_frontend": {
        "media-remux-": ("懒加载remux", 828_470, 900_000),
        "media-audio-ac3-": ("懒加载ac3", 1_178_345, 1_300_000),
        "media-audio-dts-": ("懒加载dts", 1_655_952, 1_825_000),
        "media-audio-truehd-": ("懒加载truehd", 735_790, 810_000),
    },
}

# index.html 里的资源引用：src="..." / href="..."（含 base=/admin/ 前缀）
REF_RE = re.compile(r"""(?:src|href)=["']([^"']+)["']""")
ASSETS_MARKER = "/assets/"

failures: list[str] = []
checks = 0


def resolve_asset(dist: Path, ref: str) -> Path | None:
    """把 index.html 里的 /assets/... 或 /admin/assets/... 解析为 dist 下的文件。"""
    clean = ref.split("?", 1)[0].split("#", 1)[0]
    idx = clean.find(ASSETS_MARKER)
    if idx < 0:
        return None
    candidate = dist / clean[idx + 1 :]
    return candidate if candidate.is_file() else None


def check_frontend(name: str, budget: Budget) -> None:
    global checks
    dist = ROOT / name / "dist"
    index_html = dist / "index.html"
    print(f"首屏体积预算检查 · {name}")
    if not index_html.is_file():
        failures.append(
            f"{name}: 未找到 dist/index.html（{index_html.relative_to(ROOT)}），"
            f"请先在 {name} 目录执行 npm run build 再跑本检查"
        )
        print(f"  ❌ 未找到 dist/index.html（先在 {name} 执行 npm run build）")
        return

    html = index_html.read_text(encoding="utf-8")

    # index.html 只认带 .js/.css 的资源引用；图标/字体/manifest 不算首屏包体。
    first_screen_js_files: list[tuple[Path, int]] = []
    first_screen_css_files: list[tuple[Path, int]] = []
    for ref in REF_RE.findall(html):
        clean = ref.split("?", 1)[0].split("#", 1)[0]
        if clean.endswith((".js", ".mjs")):
            target = first_screen_js_files
        elif clean.endswith(".css"):
            target = first_screen_css_files
        else:
            continue
        path = resolve_asset(dist, ref)
        if path is None:
            failures.append(f"{name}: index.html 引用的首屏资源在 dist 中不存在：{ref}")
            continue
        target.append((path, path.stat().st_size))

    assets_dir = dist / "assets"
    all_js = sorted(assets_dir.rglob("*.js"), key=lambda p: p.stat().st_size, reverse=True) if assets_dir.is_dir() else []
    all_mjs = sorted(assets_dir.rglob("*.mjs"), key=lambda p: p.stat().st_size, reverse=True) if assets_dir.is_dir() else []
    all_css = sorted(assets_dir.rglob("*.css"), key=lambda p: p.stat().st_size, reverse=True) if assets_dir.is_dir() else []
    all_js = sorted([*all_js, *all_mjs], key=lambda p: p.stat().st_size, reverse=True)

    exempt_prefixes = LAZY_CHUNK_BUDGETS.get(name, {})

    def is_exempt_js(path: Path) -> bool:
        return any(path.name.startswith(prefix) for prefix in exempt_prefixes)

    regular_js = [p for p in all_js if not is_exempt_js(p)]
    first_screen_js = sum(size for _, size in first_screen_js_files)
    first_screen_css = sum(size for _, size in first_screen_css_files)
    max_single_js_file = regular_js[0] if regular_js else None
    max_single_css_file = all_css[0] if all_css else None
    max_single_js = max_single_js_file.stat().st_size if max_single_js_file else 0
    max_single_css = max_single_css_file.stat().st_size if max_single_css_file else 0

    if not first_screen_js_files:
        failures.append(f"{name}: index.html 中没有解析到首屏 JS（script/modulepreload）——入口结构变了？")
    if not first_screen_css_files:
        failures.append(f"{name}: index.html 中没有解析到首屏 CSS（stylesheet）——入口结构变了？")
    if max_single_js_file is None:
        failures.append(f"{name}: dist/assets 下没有 JS 产物")

    def report(label: str, actual: int, limit: int, baseline: int, detail: str = "") -> None:
        global checks
        checks += 1
        headroom = (limit / baseline - 1) * 100 if baseline else 0
        ok = actual <= limit
        # 超限时给出实际/上限溢出量；未超限显示相对基线的变化，便于看趋势。
        if ok:
            delta = (actual / baseline - 1) * 100 if baseline else 0
            tail = f"（基线 {baseline:,} B，较基线 {delta:+.1f}%，预算余量 +{headroom:.1f}%）"
            mark = "✅"
        else:
            over = actual - limit
            tail = f"（基线 {baseline:,} B，超上限 {over:,} B，预算余量 +{headroom:.1f}%）"
            mark = "❌"
        line = f"  {label:<12} {actual:>10,} B / 上限 {limit:>10,} B {mark}{tail}{detail}"
        print(line)
        if not ok:
            failures.append(
                f"{name}: {label} {actual:,} B 超过上限 {limit:,} B（超 {actual - limit:,} B；"
                f"基线 {baseline:,} B）{detail}"
            )

    report("首屏 JS", first_screen_js, budget.first_screen_js, budget.baseline_first_screen_js,
           "  ← " + " + ".join(f"{p.name} {s:,}" for p, s in first_screen_js_files))
    report("首屏 CSS", first_screen_css, budget.first_screen_css, budget.baseline_first_screen_css,
           "  ← " + " + ".join(f"{p.name} {s:,}" for p, s in first_screen_css_files))
    report("最大单 JS", max_single_js, budget.max_single_js, budget.baseline_max_single_js,
           f"  ← {max_single_js_file.name}" if max_single_js_file else "")
    report("最大单 CSS", max_single_css, budget.max_single_css, budget.baseline_max_single_css,
           f"  ← {max_single_css_file.name}" if max_single_css_file else "")

    # 超大懒加载引擎块的独立预算（不进上面的通用最大单 JS；缺文件时不报错，
    # 方便未来下线 mediabunny 后自然移除这条登记）。
    for prefix, (label, baseline, limit) in exempt_prefixes.items():
        matches = [p for p in all_js if p.name.startswith(prefix)]
        if not matches:
            continue
        for p in matches:
            report(label, p.stat().st_size, limit, baseline, f"  ← {p.name}")


def main() -> int:
    parser = argparse.ArgumentParser(description="前端首屏体积预算守卫")
    parser.add_argument(
        "--frontend",
        choices=("user_frontend", "admin_frontend", "all"),
        default="all",
        help="要检查的前端（默认 all，两端 dist 都必须已构建）",
    )
    args = parser.parse_args()

    targets = ("user_frontend", "admin_frontend") if args.frontend == "all" else (args.frontend,)
    for name in targets:
        check_frontend(name, BUDGETS[name])
        print()

    if failures:
        print("\n".join(failures))
        print("❌ 前端首屏体积预算检查失败")
        return 1
    print(f"✅ 前端首屏体积预算检查通过（{checks} 项指标均在预算内）")
    return 0


if __name__ == "__main__":
    sys.exit(main())
