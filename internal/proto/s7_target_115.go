package proto

// S7 · 115 挂载提供者（mounts.Pan115Mount + transfer115）：
// Cookie 解析链的确定性部分逐字移植（账号档/默认账号/服务器级
// env 的优先级与失败文案）；拿到 Cookie 后的 115 活 API 换链
// （Pan115Client 目录步行 + 下载直链）未移植——生产已无 115
// 挂载（供给侧下线），触发即响亮报错并登记于规格 §18（DV 续号）。

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// pan115PlainError 对齐 Pan115Error（非 MountError 家族）：
// _play_target 不接，穿透为 500。
type pan115PlainError struct{ msg string }

func (e *pan115PlainError) Error() string { return e.msg }

type pan115Account struct {
	ID        int64
	Name      string
	IsEnabled bool
	Cookie    string
}

// pan115Cookie 对齐 Pan115Mount._cookie（db 在位分支；源级凭据表
// 旗标默认关不在链内；媒体库绑定账号一档因提供者无 library
// 上下文未移植，登记 §18）。
func (s *Server) pan115Cookie(ctx context.Context, p *pan115Provider) (string, error) {
	var accountID *int64
	if raw, ok := p.cfg["account_id"]; ok {
		switch v := raw.(type) {
		case float64:
			if v != 0 {
				id := int64(v)
				accountID = &id
			}
		case string:
			if v != "" && v != "0" {
				if n, err := strconv.ParseInt(v, 10, 64); err == nil {
					accountID = &n
				}
			}
		}
	}
	if accountID != nil {
		acc, found, err := s.pan115AccountByID(ctx, *accountID)
		if err != nil {
			return "", err
		}
		if !found {
			return "", &pan115PlainError{fmt.Sprintf("115 账号配置档 #%d 不存在", *accountID)}
		}
		if !acc.IsEnabled {
			return "", &pan115PlainError{fmt.Sprintf("115 账号配置档「%s」已停用", acc.Name)}
		}
		return s.pan115AccountCookie(ctx, acc)
	}
	// 默认账号（is_default && is_enabled，第一行）。
	var acc pan115Account
	// is_enabled 可空口径：指针中转扫，NULL 按 falsy 落 false（R7 硬化）。
	var isEnabled *bool
	err := s.pool.QueryRow(ctx, `SELECT id, COALESCE(name,''),
		is_enabled, COALESCE(cookie,'') FROM pan115_accounts
		WHERE is_default AND is_enabled ORDER BY id LIMIT 1`).
		Scan(&acc.ID, &acc.Name, &isEnabled, &acc.Cookie)
	if isEnabled != nil {
		acc.IsEnabled = *isEnabled
	}
	if err == nil {
		return s.pan115AccountCookie(ctx, &acc)
	}
	if env := strings.TrimSpace(os.Getenv("PAN115_COOKIE")); env != "" {
		return normalizeCookie115(env), nil
	}
	return "", &mountAuthError{Msg: "未解析到 115 Cookie（来源：未配置）"}
}

func (s *Server) pan115AccountByID(ctx context.Context, id int64) (*pan115Account, bool, error) {
	var acc pan115Account
	// is_enabled 可空口径：指针中转扫，NULL 按 falsy 落 false（R7 硬化）。
	var isEnabled *bool
	err := s.pool.QueryRow(ctx, `SELECT id, COALESCE(name,''),
		is_enabled, COALESCE(cookie,'') FROM pan115_accounts WHERE id=$1`, id).
		Scan(&acc.ID, &acc.Name, &isEnabled, &acc.Cookie)
	if isEnabled != nil {
		acc.IsEnabled = *isEnabled
	}
	if err != nil {
		return nil, false, nil
	}
	return &acc, true, nil
}

// pan115AccountCookie 对齐 _account_cookie_for_use（旧明文行顺带
// 密封的写副作用未移植——只读路径不改库，登记 §18）。
func (s *Server) pan115AccountCookie(ctx context.Context, acc *pan115Account) (string, error) {
	stored := strings.TrimSpace(acc.Cookie)
	if stored == "" {
		return "", nil
	}
	if !strings.HasPrefix(stored, "fernet-v1:") {
		// 旧明文行：原文即 Cookie（顺带密封写回未移植）。
		return normalizeCookie115(stored), nil
	}
	plain, err := s.s7.creds.UnsealSecret(stored)
	if err != nil {
		return "", &pan115PlainError{
			fmt.Sprintf("115 账号配置档「%s」凭据已损坏，请管理员重录", acc.Name)}
	}
	return normalizeCookie115(plain), nil
}

// normalizeCookie115 对齐 transfer115.normalize_cookie 的主干：
// 去首尾空白与内部换行（115 Cookie 以 "; " 分段）。
func normalizeCookie115(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return strings.TrimSpace(s)
}

func (p *pan115Provider) resolveFinal(ctx context.Context, rel string) (playTarget, error) {
	cookie, err := p.s.pan115Cookie(ctx, p)
	if err != nil {
		return playTarget{}, err
	}
	if cookie == "" {
		return playTarget{}, &mountAuthError{Msg: "未解析到 115 Cookie（来源：未配置）"}
	}
	// Cookie 在位 → Python 走 Pan115Client 活 API（目录步行取
	// pickcode → 下载直链）。该腿未移植：响亮报错（§18 DV）。
	return playTarget{}, &mountError{Msg: "115 换链活 API 未移植（见规格 §18 偏差登记）"}
}
