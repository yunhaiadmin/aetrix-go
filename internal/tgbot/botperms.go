// botperms.go 对齐 tg_bot/bot_perms.py：机器人自身群权限自检。
package tgbot

import (
	"context"
	"fmt"
)

// BotPermsImpactText 对齐 bot_perms.IMPACT_TEXT。
const BotPermsImpactText = "频道马甲消息删不掉、消息自毁删不掉、抽奖公告置顶会失败，请在群设置里把机器人设为管理员并给删消息权限"

const botPermsPinImpactText = "抽奖公告置顶会失败，请在群设置里给机器人置顶消息权限"

type botPermCheck struct {
	GroupID   int64
	Status    string
	CanDelete *bool
	CanPin    *bool
}

// checkBotPermOne 对齐 bot_perms.check_one。
func (b *Bot) checkBotPermOne(ctx context.Context, groupID, botID int64) botPermCheck {
	ok, _, result := b.Sender.GetChatMemberRaw(ctx, groupID, botID)
	if !ok || result == nil {
		return botPermCheck{GroupID: groupID, Status: "error"}
	}
	status := jStr(result, "status")
	switch status {
	case "creator":
		t := true
		return botPermCheck{GroupID: groupID, Status: "creator", CanDelete: &t, CanPin: &t}
	case "administrator":
		cd := jBool(result, "can_delete_messages")
		cp := jBool(result, "can_pin_messages")
		return botPermCheck{GroupID: groupID, Status: "administrator", CanDelete: &cd, CanPin: &cp}
	}
	if status == "" {
		status = "unknown"
	}
	f := false
	return botPermCheck{GroupID: groupID, Status: status, CanDelete: &f, CanPin: &f}
}

func permMark(flag *bool) string {
	if flag != nil && *flag {
		return "✅"
	}
	return "❌"
}

// RenderBotPermsCard 对齐 bot_perms.render_card。
func (b *Bot) RenderBotPermsCard(ctx context.Context) string {
	title := Title("机器人群权限自检", nil)
	cfg := b.ReadBotConfig(ctx)
	groups := SortedGroupIDs(ParseGroupIDs(cfg["bot_group_ids"]))
	if len(groups) == 0 {
		return Card(title, []string{
			Row("⚠️", "名单群", "未配置（bot_group_ids 为空），无群可自检"),
		})
	}
	ok, _, me := b.Sender.GetMe(ctx)
	var botID *int64
	if ok && me != nil {
		if id, has := jInt(me, "id"); has && id != 0 {
			botID = &id
		}
	}
	if botID == nil {
		var rows []string
		for _, gid := range groups {
			rows = append(rows, Row("❓", fmt.Sprintf("群 %d", gid), "查询失败，权限未知"))
		}
		return Card(title, rows, "机器人自身信息获取失败，本次查不到任何群的权限。")
	}
	var rows []string
	var notes []string
	lackingDelete, lackingPin := false, false
	for _, gid := range groups {
		r := b.checkBotPermOne(ctx, gid, *botID)
		if r.Status == "error" {
			rows = append(rows, Row("❓", fmt.Sprintf("群 %d", gid), "查询失败，权限未知"))
			continue
		}
		var label string
		switch r.Status {
		case "creator":
			label = "群主（全权）"
		case "administrator":
			label = "群管理员"
		case "left", "kicked":
			label = "不在群里"
		default:
			label = "普通成员"
		}
		rows = append(rows, Row("👥", fmt.Sprintf("群 %d", gid),
			fmt.Sprintf("身份：%s｜删消息 %s｜置顶 %s",
				label, permMark(r.CanDelete), permMark(r.CanPin))))
		if r.CanDelete == nil || !*r.CanDelete {
			lackingDelete = true
		} else if r.CanPin == nil || !*r.CanPin {
			lackingPin = true
		}
	}
	if lackingDelete {
		notes = append(notes, "⚠️ 影响："+BotPermsImpactText)
	} else if lackingPin {
		notes = append(notes, "⚠️ 影响："+botPermsPinImpactText)
	}
	return Card(title, rows, notes...)
}

func jBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, _ := m[key].(bool)
	return v
}
