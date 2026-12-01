// policy.go 对齐 tg_bot/policy.py：Bot 策略中心（总开关、群白
// 名单、命令开关、限流阈值、频道马甲判别）。配置一次批量读
// （bizcfg.ReadValues：行值＋缺省＋env 摘面板开关叠加）。
package tgbot

import (
	"context"
	"strconv"
	"strings"
)

// PolicyDefaults 对齐 policy.DEFAULTS（键序无关，值逐字）。
var PolicyDefaults = map[string]string{
	"bot_enabled":               "true",
	"bot_group_ids":             "",
	"bot_rate_limit_seconds":    "3",
	"bot_group_rate_limit":      "20",
	"bot_cmd_bind":              "true",
	"bot_cmd_account":           "true",
	"bot_cmd_request":           "true",
	"bot_cmd_myrequests":        "true",
	"bot_cmd_requestboard":      "true",
	"bot_cmd_rules":             "true",
	"bot_cmd_login":             "true",
	"bot_cmd_bindings":          "true",
	"bot_cmd_transfers":         "true",
	"bot_cmd_whyplay":           "true",
	"bot_cmd_wants":             "true",
	"bot_cmd_reconcile":         "true",
	"bot_cmd_whois":             "true",
	"bot_inline_search_enabled": "true",
	"bot_channel_guard_enabled": "true",
	"bot_channel_whitelist":     "",
	"bot_leave_action":          "none",
}

// CommandSwitches 对齐 policy.COMMAND_SWITCHES（不在表＝常开）。
var CommandSwitches = map[string]string{
	"/bind":         "bot_cmd_bind",
	"/account":      "bot_cmd_account",
	"/me":           "bot_cmd_account",
	"/request":      "bot_cmd_request",
	"/myrequests":   "bot_cmd_myrequests",
	"/requestboard": "bot_cmd_requestboard",
	"/rules":        "bot_cmd_rules",
	"/login":        "bot_cmd_login",
	"/renew":        "bot_cmd_login",
	"/bindings":     "bot_cmd_bindings",
	"/transfers":    "bot_cmd_transfers",
	"/whyplay":      "bot_cmd_whyplay",
	"/wants":        "bot_cmd_wants",
	"/reconcile":    "bot_cmd_reconcile",
	"/kk":           "bot_cmd_whois",
}

// ReadBotConfig 对齐 policy.read_bot_config：一次批量读全部
// bot_* 策略键，缺行/NULL 回缺省，env 开关叠加。
func (b *Bot) ReadBotConfig(ctx context.Context) map[string]string {
	keys := make([]string, 0, len(PolicyDefaults))
	for k := range PolicyDefaults {
		keys = append(keys, k)
	}
	return b.Cfg.ReadValues(ctx, b.Pool, keys, PolicyDefaults)
}

func cfgIsTrue(v string) bool {
	return strings.ToLower(strings.TrimSpace(v)) == "true"
}

// PolicyIsEnabled 对齐 policy.is_enabled。
func PolicyIsEnabled(cfg map[string]string) bool {
	v, ok := cfg["bot_enabled"]
	if !ok {
		v = PolicyDefaults["bot_enabled"]
	}
	return cfgIsTrue(v)
}

// ParseGroupIDs 对齐 policy.parse_group_ids：逗号分隔、非法片段跳过。
func ParseGroupIDs(value string) map[int64]bool {
	result := map[int64]bool{}
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if n, err := strconv.ParseInt(part, 10, 64); err == nil {
			result[n] = true
		}
	}
	return result
}

// SortedGroupIDs 回升序群 id 列表（rankpush 取 min、reconcile /
// bot_perms 排序遍历用）。
func SortedGroupIDs(set map[int64]bool) []int64 {
	out := make([]int64, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// IsGroupAllowed 对齐 policy.is_group_allowed：名单空＝全放行；
// chat_id 缺失回 false。
func IsGroupAllowed(cfg map[string]string, chatID *int64) bool {
	if chatID == nil {
		return false
	}
	allowed := ParseGroupIDs(cfg["bot_group_ids"])
	if len(allowed) == 0 {
		return true
	}
	return allowed[*chatID]
}

// IsCommandEnabled 对齐 policy.is_command_enabled。
func IsCommandEnabled(cfg map[string]string, cmd string) bool {
	key, ok := CommandSwitches[cmd]
	if !ok {
		return true
	}
	v, ok := cfg[key]
	if !ok {
		v = "true"
	}
	return cfgIsTrue(v)
}

// IsInlineSearchEnabled 对齐 policy.is_inline_search_enabled。
func IsInlineSearchEnabled(cfg map[string]string) bool {
	v, ok := cfg["bot_inline_search_enabled"]
	if !ok {
		v = PolicyDefaults["bot_inline_search_enabled"]
	}
	return cfgIsTrue(v)
}

func toFloatOr(value string, def float64) float64 {
	n, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func toIntOr(value string, def int64) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

// RateLimitSeconds 对齐 policy.rate_limit_seconds（默认 3.0）。
func RateLimitSeconds(cfg map[string]string) float64 {
	return toFloatOr(cfg["bot_rate_limit_seconds"], 3.0)
}

// GroupRateLimit 对齐 policy.group_rate_limit（默认 20）。
func GroupRateLimit(cfg map[string]string) int64 {
	return toIntOr(cfg["bot_group_rate_limit"], 20)
}

// LeaveActions 对齐 policy.LEAVE_ACTIONS（现恒 none）。
var LeaveActions = map[string]bool{"none": true}

// LeaveAction 对齐 policy.leave_action。
func LeaveAction(cfg map[string]string) string {
	v := strings.ToLower(strings.TrimSpace(cfg["bot_leave_action"]))
	if LeaveActions[v] {
		return v
	}
	return PolicyDefaults["bot_leave_action"]
}

// IsChannelGuardEnabled 对齐 policy.is_channel_guard_enabled。
func IsChannelGuardEnabled(cfg map[string]string) bool {
	v, ok := cfg["bot_channel_guard_enabled"]
	if !ok {
		v = PolicyDefaults["bot_channel_guard_enabled"]
	}
	return cfgIsTrue(v)
}

// ChannelWhitelist 对齐 policy.channel_whitelist。
func ChannelWhitelist(cfg map[string]string) map[int64]bool {
	return ParseGroupIDs(cfg["bot_channel_whitelist"])
}

// IsChannelWhitelisted 对齐 policy.is_channel_whitelisted。
func IsChannelWhitelisted(cfg map[string]string, senderChatID any) bool {
	if senderChatID == nil {
		return false
	}
	var id int64
	switch v := senderChatID.(type) {
	case float64:
		id = int64(v)
	case int64:
		id = v
	case string:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return false
		}
		id = n
	default:
		return false
	}
	return ChannelWhitelist(cfg)[id]
}

// MaskSenderChat 对齐 policy.mask_sender_chat：命中马甲回
// sender_chat 对象，否则 nil。
func MaskSenderChat(msg map[string]any, chatID *int64) map[string]any {
	senderChat := jMap(msg, "sender_chat")
	if senderChat == nil {
		return nil
	}
	scID, ok := jInt(senderChat, "id")
	if !ok {
		return nil
	}
	if chatID != nil && scID == *chatID {
		return nil
	}
	if jStr(senderChat, "type") != "channel" {
		return nil
	}
	if v, _ := msg["is_automatic_forward"].(bool); v {
		return nil
	}
	return senderChat
}
