#!/usr/bin/env python3
"""管理端 Bento 全盘升级防复发守卫（2026-12-16 #391 审查实证）。

事故史：#391 首版三处「看着做了、实际没生效」——
1. ax-admin.css 第十节整段挂在不存在的 .admin-layout 下，按钮胶囊/表格模具全是死规则；
2. useRowKeys 不传 activeIndex 时每次 J 都从 -1 算，五页永远跳回第一行；
3. Users 授予会员套餐下拉只改天数不写回 planId，会授错套餐；
   就地表单不绑用户，换行后会对下一个人执行重置密码/授予。
"""
import pathlib
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
fails = []


def read(p):
    return (ROOT / p).read_text(encoding="utf-8")


def check(cond, msg):
    if not cond:
        fails.append(msg)


css = read("admin_frontend/src/styles/ax-admin.css")
section10 = css[css.index("十、全盘 Bento 升级"):]
check(".admin-layout" not in section10, "ax-admin.css 第十节又挂回不存在的 .admin-layout")
check(".bx-app .el-button" in section10, "第十节按钮胶囊规则缺失（应挂 .bx-app）")

keys = read("admin_frontend/src/composables/useRowKeys.ts")
check("let internal" in keys, "useRowKeys 无内部下标，J 会永远跳回第一行")
check("currentIndex" in keys, "useRowKeys 缺 currentIndex 同步（鼠标点选后 J/K 不续切）")

for page in ["Orders", "Subscriptions", "Coupons", "MemberCodes", "Invitations"]:
    src = read(f"admin_frontend/src/views/{page}.vue")
    check("currentIndex:" in src, f"{page}.vue useRowKeys 未传 currentIndex")

users = read("admin_frontend/src/views/Users.vue")
check("subForm.planId = id" in users, "Users onPlanChange 不写回 planId，会授错套餐")
check("subForm.userId !== u.id" in users, "Users 授予/延长表单未绑用户，换行会串人")
check("pwdForm.userId !== u.id" in users, "Users 重置密码表单未绑用户，换行会串人")
check("grantsSeq" in users, "Users 授权卡请求无竞态守卫，J/K 快切会串人")
check("inspError" in users, "Users 详情读取失败无错误态，会渲染假数据")
check('el-overlay:not' in keys, "useRowKeys 弹窗守卫只查存在，开过弹窗后 J/K 永久失效")
check('el-overlay:not' in users, "Users 弹窗守卫只查存在，开过弹窗后 J/K 永久失效")

# 硬编码语义色只许出现在令牌定义处（2026-12-16 #391 审查 P3：#a16207 散 4 处、
# meter 渐变停靠色写死，收成 --bx-amber-ink / --bx-*-deep 后防复发）
import re

for hexv, token in [
    ("#a16207", "--bx-amber-ink"),
    ("#b45309", "--bx-amber-deep"),
    ("#9f1239", "--bx-coral-deep"),
    ("#0f766e", "--bx-mint-deep"),
]:
    check(f"{token}: {hexv}" in css, f"ax-admin.css 缺令牌 {token}: {hexv}")
    for p in (ROOT / "admin_frontend/src").rglob("*"):
        if p.suffix not in (".vue", ".css") or p.name in (
            "ax-admin.css", "ax-tokens.css", "tokens.css",
        ):
            continue
        body = re.sub(r"/\*.*?\*/", "", p.read_text(encoding="utf-8"), flags=re.S)
        check(hexv not in body.lower(),
              f"{p.relative_to(ROOT)} 又写死 {hexv}，应引 {token}")

# /codes 是 deck 页但 split 上压着分工说明条：外层必须 flex 分高，
# 否则 split 底部被壳裁掉（2026-12-16 实测裁 60px）
codes = read("admin_frontend/src/views/Codes.vue")
check(".codes-page { display: flex" in codes and "min-height: 0" in codes,
      "Codes.vue 外层不是 flex 分高，deck 底部会被裁")
check("el-table__fixed" in css and "background-color: var(--bx-card)" in css,
      "固定列单元格不是实色，横滚时下层文字会透出来")
# ---- 菜单归并：5 中心 / 15 工作台 / 47 入口（2026-12-16 归并 46 入口，2027-01-01 播放统计 +1）----
# 归并只动组织层：入口 path/to/tab/superOnly 逐字保留，双盘审计从媒体中心
# 移到系统中心审计台。少一个入口、多一个锁、台默认段指空，都在这里红，
# 不等用户刷新后台才发现菜单少了一项。
import re

nav = read("admin_frontend/src/composables/adminNav.ts")

EXPECTED_HUB_BENCHES = [
    ("pulse", "总览与监控", [("pulse-overview", "运营总览台", 2), ("pulse-health", "健康与任务台", 3)]),
    ("users", "用户与风控", [("users-profile", "用户档案台", 4), ("users-service", "客服与求片台", 2), ("users-risk", "风控处置台", 5)]),
    ("commerce", "商业与运营", [("commerce-subscription", "订阅与团队台", 3), ("commerce-trade", "交易与钱包台", 2), ("commerce-growth", "增长工具台", 3)]),
    ("media", "媒体与内容", [("media-library", "媒体库台", 3), ("media-metadata", "元数据台", 5), ("media-content", "内容运营台", 3)]),
    ("system", "系统与节点", [("system-node", "节点与存储台", 3), ("system-audit", "审计台", 2), ("system-config", "系统配置台", 3), ("system-access", "权限与对外台", 4)]),
]

# 中心与工作台在真源里同为 { id: '...', title: '...' }，按出现顺序切段：
# 每段文本 = 该中心/台声明起到下一段声明止，入口对象只出现在台段里。
marks = [(m.start(), m.group(1), m.group(2)) for m in re.finditer(r"\bid:\s*'([^']+)',\s*\n\s*title:\s*'([^']+)'", nav)]
expected_marks = []
for hub_id, hub_title, benches in EXPECTED_HUB_BENCHES:
    expected_marks.append((hub_id, hub_title))
    expected_marks.extend((bid, btitle) for bid, btitle, _ in benches)
check(
    [(mid, title) for _, mid, title in marks] == expected_marks,
    "adminNav 中心/工作台结构不是 5 中心 15 台定版顺序："
    + str([(mid, title) for _, mid, title in marks]),
)

item_re = re.compile(r"\{[^{}]*?\bpath:\s*'([^']+)'[^{}]*\}")
all_targets = []
super_only = 0
bench_counts = {}
for idx, (pos, mid, _title) in enumerate(marks):
    end = marks[idx + 1][0] if idx + 1 < len(marks) else len(nav)
    segment = nav[pos:end]
    items = []
    for m in item_re.finditer(segment):
        body = m.group(0)
        to = re.search(r"\bto:\s*'([^']+)'", body)
        items.append(to.group(1) if to else m.group(1))
        if "superOnly: true" in body:
            super_only += 1
    if "-" in mid:  # 工作台段（中心 id 无连字符）
        bench_counts[mid] = len(items)
        check(len(items) > 0, f"工作台 {mid} 没有入口（空台不许上标签条）")
        home = re.search(r"\bhome:\s*'([^']+)'", segment)
        if home:
            check(home.group(1) in items, f"工作台 {mid} 默认段 {home.group(1)} 不在本台入口里")
        if mid == "media-metadata":
            check(bool(home) and home.group(1) == "/identify-review",
                  "元数据台默认段必须是识别审查 /identify-review（待办优先）")
        if mid == "system-audit":
            check("/logs?tab=audit" in items, "双盘审计不在系统中心审计台（应从媒体中心移来）")
    all_targets.extend(items)

for _hub_id, _hub_title, benches in EXPECTED_HUB_BENCHES:
    for bid, _btitle, count in benches:
        check(bench_counts.get(bid) == count,
              f"工作台 {bid} 入口数应为 {count}，实为 {bench_counts.get(bid)}")
check(len(all_targets) == 47, f"导航入口应为 47 个，实为 {len(all_targets)}")
check(len(set(all_targets)) == len(all_targets),
      "导航入口跳转目标（to ?? path）有重复：" + str([t for t in all_targets if all_targets.count(t) > 1]))
check(super_only == 6, f"superOnly 入口应为 6 个，实为 {super_only}")

if fails:
    print("❌ 管理端 Bento 守卫失败：")
    for f in fails:
        print(" -", f)
    sys.exit(1)
print("OK 管理端 Bento 守卫通过（死规则/JK/授错套餐/表单串人/竞态/假数据/硬编码色令牌/codes裁切/5中心15台47入口）")
