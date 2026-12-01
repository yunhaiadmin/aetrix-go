// scopes.go 对齐 tg_bot/command_scopes.py：命令菜单三级下发
// （default / 管理员 chat / 名单群 chat）。
package tgbot

import (
	"context"
)

var adminOnlyCommands = map[string]bool{
	"govlog": true, "kk": true, "reconcile": true,
	"rankpush": true, "playrank": true,
}

var groupCommandsSet = map[string]bool{
	"start": true, "help": true, "bind": true, "requestboard": true,
	"rules": true, "me": true, "account": true, "level": true,
}

var userMenuCommands = map[string]bool{"start": true, "me": true, "help": true}

var writeOnlyAdminCommands = map[string]bool{"rankpush": true, "playrank": true}

// DefaultCommands 对齐 command_scopes.default_commands。
func DefaultCommands(commands []BotCommand) []BotCommand {
	var out []BotCommand
	for _, c := range commands {
		if userMenuCommands[c.Command] {
			out = append(out, c)
		}
	}
	return out
}

// AdminCommands 对齐 command_scopes.admin_commands（全量）。
func AdminCommands(commands []BotCommand) []BotCommand {
	out := make([]BotCommand, len(commands))
	copy(out, commands)
	return out
}

// ViewerCommands 对齐 command_scopes.viewer_commands。
func ViewerCommands(commands []BotCommand) []BotCommand {
	var out []BotCommand
	for _, c := range commands {
		if !writeOnlyAdminCommands[c.Command] {
			out = append(out, c)
		}
	}
	return out
}

// CommandsForRole 对齐 command_scopes.commands_for_role。
func CommandsForRole(role string, commands []BotCommand) []BotCommand {
	if role == RoleViewer {
		return ViewerCommands(commands)
	}
	return AdminCommands(commands)
}

// GroupCommands 对齐 command_scopes.group_commands。
func GroupCommands(commands []BotCommand) []BotCommand {
	var out []BotCommand
	for _, c := range commands {
		if groupCommandsSet[c.Command] {
			out = append(out, c)
		}
	}
	return out
}

// AdminOnlyNames 对齐 command_scopes.admin_only_names。
func AdminOnlyNames(commands []BotCommand) []string {
	var out []string
	for _, c := range commands {
		if adminOnlyCommands[c.Command] {
			out = append(out, c.Command)
		}
	}
	return out
}

type staffChatUser struct {
	TGID int64
	Role string
}

// StaffChatUsers 对齐 command_scopes.staff_chat_users。
func (b *Bot) StaffChatUsers(ctx context.Context) []staffChatUser {
	rows, err := b.Pool.Query(ctx,
		`SELECT `+webUserCols+` FROM web_users
		  WHERE is_staff IS TRUE AND is_active IS TRUE
		    AND telegram_id IS NOT NULL`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []staffChatUser
	for rows.Next() {
		u, err := scanBotUser(rows)
		if err != nil || u.TelegramID == nil {
			continue
		}
		out = append(out, staffChatUser{TGID: *u.TelegramID, Role: RoleOf(u)})
	}
	return out
}

func (b *Bot) deliverScope(ctx context.Context, commands []BotCommand, scope map[string]any) bool {
	ok, errStr := b.Sender.SetMyCommands(ctx, commands, scope)
	if !ok {
		b.log().Warn("tg setMyCommands 下发失败", "scope", scope, "error", errStr)
		return false
	}
	return true
}

// ScopesSummary 对齐 register_command_scopes 的返回形态。
type ScopesSummary struct {
	Default bool
	Staff   map[int64]bool
	Groups  map[int64]bool
}

// RegisterCommandScopes 对齐 command_scopes.register_command_scopes。
func (b *Bot) RegisterCommandScopes(ctx context.Context, commands []BotCommand) ScopesSummary {
	summary := ScopesSummary{Staff: map[int64]bool{}, Groups: map[int64]bool{}}
	summary.Default = b.deliverScope(ctx, DefaultCommands(commands), nil)
	for _, su := range b.StaffChatUsers(ctx) {
		scope := map[string]any{"type": "chat", "chat_id": su.TGID}
		summary.Staff[su.TGID] = b.deliverScope(ctx, CommandsForRole(su.Role, commands), scope)
	}
	var groupIDs []int64
	func() {
		defer func() { _ = recover() }()
		cfg := b.ReadBotConfig(ctx)
		groupIDs = SortedGroupIDs(ParseGroupIDs(cfg["bot_group_ids"]))
	}()
	groupCmds := GroupCommands(commands)
	for _, gid := range groupIDs {
		scope := map[string]any{"type": "chat", "chat_id": gid}
		summary.Groups[gid] = b.deliverScope(ctx, groupCmds, scope)
	}
	return summary
}

// DeliverStaffScope 对齐 command_scopes.deliver_staff_scope
// （user 为 *BotUser 走 RoleOf；本包调用方均传 BotUser）。
func (b *Bot) DeliverStaffScope(ctx context.Context, tgID int64, user *BotUser) error {
	scope := map[string]any{"type": "chat", "chat_id": tgID}
	ok := b.deliverScope(ctx, CommandsForRole(RoleOf(user), BotCommands), scope)
	if !ok {
		return errScopeDeliverFailed
	}
	return nil
}

var errScopeDeliverFailed = &scopeError{"setMyCommands failed"}

type scopeError struct{ s string }

func (e *scopeError) Error() string { return e.s }
