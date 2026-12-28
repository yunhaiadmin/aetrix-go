#!/usr/bin/env python3
"""前端 chunk 加载失败恢复契约检查：部署换包后旧页空白的兜底不许失效。

事故史：
  - 2026-10-13（#788/#796）：部署把全部 chunk 换了新哈希，用户旧构建懒加载
    旧 chunk → 404 → 页面打不开。初版兜底挂在 router.onError，判定正则只
    覆盖 Chrome/Firefox 的动态 import 失败文案。
  - 2026-11-13（用户 iPhone 实锤）：部署后旧标签页只剩壳、正文空白，兜底
    没触发——iOS Safari 对「chunk 已删、服务器 try_files 回了 index.html」
    报的是模块 MIME 错误（Failed to load module script: Expected a
    JavaScript module script but the server responded with a MIME type of
    "text/html"），不在原正则内；路由子 chunk 预加载失败不走 router.onError
    （走 vite:preloadError），视图内 defineAsyncComponent 失败则静默渲染空。

恢复实现只许一套：user_frontend/src/utils/chunkRecovery.ts。本检查钉住：
  1. 判定样本集齐全（Chrome 样本、Safari 旧样本、Safari MIME 样本、
     ChunkLoadError、Firefox MIME 样本）＋ sessionStorage 刷新预算键；
  2. 三处接线都在：router.onError 调统一恢复、main.ts 监听
     vite:preloadError 且接同一恢复、RootView 的 LandingView 异步组件
     带 onError（接同一恢复）；加载占位（骨架）已按用户口径删除
     （2026-11-18「两个都删」），不再钉 loadingComponent；
  3. 单一实现纪律：router/index.ts 不许再自带一份判定样本/预算键；
  4. 播放器四弹层（#503 异步分包）一律经共用 helper
     defineAsyncComponentWithChunkRecovery 声明（重试一次＋统一恢复，
     照 RootView 定版口径），WebPlayerView 不许再出现裸
     defineAsyncComponent( loader——裸 loader 失败静默渲染空、不触发
     上面三处接线。连带钉住同轮两个竞态修复：设置弹层 open watch
     须 immediate（chunk 后到时 initialView 不被吞）、PlayerSheet
     Transition 须 appear（chunk 后到时首次打开仍有入场动效）；
  5. 全仓扫描裸 loader：user_frontend/src 与 admin_frontend/src 下所有
     .vue/.ts（两端 utils/chunkRecovery.ts 本体除外）不许出现参数里没有
     onError 的 defineAsyncComponent( 调用——函数式裸 loader 与对象式
     无 onError 同罪，异步组件一律走 defineAsyncComponentWithChunkRecovery
     （或对象式自带 onError 接统一恢复，如 RootView）。#503 只钉播放器
     四弹层时 App.vue 三个裸 loader 与管理端八个裸 loader 全漏网，
     故扩到全仓（2026-12-29）。

用法：python3 scripts/check_chunk_recovery.py
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

UTIL = ROOT / "user_frontend" / "src" / "utils" / "chunkRecovery.ts"
ROUTER = ROOT / "user_frontend" / "src" / "router" / "index.ts"
MAIN = ROOT / "user_frontend" / "src" / "main.ts"
ROOT_VIEW = ROOT / "user_frontend" / "src" / "views" / "RootView.vue"
WEB_PLAYER = ROOT / "user_frontend" / "src" / "views" / "WebPlayerView.vue"
SETTINGS_SHEET = (
    ROOT / "user_frontend" / "src" / "components" / "player" / "PlayerSettingsSheet.vue"
)
PLAYER_SHEET = (
    ROOT / "user_frontend" / "src" / "components" / "player" / "PlayerSheet.vue"
)

failures: list[str] = []
checks = 0


def read(path: Path, label: str) -> str:
    global checks
    checks += 1
    if not path.exists():
        failures.append(f"{label}: 文件不存在（{path.relative_to(ROOT)}）")
        return ""
    return path.read_text(encoding="utf-8")


def expect(text: str, needle: str, label: str) -> None:
    global checks
    checks += 1
    if needle not in text:
        failures.append(f"{label}: 缺少关键内容 '{needle}'")


def expect_absent(text: str, needle: str, label: str) -> None:
    global checks
    checks += 1
    if needle in text:
        failures.append(f"{label}: 不许再出现 '{needle}'（判定/计数只许 utils/chunkRecovery.ts 一套）")


# 全仓裸 loader 扫描：两端 chunkRecovery 本体是唯一许直接调
# defineAsyncComponent 的地方（helper 内部自带 onError）。
SCAN_ROOTS = (ROOT / "user_frontend" / "src", ROOT / "admin_frontend" / "src")
SCAN_EXEMPT = {
    ROOT / "user_frontend" / "src" / "utils" / "chunkRecovery.ts",
    ROOT / "admin_frontend" / "src" / "utils" / "chunkRecovery.ts",
}
BARE_CALL_RE = re.compile(r"defineAsyncComponent\s*\(")
BLOCK_COMMENT_RE = re.compile(r"/\*.*?\*/", re.S)


def strip_comments(text: str) -> str:
    """抹掉块注释与整行 // 注释（保留行数，行号不漂移），防注释里提及
    defineAsyncComponent( 误报；行内尾随注释不抹（怕误伤字符串里的 //）。"""
    text = BLOCK_COMMENT_RE.sub(lambda m: "\n" * m.group(0).count("\n"), text)
    lines = []
    for line in text.split("\n"):
        stripped = line.lstrip()
        if stripped.startswith("//") or stripped.startswith("*"):
            lines.append("")
        else:
            lines.append(line)
    return "\n".join(lines)


def extract_call_args(text: str, open_paren: int) -> str:
    """从 '(' 处按括号平衡抽调用参数（字符串内括号不计数）。"""
    depth = 0
    quote = ""
    i = open_paren
    while i < len(text):
        ch = text[i]
        if quote:
            if ch == "\\":
                i += 2
                continue
            if ch == quote:
                quote = ""
        elif ch in "'\"`":
            quote = ch
        elif ch == "(":
            depth += 1
        elif ch == ")":
            depth -= 1
            if depth == 0:
                return text[open_paren + 1 : i]
        i += 1
    return text[open_paren + 1 :]


def scan_bare_loaders() -> None:
    global checks
    for root in SCAN_ROOTS:
        for path in sorted(root.rglob("*")):
            if path.suffix not in (".vue", ".ts") or path in SCAN_EXEMPT:
                continue
            checks += 1
            text = strip_comments(path.read_text(encoding="utf-8"))
            for match in BARE_CALL_RE.finditer(text):
                args = extract_call_args(text, match.end() - 1)
                if "onError" in args:
                    continue
                line = text.count("\n", 0, match.start()) + 1
                failures.append(
                    f"裸 loader: {path.relative_to(ROOT)}:{line} 的 "
                    "defineAsyncComponent 调用没有 onError——改走 "
                    "defineAsyncComponentWithChunkRecovery"
                )


def main() -> int:
    util = read(UTIL, "chunkRecovery")
    if util:
        # 统一入口与判定函数必须导出
        expect(util, "export function handleChunkLoadError", "chunkRecovery")
        expect(util, "export function isChunkLoadError", "chunkRecovery")
        expect(util, "export function resetChunkRecoveryState", "chunkRecovery")
        # 异步组件共用 helper：重试一次（attempts <= 1）后交统一恢复，
        # 与 RootView 定版 onError 同口径，不许只剩空壳
        expect(util, "export function defineAsyncComponentWithChunkRecovery", "chunkRecovery helper")
        expect(util, "onError(error, retry, fail, attempts)", "chunkRecovery helper")
        expect(util, "if (attempts <= 1)", "chunkRecovery helper")
        expect(util, "handleChunkLoadError(error)", "chunkRecovery helper")
        # 判定样本集：每条对应一类真实浏览器报错形态。只在 CHUNK_ERROR_RE
        # 定义段内查（文件头注释里也写了这些样本，光删正则不能靠注释蒙混过关）
        start = util.find("const CHUNK_ERROR_RE")
        end = util.find("/i", start) if start >= 0 else -1
        regex_block = util[start:end] if start >= 0 and end > start else ""
        if not regex_block:
            failures.append("chunkRecovery 判定样本: 找不到 CHUNK_ERROR_RE 定义段")
        for sample in (
            "Failed to fetch dynamically imported module",  # Chrome / Firefox
            "Importing a module script failed",  # Safari 旧版
            "Loading chunk",  # 旧打包器
            "ChunkLoadError",  # webpack 系
            "Failed to load module script",  # Safari MIME 形态（2026-11-13 主因）
            "Expected a JavaScript",  # Safari MIME 形态
            "MIME type of",  # Safari MIME 形态（text/html 上下文）
            "text\\/html",  # Safari MIME 形态（正则里是转义写法 text\/html）
            "disallowed MIME type",  # Firefox 模块 MIME 被拦
        ):
            expect(regex_block, sample, "chunkRecovery 判定样本")
        # 刷新预算：sessionStorage 计数键不许改名（跨版本标签页共用同一预算）
        expect(util, "spa-chunk-reload-count", "chunkRecovery 预算键")
        expect(util, "sessionStorage", "chunkRecovery 预算存储")
        # 防无限刷新两件套（2026-11-13 真渲染实测抓到无条件清零会让计数
        # 永远涨不到上限）：启动导航不清计数、手动重试强制清零
        expect(util, "firstSuccessResetSeen", "chunkRecovery 防循环")
        expect(util, "forceClearBudget", "chunkRecovery 防循环")

    router = read(ROUTER, "router/index.ts")
    if router:
        expect(router, "from '@/utils/chunkRecovery'", "router 接线")
        expect(router, "handleChunkLoadError(err)", "router 接线")
        expect(router, "resetChunkRecoveryState()", "router 接线")
        # 失败导航同样触发 afterEach：不清预算才不会把恢复计数误清成死循环
        expect(router, "if (!failure)", "router 防循环")
        # 单一实现纪律：判定样本与预算键不许在 router 里再存一份
        expect_absent(router, "Failed to fetch dynamically imported module", "router 单一实现")
        expect_absent(router, "spa-chunk-reload-count", "router 单一实现")

    main_ts = read(MAIN, "main.ts")
    if main_ts:
        expect(main_ts, "'vite:preloadError'", "main.ts preloadError 接线")
        expect(main_ts, "preventDefault()", "main.ts preloadError 接线")
        expect(main_ts, "handleChunkLoadError", "main.ts preloadError 接线")

    root_view = read(ROOT_VIEW, "RootView.vue")
    if root_view:
        expect(root_view, "onError", "RootView 异步组件")
        expect(root_view, "handleChunkLoadError", "RootView 异步组件")

    # 播放器四弹层（#503）：逐个钉住经 helper 声明；裸 defineAsyncComponent(
    # （含对象式无 onError 写法）一律不许回来——helper 名是
    # defineAsyncComponentWithChunkRecovery(，不含该子串，不会误伤。
    web_player = read(WEB_PLAYER, "WebPlayerView.vue")
    if web_player:
        expect(
            web_player,
            "import { defineAsyncComponentWithChunkRecovery } from '@/utils/chunkRecovery'",
            "播放器弹层 helper 接线",
        )
        for sheet in (
            "PlayerDanmakuSheet",
            "PlayerSubtitleSheet",
            "PlayerSettingsSheet",
            "PlayerTogetherSheet",
        ):
            expect(
                web_player,
                f"const {sheet} = defineAsyncComponentWithChunkRecovery(",
                "播放器弹层 helper 接线",
            )
        expect_absent(web_player, "defineAsyncComponent(", "播放器弹层裸 loader")

    # 同轮竞态修复连带钉住：设置弹层 open watch 须 immediate，
    # PlayerSheet Transition 须 appear（见文件头第 4 条）
    settings_sheet = read(SETTINGS_SHEET, "PlayerSettingsSheet.vue")
    if settings_sheet:
        expect(settings_sheet, "{ immediate: true }", "设置弹层首次打开竞态")
    player_sheet = read(PLAYER_SHEET, "PlayerSheet.vue")
    if player_sheet:
        expect(player_sheet, '<Transition name="wp-sheet" appear>', "弹层首次入场动效")

    # 全仓裸 loader 扫描（文件头第 5 条）
    scan_bare_loaders()

    print("=" * 60)
    if failures:
        print(f"❌ chunk 恢复契约检查失败（检查了 {checks} 项）")
        for item in failures:
            print(f"   - {item}")
        return 1

    print(f"✅ chunk 恢复契约检查通过（{checks} 项：判定样本＋三处接线＋单一实现＋播放器四弹层 helper＋全仓裸 loader 扫描）")
    return 0


if __name__ == "__main__":
    sys.exit(main())
