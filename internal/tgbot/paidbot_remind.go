package tgbot

import (
	"context"
)

// paidbot_remind.go 是公费服专属 bot P1 Slice C：到期提醒挂图。
//
// 设计稿 ~/workspace/goals/aetrix-go/hidden_files/
// paid-service-bot-design-20261209.md §5.1 P1-3、§6.8、§8.1、
// §12.1 步骤③。
//
// 接线口径（与 sendVipCard 同一模式）：
//   - TG 渠道走本 Bot 发图（paidCardPNG 渲染，缓存命中直接用；
//     expired 用灰色卡——渲染器按 badge 已过期置灰，见 paidcard.go）。
//   - 渲染失败或发图失败 → 回落 Slice A 文字版提醒＋提示行，
//     绝不阻塞提醒主链路、绝不重试渲染、绝不丢提醒。
//   - caption 超 1024 字符时 SendPhotoBytes 直接失败（不截断硬发），
//     同样走文字回落。
//   - 总开关 / 卡开关关了、本 Bot 未注入 Sender、用户未绑定 /
//     被封禁时，本路径不接手（handled=false），调用方走原有
//     notify 文字路径——现有行为一字不动。
//   - 只发往用户本人 DM（chatID == tgID）；图里不出现密钥、令牌、
//     密码、播放链接、TG ID、手机号、邮箱、真实姓名、设备列表、IP
//     （渲染器已保证，接线侧不再引入）；日志只记「发过一张状态卡」
//     式的结果，不记图内容、不记用户数据。

// paidReminderCaption 是提醒图的 caption：提醒文字本身
// （标题＋正文，与 notify Deliver 的「*标题*\n\n正文」同形，
// 只是这里走 HTML 解析的 SendPhotoBytes，不带 Markdown 星号）。
func paidReminderCaption(title, content string) string {
	return title + "\n\n" + content
}

// paidReminderMarkup 是提醒图的内联按钮：只有一个续费深链
// （site_url + /wallet，§12.1：提醒里续费按钮点开是 /wallet）。
// walletURL 为空时不挂按钮（图照发）。
func paidReminderMarkup(walletURL string) map[string]any {
	if walletURL == "" {
		return nil
	}
	return markup([]map[string]any{urlBtn("💳 续费", walletURL)})
}

// SendExpiryReminderCard 尝试用状态卡图发一条到期提醒。
// 返回 (handled, ok)：
//   - handled=false：本路径未接手（总开关/卡开关关、Sender 未注入、
//     用户未绑定/被封禁），调用方走原有 notify 文字路径；
//   - handled=true：已接手，ok 表示 TG 侧是否送达（发图成功，
//     或发图失败后文字回落成功，都算送达）。
func (b *Bot) SendExpiryReminderCard(ctx context.Context, userID int64, title, content string) (handled, ok bool) {
	if b == nil || b.Sender == nil || b.Pool == nil {
		return false, false
	}
	if !b.paidBotEnabled(ctx) {
		return false, false
	}
	if !b.paidBotCardEnabled(ctx) {
		return false, false
	}
	// 只发往用户本人 DM：先查本站绑定的 TG 号；无绑定不接手。
	var tgID *int64
	if err := b.Pool.QueryRow(ctx,
		`SELECT telegram_id FROM web_users WHERE id = $1`, userID).Scan(&tgID); err != nil || tgID == nil {
		return false, false
	}
	// 门禁：未绑定/封禁只有文字版（vipCardData 已给文案），
	// 不进渲染器、不把绑定指引/冻结提示当提醒发。
	d, _, _, err := b.vipCardData(ctx, *tgID, *tgID)
	if err != nil {
		return false, false
	}
	if d.Gate == nil || d.Gate.Tier == paidTierUnbound || d.Gate.Tier == paidTierBanned {
		return false, false
	}
	caption := paidReminderCaption(title, content)
	mk := paidReminderMarkup(b.walletURL(ctx))
	if pngBytes, ok := b.paidCardPNG(ctx, d); ok {
		if ok2, reason := b.Sender.SendPhotoBytes(ctx, *tgID, caption, mk, pngBytes, nil); ok2 {
			b.log().Info("tg 到期提醒卡已发送")
			// 第二批：钱包异常（余额不足／有未支付订单）时追加一张钱包卡；
			// 正常时不打扰（推送场景不双发）。
			b.sendWalletCardIfAbnormal(ctx, d.Gate)
			return true, true
		} else {
			b.log().Warn("tg 到期提醒卡图片发送失败，回落文字版", "error", reason)
		}
	}
	// 渲染失败、发图失败、caption 超限一律回落文字版提醒＋提示行；
	// 文字回落再失败才算本路未送达（调用方按既有口径撤回重发）。
	text := paidCardFallbackText(caption)
	if ok2, reason := b.Sender.SendMessageFull(ctx, *tgID, text, mk, nil, nil); ok2 {
		b.sendWalletCardIfAbnormal(ctx, d.Gate)
		return true, true
	} else {
		b.log().Warn("tg 到期提醒文字回落发送失败", "error", reason)
		return true, false
	}
}
