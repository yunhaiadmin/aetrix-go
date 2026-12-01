// whois_panel.go 对齐 tg_bot/whois_panel.py：/whois 管理员面板
// （绑定详情、封禁/解封二次确认与执行）。
package tgbot

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// WhoisOps 对齐 whois_panel.OPS。
var WhoisOps = map[string][2]string{
	"ban":   {"封禁账号", "停用账号并吊销其全部 Emby 令牌"},
	"unban": {"解封账号", "恢复账号启用状态"},
}

func escNone(v *string) string {
	if v == nil {
		return ""
	}
	return escHTML(*v)
}

// WhoisMainMarkup 对齐 whois_panel.main_markup。
func WhoisMainMarkup(user *BotUser) map[string]any {
	var banBtn map[string]any
	if !user.IsActive {
		banBtn = cbBtn("✅ 解封账号", fmt.Sprintf("whois:ask:%d:unban", user.ID))
	} else {
		banBtn = cbBtn("⛔ 封禁账号", fmt.Sprintf("whois:ask:%d:ban", user.ID))
	}
	return markup(
		[]map[string]any{cbBtn("🔗 绑定详情", fmt.Sprintf("whois:bind:%d", user.ID))},
		[]map[string]any{banBtn},
	)
}

func whoisBackMarkup(user *BotUser, page string) map[string]any {
	if page == "" {
		page = "main"
	}
	return markup([]map[string]any{
		cbBtn("⬅️ 返回面板", fmt.Sprintf("whois:%s:%d", page, user.ID)),
	})
}

// WhoisMainPage 对齐 whois_panel.main_page。
func (b *Bot) WhoisMainPage(ctx context.Context, user *BotUser, tgDisplayName *string, note string) (string, map[string]any) {
	text := b.RenderWhoisLite(ctx, user, tgDisplayName)
	if note != "" {
		text += "\n\n" + note
	}
	return text, WhoisMainMarkup(user)
}

// WhoisBindingsPage 对齐 whois_panel.bindings_page。
func (b *Bot) WhoisBindingsPage(ctx context.Context, user *BotUser) (string, map[string]any) {
	rows, err := b.Pool.Query(ctx,
		`SELECT coalesce(provider, ''), coalesce(status, ''), account_label, last_verified_at
		   FROM user_storage_bindings WHERE user_id = $1 ORDER BY id`, user.ID)
	var lines []string
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var provider, status string
			var label *string
			var verified *time.Time
			if err := rows.Scan(&provider, &status, &label, &verified); err != nil {
				continue
			}
			p, ok := providerText[provider]
			if !ok {
				p = escNone(&provider)
			}
			s, ok := bindingStatusText[status]
			if !ok {
				s = escNone(&status)
			}
			verifiedText := "—"
			if verified != nil {
				verifiedText = verified.Format("2006-01-02 15:04")
			}
			lines = append(lines, Row("🔗", "网盘绑定",
				fmt.Sprintf("%s（%s）｜%s，最近验证 %s",
					p, escNone(label), s, verifiedText)))
		}
	}
	if len(lines) == 0 {
		lines = append(lines, Row("🔗", "网盘绑定", "未绑定任何网盘"))
	}
	titleArg := fmt.Sprintf("%s（#%d）", user.Username, user.ID)
	text := Card(Title("绑定详情", &titleArg), lines)
	return text, whoisBackMarkup(user, "main")
}

// WhoisConfirmPage 对齐 whois_panel.confirm_page。
func (b *Bot) WhoisConfirmPage(ctx context.Context, user *BotUser, op string) (string, map[string]any) {
	actionName, detail := WhoisOps[op][0], WhoisOps[op][1]
	uid := user.ID
	text := Card(Title("确认操作", nil), []string{
		Row("👤", "操作对象", fmt.Sprintf("<b>%s</b>（#%d）", escHTML(user.Username), uid)),
		Row("🛠️", "执行动作", actionName),
		Row("📦", "操作内容", detail),
		Row("⚠️", "提示说明", "点「确认执行」才会真正生效"),
	})
	mk := markup(
		[]map[string]any{cbBtn("✅ 确认执行", fmt.Sprintf("whois:do:%d:%s", uid, op))},
		[]map[string]any{cbBtn("⬅️ 取消", fmt.Sprintf("whois:main:%d", uid))},
	)
	return text, mk
}

// SetUserActiveTx 对齐 user_lifecycle.set_user_active（事务内执行、
// 不提交；状态未变回 changed=false）。
func SetUserActiveTx(ctx context.Context, tx pgx.Tx, userID int64, active bool) (bool, error) {
	var current bool
	err := tx.QueryRow(ctx,
		`SELECT coalesce(is_active, true) FROM web_users WHERE id = $1`,
		userID).Scan(&current)
	if err != nil {
		return false, err
	}
	if current == active {
		return false, nil
	}
	if _, err := tx.Exec(ctx,
		`UPDATE web_users SET is_active = $1 WHERE id = $2`,
		active, userID); err != nil {
		return false, err
	}
	if !active {
		if _, err := tx.Exec(ctx,
			`DELETE FROM emby_api_tokens WHERE user_id = $1`, userID); err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE web_users
			    SET token_version = coalesce(token_version, 0) + 1
			  WHERE id = $1`, userID); err != nil {
			return false, err
		}
	}
	return true, nil
}

// lockedLoginableSuperCount 对齐 admins_admin._locked_loginable_super_count
// （staff 集 FOR UPDATE 后数 role=super 且 active 的人数）。
func lockedLoginableSuperCount(ctx context.Context, tx pgx.Tx) (int, error) {
	var n int
	err := tx.QueryRow(ctx,
		`SELECT count(*) FROM (
		   SELECT id FROM web_users WHERE is_staff IS TRUE FOR UPDATE
		 ) staff
		 JOIN web_users u ON u.id = staff.id
		  WHERE coalesce(u.admin_role, 'viewer') = 'super' AND u.is_active IS TRUE`,
	).Scan(&n)
	return n, err
}

// manageGuardRefusal 对齐 whois_panel._manage_guard_refusal。
func (b *Bot) manageGuardRefusal(ctx context.Context, tx pgx.Tx, admin, target *BotUser, op string) (string, error) {
	if target.IsStaff && target.ID != admin.ID && !IsSuper(admin) {
		return "⛔ 目标账号是管理员：只有超级管理员能管理其他管理员。", nil
	}
	if op == "ban" && RoleOf(target) == RoleSuper {
		n, err := lockedLoginableSuperCount(ctx, tx)
		if err != nil {
			return "", err
		}
		if n <= 1 {
			return "⛔ 不能封禁最后一名可登录的超级管理员：请先给别的账号授予超级管理员。", nil
		}
	}
	return "", nil
}

// WhoisExecute 对齐 whois_panel.execute（单事务：改状态＋审计＋提交）。
func (b *Bot) WhoisExecute(ctx context.Context, admin, target *BotUser, op string) string {
	if refusal := ReadonlyRefusal(admin); refusal != "" {
		return refusal
	}
	name := escHTML(target.Username)
	tx, err := b.Pool.Begin(ctx)
	if err != nil {
		b.log().Error("TG whois 面板事务开启失败", "error", err)
		return "未知操作。"
	}
	defer tx.Rollback(ctx)
	switch op {
	case "ban":
		if target.ID == admin.ID {
			return "⛔ 不能封禁自己的账号（与网站管理端口径一致）。"
		}
		refusal, err := b.manageGuardRefusal(ctx, tx, admin, target, op)
		if err != nil {
			b.log().Error("TG whois 守卫查询失败", "error", err)
			return "未知操作。"
		}
		if refusal != "" {
			return refusal
		}
		changed, err := SetUserActiveTx(ctx, tx, target.ID, false)
		if err != nil {
			b.log().Error("TG whois 封禁失败", "error", err)
			return "未知操作。"
		}
		if changed {
			targetRef := fmt.Sprintf("user:%d", target.ID)
			if err := RecordGovernanceAudit(ctx, tx, "whois_ban",
				&admin.ID, &target.ID, &targetRef, map[string]any{"via": "tg_whois_panel"}); err != nil {
				b.log().Error("TG whois 审计写入失败", "error", err)
				return "未知操作。"
			}
			if err := tx.Commit(ctx); err != nil {
				b.log().Error("TG whois 封禁提交失败", "error", err)
				return "未知操作。"
			}
			return fmt.Sprintf("✅ 已封禁 <b>%s</b>：账号已停用，Emby 令牌已全部吊销。", name)
		}
		return fmt.Sprintf("ℹ️ <b>%s</b> 已经是停用状态，未做变更。", name)
	case "unban":
		refusal, err := b.manageGuardRefusal(ctx, tx, admin, target, op)
		if err != nil {
			b.log().Error("TG whois 守卫查询失败", "error", err)
			return "未知操作。"
		}
		if refusal != "" {
			return refusal
		}
		changed, err := SetUserActiveTx(ctx, tx, target.ID, true)
		if err != nil {
			b.log().Error("TG whois 解封失败", "error", err)
			return "未知操作。"
		}
		if changed {
			targetRef := fmt.Sprintf("user:%d", target.ID)
			if err := RecordGovernanceAudit(ctx, tx, "whois_unban",
				&admin.ID, &target.ID, &targetRef, map[string]any{"via": "tg_whois_panel"}); err != nil {
				b.log().Error("TG whois 审计写入失败", "error", err)
				return "未知操作。"
			}
			if err := tx.Commit(ctx); err != nil {
				b.log().Error("TG whois 解封提交失败", "error", err)
				return "未知操作。"
			}
			return fmt.Sprintf("✅ 已解封 <b>%s</b>：账号恢复启用（旧令牌不自动恢复）。", name)
		}
		return fmt.Sprintf("ℹ️ <b>%s</b> 已经是启用状态，未做变更。", name)
	}
	return "未知操作。"
}

// WhoisRender 对齐 whois_panel.render（do 后刷新目标行回 main 页）。
func (b *Bot) WhoisRender(ctx context.Context, admin, user *BotUser, page string, op string) (string, map[string]any) {
	switch {
	case page == "bind":
		return b.WhoisBindingsPage(ctx, user)
	case page == "ask":
		if _, ok := WhoisOps[op]; ok {
			return b.WhoisConfirmPage(ctx, user, op)
		}
	case page == "do":
		if _, ok := WhoisOps[op]; ok {
			note := b.WhoisExecute(ctx, admin, user, op)
			fresh := b.UserByID(ctx, user.ID)
			if fresh != nil {
				user = fresh
			}
			return b.WhoisMainPage(ctx, user, nil, note)
		}
	}
	return b.WhoisMainPage(ctx, user, nil, "")
}
