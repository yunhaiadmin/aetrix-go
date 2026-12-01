// announce.go 对齐 api/admin.py 的公告 TG 发送面（E4）：
// _announcement_tg_text + _send_announcement_to_tg_group。
// 管理端公告端点本体随 S5b，本片只落通道与发送面。
package tgbot

import (
	"context"
	"strings"
)

// AnnouncementTGMaxChars 对齐 _ANNOUNCEMENT_TG_MAX_CHARS。
const AnnouncementTGMaxChars = 3500

// AnnouncementTGText 对齐 _announcement_tg_text。
func AnnouncementTGText(title, content string) string {
	text := strings.TrimSpace("📢 " + title + "\n\n" + content)
	if r := []rune(text); len(r) > AnnouncementTGMaxChars {
		text = string(r[:AnnouncementTGMaxChars-1]) + "…"
	}
	return text
}

// SendAnnouncementToTGGroup 对齐 _send_announcement_to_tg_group：
// 群未配置/发送失败/异常只记 warning 回 false。
func (b *Bot) SendAnnouncementToTGGroup(ctx context.Context, title, content string) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			b.log().Warn("公告发送到 TG 群异常", "panic", r)
			ok = false
		}
	}()
	groupID := b.TargetGroupID(ctx)
	if groupID == nil {
		b.log().Warn("公告未发送到 TG 群：bot_group_ids 未配置正式群")
		return false
	}
	sent, errStr := b.Sender.SendMessageFull(ctx, *groupID,
		AnnouncementTGText(title, content), nil, PMNone, nil)
	if !sent {
		b.log().Warn("公告发送到 TG 群失败", "group", *groupID, "error", errStr)
		return false
	}
	return true
}
