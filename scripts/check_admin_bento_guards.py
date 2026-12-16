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

if fails:
    print("❌ 管理端 Bento 守卫失败：")
    for f in fails:
        print(" -", f)
    sys.exit(1)
print("OK 管理端 Bento 守卫通过（死规则/JK/授错套餐/表单串人/竞态/假数据）")
