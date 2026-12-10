package tgbot

// /start 欢迎图＋「影事」口吻文案回归（2026-12-10 用户亲令：
// /start 不要只有几句文案，要加一张好看的图；文案按新名
// 「Aetrix · 影事」重调）。
//
// 先红后绿：本文件先于实现写出，旧代码上编译失败即红。
// 视觉真源：~/workspace/goals/aetrix-go/hidden_files/
// paid-bot-welcome-mockup.html（欢迎图 1024×646，与状态卡同一套壳）
// ＋ paid-bot-welcome-sample.png（用户已批准的样张）。
// 图面四行：顶行 Aetrix 字标、主标题「Aetrix · 影事」、
// 副行「光影之事，皆可托付。」、问候行动态填 TG 展示名
// （无名回落「你好。」；样张示例「你好，夏夜。」）。

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"image/png"
	"strings"
	"testing"
	"time"
)

func paidWelcomeTGUser(tgID int64, firstName string) map[string]any {
	return map[string]any{"id": tgID, "first_name": firstName}
}

// ---- 渲染：尺寸、四行在位、mark 几何、像素探针 ----

func TestPaidWelcomeRender(t *testing.T) {
	paidcardEnsureFonts(t)
	pngBytes, layout, err := renderPaidWelcomeCard("夏夜")
	if err != nil {
		t.Fatalf("renderPaidWelcomeCard: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png decode: %v", err)
	}
	if img.Bounds().Dx() != 1024 || img.Bounds().Dy() != 646 {
		t.Errorf("图片尺寸 = %dx%d, want 1024x646", img.Bounds().Dx(), img.Bounds().Dy())
	}
	if layout.TitleLine != "Aetrix · 影事" {
		t.Errorf("TitleLine = %q, want %q", layout.TitleLine, "Aetrix · 影事")
	}
	if layout.SubLine != "光影之事，皆可托付。" {
		t.Errorf("SubLine = %q, want %q", layout.SubLine, "光影之事，皆可托付。")
	}
	if layout.GreetingLine != "你好，夏夜。" {
		t.Errorf("GreetingLine = %q, want %q", layout.GreetingLine, "你好，夏夜。")
	}
	// 大 mark 居中：宽 174（17cqw）、高 145，x=425，y=161。
	if layout.Mark.Dx() != 174 || layout.Mark.Dy() != 145 ||
		layout.Mark.Min.X != 425 || layout.Mark.Min.Y != 161 {
		t.Errorf("Mark = %v, want (425,161)-(599,306)", layout.Mark)
	}
	// 像素探针：三角左缘内侧应为渐变起点的红（#ff2442 附近）；
	// 熊猫脸内上部（竖渐变顶部、描边环以内）应近白。
	paidcardPixelNear(t, img, 450, 291, color.RGBA{0xff, 0x24, 0x42, 255}, 40)
	paidcardPixelNear(t, img, 456, 212, color.RGBA{255, 255, 255, 255}, 8)
}

func TestPaidWelcomeRenderNoName(t *testing.T) {
	paidcardEnsureFonts(t)
	_, layout, err := renderPaidWelcomeCard("")
	if err != nil {
		t.Fatalf("renderPaidWelcomeCard: %v", err)
	}
	if layout.GreetingLine != "你好。" {
		t.Errorf("无名时 GreetingLine = %q, want %q", layout.GreetingLine, "你好。")
	}
}

func TestPaidWelcomeRenderLongName(t *testing.T) {
	paidcardEnsureFonts(t)
	long := strings.Repeat("夏", 60)
	_, layout, err := renderPaidWelcomeCard(long)
	if err != nil {
		t.Fatalf("renderPaidWelcomeCard: %v", err)
	}
	if !strings.HasSuffix(layout.GreetingLine, "…") {
		t.Errorf("超长名问候行应截断加 …，got %q", layout.GreetingLine)
	}
}

// ---- 问候行（纯函数）：展示名／无名回落 ----

func TestPaidWelcomeGreeting(t *testing.T) {
	if got := paidWelcomeGreeting(paidWelcomeTGUser(1, "夏夜"), ""); got != "你好，夏夜。" {
		t.Errorf("Greeting = %q, want %q", got, "你好，夏夜。")
	}
	if got := paidWelcomeGreeting(paidWelcomeTGUser(1, "  "), "xiaye"); got != "你好，xiaye。" {
		t.Errorf("空白名应回落站内用户名，Greeting = %q, want %q", got, "你好，xiaye。")
	}
	if got := paidWelcomeGreeting(map[string]any{"id": int64(1)}, ""); got != "你好。" {
		t.Errorf("无名 Greeting = %q, want %q", got, "你好。")
	}
}

// ---- 欢迎文案（纯函数）：新 copy、无旧残留、HTML 转义 ----

func TestPaidWelcomeCaption(t *testing.T) {
	got := MainCardText(paidWelcomeTGUser(960001, "夏夜"), &BotUser{ID: 1, Username: "xiaye"})
	want := "✨ Aetrix · 影事\n" +
		"光影之事，皆可托付。\n\n" +
		"你好，夏夜。\n" +
		"会员、流量、求片与工单，都在这儿。\n" +
		"点下面的按钮就好，我在。"
	if got != want {
		t.Errorf("MainCardText = %q, want %q", got, want)
	}
	for _, bad := range []string{"付费服务台", "春暖花开", "中奖幸运", "🍉", "👇"} {
		if strings.Contains(got, bad) {
			t.Errorf("新文案不应含 %q：%q", bad, got)
		}
	}
}

func TestPaidWelcomeCaptionEscapesHTML(t *testing.T) {
	got := MainCardText(map[string]any{"first_name": "A<B>&\"C"}, nil)
	if strings.Contains(got, "<B>") || strings.Contains(got, "&\"C") {
		t.Errorf("展示名未转义：%q", got)
	}
	if !strings.Contains(got, "A&lt;B&gt;") {
		t.Errorf("展示名应 HTML 转义：%q", got)
	}
}

// ---- /help 同口吻重调（纯函数）：新名、命令集不变、
// 「即将上线」已过期（/ticket 已上线）须消失 ----

func TestPaidWelcomeHelpRetuned(t *testing.T) {
	b := &Bot{}
	r := b.HandleHelp(context.Background(), paidbotTGUser(1), 1, "")
	for _, want := range []string{"Aetrix · 影事", "光影之事，皆可托付。",
		"/vip", "/traffic", "/ticket", "/settings", "/bind"} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("帮助缺 %q：%q", want, r.Text)
		}
	}
	for _, bad := range []string{"付费服务台", "即将上线"} {
		if strings.Contains(r.Text, bad) {
			t.Errorf("帮助不应含 %q：%q", bad, r.Text)
		}
	}
}

// ---- 钱包／家庭／工单 caption framing（纯函数）：
// 只调 framing，金额／笔数／日期／状态结论一字不改 ----

func TestPaidWelcomeWalletCaption(t *testing.T) {
	at := time.Date(2026, 12, 4, 8, 29, 0, 0, time.FixedZone("CST", 8*3600))
	d := paidWalletCardData{
		Username: "夏夜", UserID: 1, BalanceCents: 0,
		UnpaidCount: 4, UnpaidAmountCents: 100, UnpaidAt: &at,
	}
	in := paidWalletCardInput(d, time.Now())
	got := paidWalletCardCaption(in)
	want := "你的钱包\n钱包余额 $0.00\n有 4 笔充值待支付 · $1.00 · 12-04 08:29 创建"
	if got != want {
		t.Errorf("钱包 caption = %q, want %q", got, want)
	}
}

func TestPaidWelcomeFamilyCaption(t *testing.T) {
	d := paidFamilyCardData{
		Username: "夏夜", UserID: 1, PlanName: "家庭版", Limit: 2, ActiveCount: 0,
		Members: []paidFamilyMember{
			{Username: "xiaye", IsMain: true},
			{Username: "yimaodidi", Abnormal: true},
		},
	}
	in := paidFamilyCardInput(d, time.Now())
	got := paidFamilyCardCaption(in)
	want := "你的家庭\n有成员被停用"
	if got != want {
		t.Errorf("家庭 caption = %q, want %q", got, want)
	}
}

func TestPaidWelcomeTicketCaption(t *testing.T) {
	d := paidTicketCardData{
		TicketID: 7, Username: "夏夜", UserID: 1,
		Title: "充值后余额没到账", Status: "open",
		CreatedAt: time.Now(),
	}
	admin := true
	d.LastIsAdmin = &admin
	d.LastMessage = "已处理，请查看余额"
	got := paidTicketCardCaption(d)
	if !strings.HasPrefix(got, "你的工单 · 充值后余额没到账\n客服已回复：") {
		t.Errorf("工单 caption = %q", got)
	}
}

// ---- /start 发图（DB＋捕获桩）：已绑定／未绑定／群／
// 卡开关关闭／渲染失败回落 ----

func paidWelcomeStartBot(t *testing.T) (*Bot, *paidCardCaptureServer) {
	t.Helper()
	paidcardEnsureFonts(t)
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	paidbot2Setup(t, pool)
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	now := time.Now()
	paidbotSeedPlan(t, pool, 1, "Global 家庭版", `{"monthly_traffic_bytes": 1610612736000}`)
	tgID := int64(960001)
	paidbotSeedUser(t, pool, 1, "夏夜", &tgID, true, nil)
	paidbotSeedSub(t, pool, 1, 1, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	paidbotSeedWallet(t, pool, 1, "12.50")
	return b, capSrv
}

func TestPaidWelcomeStartSendsPhoto(t *testing.T) {
	b, capSrv := paidWelcomeStartBot(t)
	ctx := context.Background()
	r := b.HandleStart(ctx, paidWelcomeTGUser(960001, "夏夜"), 960001, "")
	if !r.Silent {
		t.Errorf("/start 已绑定应发图回 Silent，got %+v", r)
	}
	caps := capSrv.photoCaptions()
	if len(caps) != 1 {
		t.Fatalf("/start 应发 1 张图，got %d 张：%v", len(caps), caps)
	}
	for _, want := range []string{"Aetrix · 影事", "光影之事，皆可托付。",
		"你好，夏夜。", "点下面的按钮就好，我在。"} {
		if !strings.Contains(caps[0], want) {
			t.Errorf("欢迎图 caption 缺 %q：%q", want, caps[0])
		}
	}
	for _, bad := range []string{"付费服务台", "春暖花开", "中奖幸运"} {
		if strings.Contains(caps[0], bad) {
			t.Errorf("欢迎图 caption 不应含 %q：%q", bad, caps[0])
		}
	}
	// 发出的图字节应是 1024×646 的欢迎图。
	calls := capSrv.paidWelcomePhotoCalls()
	if len(calls) != 1 || !calls[0].HasPhoto {
		t.Fatalf("应有 1 次带图调用，got %+v", calls)
	}
	img, err := png.Decode(bytes.NewReader(calls[0].PhotoBytes))
	if err != nil {
		t.Fatalf("欢迎图 png decode: %v", err)
	}
	if img.Bounds().Dx() != 1024 || img.Bounds().Dy() != 646 {
		t.Errorf("欢迎图尺寸 = %dx%d, want 1024x646", img.Bounds().Dx(), img.Bounds().Dy())
	}
}

func TestPaidWelcomeStartUnboundSendsPhoto(t *testing.T) {
	b, capSrv := paidWelcomeStartBot(t)
	ctx := context.Background()
	r := b.HandleStart(ctx, paidWelcomeTGUser(960002, "路人"), 960002, "")
	if !r.Silent {
		t.Errorf("/start 未绑定应发图回 Silent，got %+v", r)
	}
	caps := capSrv.photoCaptions()
	if len(caps) != 1 || !strings.Contains(caps[0], "绑定账号") ||
		strings.Contains(caps[0], "付费服务台") {
		t.Errorf("/start 未绑定 caption 不对：%v", caps)
	}
}

func TestPaidWelcomeStartGroupNoPhoto(t *testing.T) {
	b, capSrv := paidWelcomeStartBot(t)
	ctx := context.Background()
	r := b.HandleStart(ctx, paidWelcomeTGUser(960001, "夏夜"), -100123, "")
	if r.Silent {
		t.Errorf("群里 /start 不应发图回 Silent，got %+v", r)
	}
	if !strings.Contains(r.Text, "私密操作入口") {
		t.Errorf("群里 /start 应回私密入口，got %q", r.Text)
	}
	if len(capSrv.photoCaptions()) != 0 {
		t.Errorf("群里 /start 不应发图")
	}
}

func TestPaidWelcomeStartCardSwitchOffFallsBackToText(t *testing.T) {
	b, capSrv := paidWelcomeStartBot(t)
	paidbotSetCfg(t, b.Pool, "paid_bot_card_enabled", "0")
	ctx := context.Background()
	r := b.HandleStart(ctx, paidWelcomeTGUser(960001, "夏夜"), 960001, "")
	if r.Silent {
		t.Errorf("卡开关关闭时 /start 应回文字版，got Silent")
	}
	if !strings.Contains(r.Text, "Aetrix · 影事") || strings.Contains(r.Text, "付费服务台") {
		t.Errorf("卡开关关闭时 /start 文字版不对：%q", r.Text)
	}
	if len(capSrv.photoCaptions()) != 0 {
		t.Errorf("卡开关关闭时 /start 不应发图")
	}
}

func TestPaidWelcomeStartRenderFailureFallsBackToText(t *testing.T) {
	b, capSrv := paidWelcomeStartBot(t)
	// 全新绑定用户（新 tgID＋新名）：避开上一个测试留下的
	// 欢迎图缓存，否则 paidWelcomePNG 直接命中缓存、根本不调渲染器。
	now := time.Now()
	tg := int64(960009)
	paidbotSeedUser(t, b.Pool, 2, "夏夜二", &tg, true, nil)
	paidbotSeedSub(t, b.Pool, 2, 2, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	old := paidWelcomeRenderFunc
	paidWelcomeRenderFunc = func(string) ([]byte, paidWelcomeLayout, error) {
		return nil, paidWelcomeLayout{}, errTestPaidWelcomeRender
	}
	t.Cleanup(func() { paidWelcomeRenderFunc = old })
	ctx := context.Background()
	r := b.HandleStart(ctx, paidWelcomeTGUser(960009, "夏夜二"), 960009, "")
	if r.Silent {
		t.Errorf("渲染失败时 /start 应回文字版，got Silent")
	}
	if !strings.Contains(r.Text, "Aetrix · 影事") {
		t.Errorf("渲染失败时 /start 文字版不对：%q", r.Text)
	}
	if len(capSrv.photoCaptions()) != 0 {
		t.Errorf("渲染失败时 /start 不应发图")
	}
}

// errTestPaidWelcomeRender 是渲染失败演练用的哨兵错误。
var errTestPaidWelcomeRender = errors.New("render boom")

// ---- 旧轮换问候语：代码里不存在轮换机制 ----
//
// 「春暖花开（中奖幸运版）」是用户本人的 TG 展示名（first_name），
// 经 linkedName 原样拼进旧 /start 文案；全仓 grep 无「春暖花开」
// 字面量、无问候轮换表。本测试钉住：新文案不再把展示名
// 以外的任何问候变体拼进去（见 TestPaidWelcomeCaption）。
func TestPaidWelcomeNoGreetingRotation(t *testing.T) {
	got := MainCardText(paidWelcomeTGUser(960001, "普通名字"), &BotUser{ID: 1, Username: "xiaye"})
	if strings.Contains(got, "春暖花开") || strings.Contains(got, "中奖") {
		t.Errorf("新文案不应含旧问候变体：%q", got)
	}
}

// photoCalls 补 paidCardCaptureServer 未导出的调用明细
// （paidcard_test.go 的 photoCaptions 只给 caption）。
func (c *paidCardCaptureServer) paidWelcomePhotoCalls() []paidCardCapturedCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []paidCardCapturedCall
	for _, call := range c.calls {
		if call.Method == "sendPhoto" {
			out = append(out, call)
		}
	}
	return out
}
