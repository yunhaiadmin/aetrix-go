package tgbot

// paidwelcome.go 是 /start 欢迎图：随 /start 一起发的品牌问候图
// （2026-12-10 用户亲令「/start 不要只有几句文案，要加一张好看的图」）。
//
// 视觉真源：paid-bot-welcome-mockup.html（用户已批准的样张）＋
// 状态卡渲染器 paidcard.go（复用基底／三角标／熊猫／字体／缓存，
// 不另起一套绘图实现）。图面四行：顶行 Aetrix 字标、
// 主标题「Aetrix · 影事」、副行「光影之事，皆可托付。」、
// 问候行动态填展示名（无名回落「你好。」）。
//
// 铁律（与状态卡同口径）：只发私聊；图缓存只缓存图字节
// （进程内 LRU，不写磁盘、不进日志、不进通知历史）；
// 渲染／发图失败回落文字版。

import (
	"bytes"
	"context"
	"fmt"
	"hash/fnv"
	"image"
	"image/draw"
	"image/png"
	"math"
	"strings"
	"time"
)

// ---- 欢迎图几何（mockup 量：1cqw=10.24px；行高按 CSS line-height） ----

const (
	paidWelcomeMarkW = 174 // 17cqw：大 mark 宽
	paidWelcomeMarkH = 145 // 174 × 160/192：大 mark 高
	// 大 mark 几何取自 site-logo/logo-mark-light.svg：
	// 三角 path M71 12 L18 160 L182 68 Z（viewBox -2 6 192 160）、
	// 熊猫 translate(-8,32) scale(0.8)。
	paidWelcomeMarkScale = float64(paidWelcomeMarkW) / 192

	paidWelcomeGapMarkTitle = 29 // 2.82cqw：mark 与标题间距
	paidWelcomeTitleH       = 74 // 28px @425 × 1.1 行高
	paidWelcomeGapTitleSub  = 19 // 1.88cqw：标题与副行间距
	paidWelcomeSubH         = 55 // 16px @425 × 1.4 行高
	paidWelcomeGapSubHi     = 14 // 1.41cqw：副行与问候行间距
	paidWelcomeHiH          = 43 // 13.5px @425 × 1.3 行高
)

type paidWelcomeLayout struct {
	TitleLine    string
	SubLine      string
	GreetingLine string
	Mark         image.Rectangle // 大 mark 几何（测试断言用）
}

// ---- 问候行名字口径（图面与 caption 共用） ----

// paidWelcomeGreetingName 取 TG 展示名（first_name；无名回 ""）。
func paidWelcomeGreetingName(tgUser map[string]any) string {
	if fn, ok := tgUser["first_name"].(string); ok {
		return strings.TrimSpace(fn)
	}
	return ""
}

// paidWelcomeDisplayName 是问候行用的名字：TG 展示名优先，
// 其次 fallback（站内用户名），再无回 ""。
func paidWelcomeDisplayName(tgUser map[string]any, fallback string) string {
	if name := paidWelcomeGreetingName(tgUser); name != "" {
		return name
	}
	return strings.TrimSpace(fallback)
}

// paidWelcomeGreeting 是问候行原文（图面用；无名回「你好。」）。
func paidWelcomeGreeting(tgUser map[string]any, fallback string) string {
	if name := paidWelcomeDisplayName(tgUser, fallback); name != "" {
		return "你好，" + name + "。"
	}
	return "你好。"
}

// paidWelcomeGreetingHTML 是问候行（caption／文字版用；
// 名字 HTML 转义——caption 走 HTML 解析）。
func paidWelcomeGreetingHTML(tgUser map[string]any, fallback string) string {
	if name := paidWelcomeDisplayName(tgUser, fallback); name != "" {
		return "你好，" + escHTML(name) + "。"
	}
	return "你好。"
}

// ---- 渲染 ----

// paidWelcomeRenderFunc 是渲染入口（测试可替换以演练失败降级）。
var paidWelcomeRenderFunc = renderPaidWelcomeCard

// paidWelcomeVX / paidWelcomeVY 把大 mark 的 viewBox 坐标
// 换算成 mark 内的屏上坐标（viewBox -2 6 192 160）。
func paidWelcomeVX(vx float64) float64 { return (vx + 2) * paidWelcomeMarkScale }
func paidWelcomeVY(vy float64) float64 { return (vy - 6) * paidWelcomeMarkScale }

// paidWelcomeDrawMark 在 (x0,y0) 画 174×145 的大 mark：
// 熊猫在后、三角在前（盖住熊猫右侧约三成），三角上两道白光带
// （viewBox 里 x∈[86,116] 透明度 .22、x∈[126,138] 透明度 .12，
// 绕 (100,100) 旋 25°，以三角为裁剪）。
func paidWelcomeDrawMark(img *image.RGBA, x0, y0 int) {
	// 熊猫：100×100 盒 → 80×80 viewBox 单位 → 72.5px；
	// 左上角 viewBox (-8,32) → 屏上 (x0-5, y0+24)。
	paidDrawPandaMascot(img, x0-5, y0+24, 73)
	ax, ay := float64(x0)+paidWelcomeVX(71), float64(y0)+paidWelcomeVY(12)
	bx, by := float64(x0)+paidWelcomeVX(18), float64(y0)+paidWelcomeVY(160)
	cx, cy := float64(x0)+paidWelcomeVX(182), float64(y0)+paidWelcomeVY(68)
	for y := y0; y < y0+paidWelcomeMarkH; y++ {
		for x := x0; x < x0+paidWelcomeMarkW; x++ {
			if !paidInTriangle(float64(x)+.5, float64(y)+.5, ax, ay, bx, by, cx, cy) {
				continue
			}
			// 渐变按三角包围盒走（SVG objectBoundingBox 口径）：
			// viewBox x 18..182。
			vx := (float64(x-x0))/paidWelcomeMarkScale - 2
			t := (vx - 18) / 164
			if t < 0 {
				t = 0
			}
			if t > 1 {
				t = 1
			}
			img.SetRGBA(x, y, paidLerpColorStops(paidLogoStops, t))
		}
	}
	// 两道白光带：逐像素逆变换回 viewBox 判定。
	rad := -25 * math.Pi / 180
	cosA, sinA := math.Cos(rad), math.Sin(rad)
	for y := y0; y < y0+paidWelcomeMarkH; y++ {
		for x := x0; x < x0+paidWelcomeMarkW; x++ {
			if !paidInTriangle(float64(x)+.5, float64(y)+.5, ax, ay, bx, by, cx, cy) {
				continue
			}
			vx := (float64(x-x0))/paidWelcomeMarkScale - 2
			vy := (float64(y-y0))/paidWelcomeMarkScale + 6
			dx, dy := vx-100, vy-100
			rx := dx*cosA - dy*sinA + 100
			ry := dx*sinA + dy*cosA + 100
			if ry < -60 || ry > 260 {
				continue
			}
			switch {
			case rx >= 86 && rx <= 116:
				paidBlendWhite(img, x, y, .22)
			case rx >= 126 && rx <= 138:
				paidBlendWhite(img, x, y, .12)
			}
		}
	}
}

func renderPaidWelcomeCard(displayName string) ([]byte, paidWelcomeLayout, error) {
	var layout paidWelcomeLayout
	brandFace := posterFonts.face(paidCardFontBrand, true)
	planFace := posterFonts.face(paidCardFontPlan, true)
	userFace := posterFonts.face(paidCardFontUser, false)
	for name, f := range map[string]interface{}{
		"brand": brandFace, "plan": planFace, "user": userFace,
	} {
		if f == nil {
			return nil, layout, fmt.Errorf("paid welcome card: font %s unavailable", name)
		}
	}
	base, err := paidCardBaseImage()
	if err != nil {
		return nil, layout, err
	}
	img := image.NewRGBA(image.Rect(0, 0, paidCardWidth, paidCardHeight))
	draw.Draw(img, img.Bounds(), base, image.Point{}, draw.Src)

	// ---- 顶行：品牌＋彩虹三角标（右），与状态卡同一套 logo 组合 ----
	posterDrawText(img, "Aetrix", brandFace, paidCardPad, paidCardPad, paidCardWhite)
	paidDrawPandaMascot(img,
		paidCardWidth-paidCardPad-paidCardLogoW-paidCardMascotLeft,
		paidCardPad+paidCardLogoH+paidCardMascotBottom-paidCardMascotSize,
		paidCardMascotSize)
	paidDrawLogo(img, paidCardWidth-paidCardPad-paidCardLogoW, paidCardPad,
		paidCardLogoW, paidCardLogoH)

	// ---- 中央 hero：居中（状态卡为左对齐，欢迎图有意居中区分） ----
	topBottom := paidCardPad + paidCardLogoH
	heroH := paidCardHeight - paidCardPad - topBottom
	contentH := paidWelcomeMarkH + paidWelcomeGapMarkTitle + paidWelcomeTitleH +
		paidWelcomeGapTitleSub + paidWelcomeSubH + paidWelcomeGapSubHi + paidWelcomeHiH
	contentTop := topBottom + (heroH-contentH)/2
	markX := (paidCardWidth - paidWelcomeMarkW) / 2
	markY := contentTop
	layout.Mark = image.Rect(markX, markY, markX+paidWelcomeMarkW, markY+paidWelcomeMarkH)
	paidWelcomeDrawMark(img, markX, markY)

	maxW := float64(paidCardWidth - 2*paidCardPad)
	titleTop := markY + paidWelcomeMarkH + paidWelcomeGapMarkTitle
	layout.TitleLine = posterFitText(planFace, "Aetrix · 影事", maxW)
	posterDrawTextCenter(img, layout.TitleLine, planFace,
		float64(paidCardWidth)/2, float64(titleTop+paidWelcomeTitleH/2), paidCardWhite)

	subTop := titleTop + paidWelcomeTitleH + paidWelcomeGapTitleSub
	layout.SubLine = posterFitText(brandFace, "光影之事，皆可托付。", maxW)
	posterDrawTextCenter(img, layout.SubLine, brandFace,
		float64(paidCardWidth)/2, float64(subTop+paidWelcomeSubH/2), paidCardWhite85)

	hiTop := subTop + paidWelcomeSubH + paidWelcomeGapSubHi
	greeting := "你好。"
	if name := strings.TrimSpace(displayName); name != "" {
		greeting = "你好，" + name + "。"
	}
	layout.GreetingLine = posterFitText(userFace, greeting, maxW)
	posterDrawTextCenter(img, layout.GreetingLine, userFace,
		float64(paidCardWidth)/2, float64(hiTop+paidWelcomeHiH/2), paidCardWhite55)

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, layout, err
	}
	return buf.Bytes(), layout, nil
}

// ---- 指纹与缓存（只缓存图字节；问候行唯一的动态输入是展示名） ----

var paidWelcomeCardCacheStore = newPaidCardCache()

// paidWelcomeFingerprint 是欢迎图缓存指纹：展示名 fnv 哈希
// （不把原始名字放进缓存键；状态结论每次现算——欢迎图无订阅状态）。
func paidWelcomeFingerprint(displayName string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.TrimSpace(displayName)))
	return fmt.Sprintf("welcome|%x", h.Sum64())
}

// paidWelcomePNG 取欢迎图字节：先查进程内缓存，未命中再渲染；
// 任何一步失败回 false（调用方回落文字版）。
func (b *Bot) paidWelcomePNG(ctx context.Context, tgID int64, displayName string) ([]byte, bool) {
	fp := paidWelcomeFingerprint(displayName)
	now := wallNow()
	if pngBytes, ok := paidWelcomeCardCacheStore.get(tgID, fp, now); ok {
		return pngBytes, true
	}
	pngBytes, _, err := paidWelcomeRenderFunc(displayName)
	if err != nil {
		b.log().Warn("tg 欢迎图渲染失败，回落文字版", "error", err)
		return nil, false
	}
	paidWelcomeCardCacheStore.put(tgID, fp, pngBytes, now,
		time.Duration(b.paidBotCardCacheTTLSeconds(ctx))*time.Second)
	return pngBytes, true
}

// sendWelcomeCard 发 /start 欢迎图（caption 即文字版文案）。
// 只发私聊；卡开关关闭、Sender 未注入、渲染或发图失败都回 false
// （调用方走文字版）。/start 本身不受 paidBotEnabled 总开关影响
// （绑定入口），只受卡开关 gate。
func (b *Bot) sendWelcomeCard(ctx context.Context, tgID, chatID int64, tgUser map[string]any, webUser *BotUser, caption string, mk map[string]any) bool {
	if b == nil || b.Sender == nil || chatID != tgID {
		return false
	}
	if !b.paidBotCardEnabled(ctx) {
		return false
	}
	fallback := ""
	if webUser != nil {
		fallback = webUser.Username
	}
	displayName := paidWelcomeDisplayName(tgUser, fallback)
	pngBytes, ok := b.paidWelcomePNG(ctx, tgID, displayName)
	if !ok {
		return false
	}
	ok2, reason := b.Sender.SendPhotoBytes(ctx, chatID, caption, mk, pngBytes, nil)
	if ok2 {
		return true
	}
	b.log().Warn("tg 欢迎图发送失败，回落文字版", "error", reason)
	return false
}
