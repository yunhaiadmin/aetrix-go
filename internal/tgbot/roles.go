// roles.go 对齐 backend/admin_roles.py 与 tg_bot/role_gate.py：
// 网站三级角色（super/operator/viewer）的归一、判定与机器人侧
// 只读门文案。admin_roles 的口径：admin_role 列 strip+lower 后
// 命中三值才认，其余（空/NULL/未知）一律 viewer（fail-closed）。
package tgbot

import "strings"

// 角色常量（admin_roles.ROLE_*）。
const (
	RoleSuper    = "super"
	RoleOperator = "operator"
	RoleViewer   = "viewer"
)

// RoleLabels 对齐 admin_roles.ROLE_LABELS。
var RoleLabels = map[string]string{
	RoleSuper:    "超级管理员",
	RoleOperator: "运营",
	RoleViewer:   "只读审计",
}

// NormalizeRole 对齐 admin_roles.normalize_role。
func NormalizeRole(raw *string) string {
	if raw == nil {
		return RoleViewer
	}
	switch strings.ToLower(strings.TrimSpace(*raw)) {
	case RoleSuper:
		return RoleSuper
	case RoleOperator:
		return RoleOperator
	default:
		return RoleViewer
	}
}

// RoleOf 对齐 admin_roles.role_of(user)。
func RoleOf(u *BotUser) string {
	if u == nil {
		return RoleViewer
	}
	return NormalizeRole(u.AdminRole)
}

// RoleLabel 对齐 admin_roles.role_label。
func RoleLabel(role string) string {
	if l, ok := RoleLabels[role]; ok {
		return l
	}
	return RoleLabels[RoleViewer]
}

// CanWriteRole 对齐 admin_roles.can_write：role != viewer。
func CanWriteRole(u *BotUser) bool {
	return RoleOf(u) != RoleViewer
}

// IsSuper 对齐 admin_roles.is_super。
func IsSuper(u *BotUser) bool {
	return RoleOf(u) == RoleSuper
}

// ReadonlyText 对齐 role_gate.READONLY_TEXT。
const ReadonlyText = "当前账号是「只读审计」角色，只能查看，不能修改；" +
	"需要写权限请让超级管理员调整角色"

// RoleCanWrite 对齐 role_gate.can_write。
func RoleCanWrite(u *BotUser) bool {
	return u != nil && CanWriteRole(u)
}

// ReadonlyRefusal 对齐 role_gate.readonly_refusal：可写回空串放行。
func ReadonlyRefusal(u *BotUser) string {
	if u == nil || CanWriteRole(u) {
		return ""
	}
	return ReadonlyText
}
