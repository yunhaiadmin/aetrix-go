package tgbot

// 公费服专属 bot P1 Slice C 回归：到期提醒挂图（§5.1 P1-3、§6.8、§8.1）。
//
// 先红后绿：本文件先于实现写出，旧代码上编译失败即红
// （SendExpiryReminderCard 未定义）。
// DB 测试走 MB_TEST_DATABASE_URL 门控；发图走 paidcardBotWithCapture
// 的本地桩（不碰真 Telegram、不碰生产）。

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"strings"
	"testing"
	"time"
)

// paidRemindBot 造带桩的 Bot + 种子用户/套餐/订阅/钱包。
func paidRemindBot(t *testing.T, userID, tgID int64, username string, active bool, end time.Time) (*Bot, *paidCardCaptureServer) {
	t.Helper()
	paidcardEnsureFonts(t)
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbotSeedPlan(t, pool, 1, "Global 家庭版", `{"monthly_traffic_bytes": 1610612736000}`)
	now := time.Now()
	paidbotSeedUser(t, pool, userID, username, &tgID, active, nil)
	paidbotSeedSub(t, pool, userID, userID, 1, now.AddDate(0, -1, 0), end)
	paidbotSeedWallet(t, pool, userID, "12.50")
	return b, capSrv
}

// ---- 四种提醒态各带图 ----

func TestPaidRemindPhotoEachKind(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name  string
		end   time.Time
		title string
	}{
		{"7d", now.AddDate(0, 0, 6), "⏳ 会员还有 6 天到期"},
		{"3d", now.AddDate(0, 0, 2), "⏳ 会员还有 2 天到期"},
		{"1d", now.Add(20 * time.Hour), "⏳ 会员还有 0 天到期"},
		{"expired", now.AddDate(0, 0, -1), "⚠️ 会员已到期"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tg := int64(920100 + len(tc.name))
			b, capSrv := paidRemindBot(t, 1, tg, "夏夜", true, tc.end)
			ctx := context.Background()
			content := "你的「Global 家庭版」将于 " + tc.end.Format("2006-01-02") +
				" 到期。\n续费入口：https://www.aetrix.love/wallet"
			handled, ok := b.SendExpiryReminderCard(ctx, 1, tc.title, content)
			if !handled || !ok {
				t.Fatalf("SendExpiryReminderCard = handled=%v ok=%v, want true/true", handled, ok)
			}
			caps := capSrv.photoCaptions()
			if len(caps) != 1 {
				t.Fatalf("应恰好发 1 张图，methods=%v", capSrv.methods())
			}
			wantCaption := tc.title + "\n\n" + content
			if caps[0] != wantCaption {
				t.Errorf("caption = %q\nwant %q", caps[0], wantCaption)
			}
			if len(capSrv.messageTexts()) != 0 {
				t.Errorf("发图成功不应再发文字版：%v", capSrv.messageTexts())
			}
			// 续费按钮点开是 /wallet。
			var markup string
			capSrv.mu.Lock()
			for _, call := range capSrv.calls {
				if call.Method == "sendPhoto" {
					markup = call.Fields["reply_markup"]
				}
			}
			capSrv.mu.Unlock()
			if !strings.Contains(markup, "https://www.aetrix.love/wallet") {
				t.Errorf("提醒图缺续费按钮（/wallet）：%q", markup)
			}
			if !strings.Contains(markup, "续费") {
				t.Errorf("提醒图续费按钮文案缺「续费」：%q", markup)
			}
			// 图字节应为合法 1024×646 PNG。
			var photo []byte
			capSrv.mu.Lock()
			for _, call := range capSrv.calls {
				if call.Method == "sendPhoto" {
					photo = call.PhotoBytes
				}
			}
			capSrv.mu.Unlock()
			img, err := png.Decode(bytes.NewReader(photo))
			if err != nil {
				t.Fatalf("png decode: %v", err)
			}
			if img.Bounds().Dx() != 1024 || img.Bounds().Dy() != 646 {
				t.Errorf("发出图片尺寸 = %dx%d, want 1024x646", img.Bounds().Dx(), img.Bounds().Dy())
			}
			// expired 用灰色卡：渲染输入 PlanDim 为真。
			if tc.name == "expired" {
				d, _, _, err := b.vipCardData(ctx, tg, tg)
				if err != nil {
					t.Fatalf("vipCardData: %v", err)
				}
				in := paidCardInputFromData(d, time.Now())
				if !in.PlanDim {
					t.Errorf("过期卡 PlanDim = false, want true（套餐名置灰）")
				}
			}
		})
	}
}

// ---- 渲染失败回落文字版，提醒仍发出 ----

func TestPaidRemindRenderFailureFallsBackToText(t *testing.T) {
	b, capSrv := paidRemindBot(t, 1, 920201, "夏夜", true, time.Now().AddDate(0, 0, 2))
	ctx := context.Background()
	oldRender := paidCardRenderFunc
	paidCardRenderFunc = func(in paidCardInput) ([]byte, paidCardLayout, error) {
		return nil, paidCardLayout{}, fmt.Errorf("boom")
	}
	t.Cleanup(func() { paidCardRenderFunc = oldRender })
	handled, ok := b.SendExpiryReminderCard(ctx, 1, "⏳ 会员还有 2 天到期", "你的「Global 家庭版」将于到期。")
	if !handled || !ok {
		t.Fatalf("渲染失败应回落文字版并送达，handled=%v ok=%v", handled, ok)
	}
	if len(capSrv.photoCaptions()) != 0 {
		t.Errorf("渲染失败不应发图")
	}
	texts := capSrv.messageTexts()
	if len(texts) != 1 {
		t.Fatalf("渲染失败应恰好发 1 条文字版，methods=%v", capSrv.methods())
	}
	for _, want := range []string{"图片版暂时出不来，文字版如下", "⏳ 会员还有 2 天到期"} {
		if !strings.Contains(texts[0], want) {
			t.Errorf("降级文字版缺 %q：%q", want, texts[0])
		}
	}
}

// ---- 发图失败回落文字版 ----

func TestPaidRemindPhotoFailureFallsBackToText(t *testing.T) {
	b, capSrv := paidRemindBot(t, 1, 920202, "夏夜", true, time.Now().AddDate(0, 0, 2))
	ctx := context.Background()
	capSrv.failMethods = map[string]bool{"sendPhoto": true}
	handled, ok := b.SendExpiryReminderCard(ctx, 1, "⏳ 会员还有 2 天到期", "你的「Global 家庭版」将于到期。")
	if !handled || !ok {
		t.Fatalf("发图失败应回落文字版并送达，handled=%v ok=%v", handled, ok)
	}
	methods := capSrv.methods()
	photos, texts := 0, 0
	for _, m := range methods {
		switch m {
		case "sendPhoto":
			photos++
		case "sendMessage":
			texts++
		}
	}
	if photos != 1 || texts != 1 {
		t.Errorf("应恰好 1 次发图尝试 + 1 次文字回落，methods=%v", methods)
	}
	if len(capSrv.messageTexts()) != 1 || !strings.Contains(capSrv.messageTexts()[0], "图片版暂时出不来，文字版如下") {
		t.Errorf("文字回落应带降级提示行：%v", capSrv.messageTexts())
	}
}

// ---- 发图与文字回落都失败：接手了但未送达 ----

func TestPaidRemindPhotoAndTextBothFail(t *testing.T) {
	b, capSrv := paidRemindBot(t, 1, 920203, "夏夜", true, time.Now().AddDate(0, 0, 2))
	ctx := context.Background()
	capSrv.failMethods = map[string]bool{"sendPhoto": true, "sendMessage": true}
	handled, ok := b.SendExpiryReminderCard(ctx, 1, "⏳ 会员还有 2 天到期", "你的「Global 家庭版」将于到期。")
	if !handled {
		t.Fatalf("handled = false, want true（已接手、只是没送达）")
	}
	if ok {
		t.Errorf("ok = true, want false（图与文字都失败）")
	}
}

// ---- caption 超 1024 字符：不截断硬发，回落文字版 ----

func TestPaidRemindCaptionTooLongFallsBack(t *testing.T) {
	b, capSrv := paidRemindBot(t, 1, 920204, "夏夜", true, time.Now().AddDate(0, 0, 2))
	ctx := context.Background()
	long := strings.Repeat("x", 2000)
	handled, ok := b.SendExpiryReminderCard(ctx, 1, "⏳ 会员还有 2 天到期", long)
	if !handled || !ok {
		t.Fatalf("超长 caption 应回落文字版并送达，handled=%v ok=%v", handled, ok)
	}
	if len(capSrv.photoCaptions()) != 0 {
		t.Errorf("超长 caption 不应发图")
	}
	texts := capSrv.messageTexts()
	if len(texts) != 1 {
		t.Fatalf("超长 caption 应恰好发 1 条文字版，methods=%v", capSrv.methods())
	}
	if !strings.Contains(texts[0], long) {
		t.Errorf("文字回落不应截断 caption（应含完整 2000 字内容）")
	}
}

// ---- 开关：卡关 / 总开关关 → 不接手（调用方走原有文字路径） ----

func TestPaidRemindSwitchesNotHandled(t *testing.T) {
	b, capSrv := paidRemindBot(t, 1, 920205, "夏夜", true, time.Now().AddDate(0, 0, 2))
	ctx := context.Background()
	paidbotSetCfg(t, b.Pool, "paid_bot_card_enabled", "false")
	handled, _ := b.SendExpiryReminderCard(ctx, 1, "⏳ 会员还有 2 天到期", "内容")
	if handled {
		t.Errorf("卡开关关时 handled = true, want false（不接手、走原有文字路径）")
	}
	if len(capSrv.calls) != 0 {
		t.Errorf("卡开关关时不应发任何请求，methods=%v", capSrv.methods())
	}

	b2, capSrv2 := paidRemindBot(t, 2, 920206, "夏夜", true, time.Now().AddDate(0, 0, 2))
	paidbotSetCfg(t, b2.Pool, "paid_bot_enabled", "false")
	handled, _ = b2.SendExpiryReminderCard(ctx, 2, "⏳ 会员还有 2 天到期", "内容")
	if handled {
		t.Errorf("总开关关时 handled = true, want false")
	}
	if len(capSrv2.calls) != 0 {
		t.Errorf("总开关关时不应发任何请求，methods=%v", capSrv2.methods())
	}
}

// ---- 未绑定 / 封禁 → 不接手（不发绑定指引、不发冻结提示当提醒） ----

func TestPaidRemindUnboundAndBannedNotHandled(t *testing.T) {
	paidcardEnsureFonts(t)
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbotSeedPlan(t, pool, 1, "Global 家庭版", `{"monthly_traffic_bytes": 1610612736000}`)
	ctx := context.Background()
	handled, _ := b.SendExpiryReminderCard(ctx, 999, "⏳ 会员还有 2 天到期", "内容")
	if handled {
		t.Errorf("未绑定用户 handled = true, want false")
	}
	if len(capSrv.calls) != 0 {
		t.Errorf("未绑定用户不应发任何请求，methods=%v", capSrv.methods())
	}

	tg := int64(920207)
	paidbotSeedUser(t, pool, 3, "被封", &tg, false, nil)
	paidbotSeedSub(t, pool, 3, 3, 1, time.Now().AddDate(0, -1, 0), time.Now().AddDate(0, 0, 2))
	handled, _ = b.SendExpiryReminderCard(ctx, 3, "⏳ 会员还有 2 天到期", "内容")
	if handled {
		t.Errorf("封禁用户 handled = true, want false")
	}
	if len(capSrv.calls) != 0 {
		t.Errorf("封禁用户不应发任何请求，methods=%v", capSrv.methods())
	}
}
