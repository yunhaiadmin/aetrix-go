package tgbot

// 公费服专属 bot P1 Slice B 回归：状态卡渲染器（深色版）。
//
// 先红后绿：本文件先于实现写出，旧代码上编译失败即红。
// 纯函数测试不依赖真库；DB 测试走 MB_TEST_DATABASE_URL 门控；
// 样张生成走 PAIDBOT_SAMPLE_DIR 门控（只出图、不替用户点头）。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

var paidcardGB = int64(1024 * 1024 * 1024)
var paidcardTB = int64(1024) * paidcardGB

// paidcardData 造一张卡的输入数据（now 固定 2026-12-09 上海午间，
// 使「剩余 43 天」等文案可断言）。
func paidcardNow() time.Time {
	return time.Date(2026, 12, 9, 12, 0, 0, 0, time.FixedZone("CST", 8*3600))
}

func paidcardData(endDays int, planName string, traffic *paidTraffic) paidVipCardData {
	sub := &paidSub{PlanID: 1, PlanName: planName,
		EndDate: paidcardNow().AddDate(0, 0, endDays)}
	gate := &paidGate{
		User:        &BotUser{ID: 1, Username: "夏夜"},
		Tier:        paidTierActive,
		EffectiveID: 1,
		Sub:         sub,
		HasAnySub:   true,
	}
	return paidVipCardData{Gate: gate, Traffic: traffic, BalanceCents: 1250,
		WalletURL: "https://www.aetrix.love/wallet"}
}

func paidcardTraffic(usedPct float64, used, quota int64, exhausted bool) *paidTraffic {
	return &paidTraffic{HasQuota: true, Quota: quota, Used: used,
		Remaining: quota - used, UsedPct: usedPct, Exhausted: exhausted,
		ResetDate: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)}
}

func paidcardRender(t *testing.T, d paidVipCardData) ([]byte, paidCardLayout) {
	t.Helper()
	in := paidCardInputFromData(d, paidcardNow())
	pngBytes, layout, err := renderPaidBotCard(in)
	if err != nil {
		t.Fatalf("renderPaidBotCard: %v", err)
	}
	return pngBytes, layout
}

func paidcardDecode(t *testing.T, pngBytes []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png decode: %v", err)
	}
	return img
}

func paidcardPixelNear(t *testing.T, img image.Image, x, y int, want color.RGBA, tol int) {
	t.Helper()
	if x < 0 || y < 0 || x >= img.Bounds().Dx() || y >= img.Bounds().Dy() {
		t.Fatalf("采样点 (%d,%d) 越界", x, y)
	}
	got := color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
	diff := func(a, b uint8) int {
		d := int(a) - int(b)
		if d < 0 {
			return -d
		}
		return d
	}
	if diff(got.R, want.R) > tol || diff(got.G, want.G) > tol || diff(got.B, want.B) > tol {
		t.Errorf("像素 (%d,%d) = #%02x%02x%02x, want #%02x%02x%02x ±%d",
			x, y, got.R, got.G, got.B, want.R, want.G, want.B, tol)
	}
}

// ---- 订阅四态：徽色、流量行有无、到期行文案 ----

// paidcardEnsureFonts 把字体指向仓根 assets/fonts（go test cwd 是包
// 目录，posterkit 的相对路径 assets/fonts 够不着；CI 同仓同理）。
// 只在测试里重建 loader，不动生产加载逻辑。
func paidcardEnsureFonts(t *testing.T) {
	t.Helper()
	if os.Getenv("AETRIX_TG_FONT_DIR") != "" {
		return
	}
	dir := filepath.Join("..", "..", "assets", "fonts")
	if _, err := os.Stat(filepath.Join(dir, "NotoSansSC-Regular.ttf")); err != nil {
		t.Fatalf("字体缺失：%s: %v", dir, err)
	}
	t.Setenv("AETRIX_TG_FONT_DIR", dir)
	posterFonts = newPosterFontLoader()
}

func TestPaidCardRenderFourStates(t *testing.T) {
	paidcardEnsureFonts(t)
	// 生效中：绿徽「有效」，有流量行，到期行「到期 2027-01-21 · 剩余 43 天」。
	d := paidcardData(43, "Global 家庭版",
		paidcardTraffic(79.2, 1216*paidcardGB, 1536*paidcardGB, false))
	in := paidCardInputFromData(d, paidcardNow())
	if in.Badge != "有效" || in.BadgeStyle != paidCardBadgeOK {
		t.Errorf("生效中徽 = %q/%v, want 有效/ok", in.Badge, in.BadgeStyle)
	}
	if in.ExpiryLine != "到期 2027-01-21 · 剩余 43 天" {
		t.Errorf("生效中到期行 = %q", in.ExpiryLine)
	}
	if !in.HasTraffic || in.FamilyLine != "家庭版 · 主账号" {
		t.Errorf("生效中卡应有流量行与家庭行：%+v", in)
	}
	pngBytes, layout := paidcardRender(t, d)
	img := paidcardDecode(t, pngBytes)
	if img.Bounds().Dx() != 1024 || img.Bounds().Dy() != 646 {
		t.Fatalf("出图尺寸 = %dx%d, want 1024x646", img.Bounds().Dx(), img.Bounds().Dy())
	}
	if layout.Bar.Empty() || layout.Chip.Empty() {
		t.Fatalf("生效中卡 layout 缺徽/流量条：%+v", layout)
	}
	// 徽底绿 #dcfce7（徽左缘内 6px 处采样，避开徽文）。
	paidcardPixelNear(t, img, layout.Chip.Min.X+6, layout.Chip.Min.Y+layout.Chip.Dy()/2,
		color.RGBA{0xdc, 0xfc, 0xe7, 0xff}, 8)
	// 流量条填充绿 #16a34a（填充区中心采样）。
	paidcardPixelNear(t, img, (layout.BarFill.Min.X+layout.BarFill.Max.X)/2,
		(layout.BarFill.Min.Y+layout.BarFill.Max.Y)/2, color.RGBA{0x16, 0xa3, 0x4a, 0xff}, 8)

	// 将到期：琥珀徽「剩 5 天」，到期行琥珀。
	d = paidcardData(5, "Global 家庭版",
		paidcardTraffic(79.2, 1216*paidcardGB, 1536*paidcardGB, false))
	in = paidCardInputFromData(d, paidcardNow())
	if in.Badge != "剩 5 天" || in.BadgeStyle != paidCardBadgeWarn || !in.ExpiryWarn {
		t.Errorf("将到期徽/到期行 = %q/%v/%v, want 剩 5 天/warn/true", in.Badge, in.BadgeStyle, in.ExpiryWarn)
	}
	if in.ExpiryLine != "到期 2026-12-14 · 剩余 5 天" {
		t.Errorf("将到期到期行 = %q", in.ExpiryLine)
	}
	pngBytes, layout = paidcardRender(t, d)
	img = paidcardDecode(t, pngBytes)
	paidcardPixelNear(t, img, layout.Chip.Min.X+6, layout.Chip.Min.Y+layout.Chip.Dy()/2,
		color.RGBA{0xfe, 0xf3, 0xc7, 0xff}, 8)

	// 已过期：灰徽「已过期」，套餐名置灰，无流量行，到期行「已于 2026-12-01 到期」。
	gate := &paidGate{User: &BotUser{ID: 1, Username: "夏夜"}, Tier: paidTierNoSub,
		EffectiveID: 1, Sub: &paidSub{PlanID: 1, PlanName: "Global 家庭版",
			EndDate: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}, HasAnySub: true}
	d = paidVipCardData{Gate: gate, BalanceCents: 1250, WalletURL: "https://www.aetrix.love/wallet"}
	in = paidCardInputFromData(d, paidcardNow())
	if in.Badge != "已过期" || in.BadgeStyle != paidCardBadgeIdle || !in.PlanDim {
		t.Errorf("已过期徽/置灰 = %q/%v/%v, want 已过期/idle/true", in.Badge, in.BadgeStyle, in.PlanDim)
	}
	if in.ExpiryLine != "已于 2026-12-01 到期" {
		t.Errorf("已过期到期行 = %q", in.ExpiryLine)
	}
	if in.HasTraffic {
		t.Errorf("已过期卡不应有流量行")
	}
	_, layout = paidcardRender(t, d)
	if !layout.Bar.Empty() {
		t.Errorf("已过期卡 layout 不应有流量条：%+v", layout)
	}

	// 未订阅：空心徽「未订阅」，主标题「尚未订阅」，无流量行、无家庭行。
	gate = &paidGate{User: &BotUser{ID: 1, Username: "夏夜"}, Tier: paidTierNoSub,
		EffectiveID: 1, HasAnySub: false}
	d = paidVipCardData{Gate: gate, BalanceCents: 1250, WalletURL: "https://www.aetrix.love/wallet"}
	in = paidCardInputFromData(d, paidcardNow())
	if in.Badge != "未订阅" || in.BadgeStyle != paidCardBadgeHollow || in.PlanName != "尚未订阅" {
		t.Errorf("未订阅徽/主标题 = %q/%v/%q, want 未订阅/hollow/尚未订阅",
			in.Badge, in.BadgeStyle, in.PlanName)
	}
	if in.ExpiryLine != "订阅后即可观看" || in.HasTraffic || in.FamilyLine != "" {
		t.Errorf("未订阅卡到期行/流量行/家庭行不对：%+v", in)
	}
	_, layout = paidcardRender(t, d)
	if !layout.Bar.Empty() {
		t.Errorf("未订阅卡 layout 不应有流量条：%+v", layout)
	}
}

// ---- 流量三态：条色、徽跟随、剩余数字 ----

func TestPaidCardRenderTrafficThreeStates(t *testing.T) {
	paidcardEnsureFonts(t)
	// 充足 20%：绿条、徽「有效」。
	d := paidcardData(43, "Global 家庭版",
		paidcardTraffic(20, 300*paidcardGB, 1536*paidcardGB, false))
	in := paidCardInputFromData(d, paidcardNow())
	if in.Badge != "有效" {
		t.Errorf("流量充足徽 = %q, want 有效", in.Badge)
	}
	pngBytes, layout := paidcardRender(t, d)
	img := paidcardDecode(t, pngBytes)
	paidcardPixelNear(t, img, (layout.BarFill.Min.X+layout.BarFill.Max.X)/2,
		(layout.BarFill.Min.Y+layout.BarFill.Max.Y)/2, color.RGBA{0x16, 0xa3, 0x4a, 0xff}, 8)
	if layout.BarFill.Dx() > layout.Bar.Dx()/2 {
		t.Errorf("充足态填充宽 %d 不应超过条宽一半 %d", layout.BarFill.Dx(), layout.Bar.Dx())
	}

	// 将尽 82%：琥珀条、徽「流量将尽」。
	d = paidcardData(43, "Global 家庭版",
		paidcardTraffic(82, 1256*paidcardGB, 1536*paidcardGB, false))
	in = paidCardInputFromData(d, paidcardNow())
	if in.Badge != "流量将尽" || in.BadgeStyle != paidCardBadgeWarn {
		t.Errorf("流量将尽徽 = %q/%v, want 流量将尽/warn", in.Badge, in.BadgeStyle)
	}
	pngBytes, layout = paidcardRender(t, d)
	img = paidcardDecode(t, pngBytes)
	paidcardPixelNear(t, img, (layout.BarFill.Min.X+layout.BarFill.Max.X)/2,
		(layout.BarFill.Min.Y+layout.BarFill.Max.Y)/2, color.RGBA{0xf5, 0x9e, 0x0b, 0xff}, 8)

	// 用完 100%：满格红条、徽「流量用完」，订阅行仍写到期日。
	d = paidcardData(43, "Global 家庭版",
		paidcardTraffic(100, 1536*paidcardGB, 1536*paidcardGB, true))
	in = paidCardInputFromData(d, paidcardNow())
	if in.Badge != "流量用完" || in.BadgeStyle != paidCardBadgeBad {
		t.Errorf("流量用完徽 = %q/%v, want 流量用完/bad", in.Badge, in.BadgeStyle)
	}
	if in.ExpiryLine != "到期 2027-01-21 · 剩余 43 天" {
		t.Errorf("流量用完卡订阅行仍应写到期日，got %q", in.ExpiryLine)
	}
	pngBytes, layout = paidcardRender(t, d)
	img = paidcardDecode(t, pngBytes)
	paidcardPixelNear(t, img, (layout.BarFill.Min.X+layout.BarFill.Max.X)/2,
		(layout.BarFill.Min.Y+layout.BarFill.Max.Y)/2, color.RGBA{0xdc, 0x26, 0x26, 0xff}, 8)
	if layout.BarFill.Dx() != layout.Bar.Dx() {
		t.Errorf("用完态填充宽 %d 应等于条宽 %d", layout.BarFill.Dx(), layout.Bar.Dx())
	}
}

// ---- 用户行超宽截断（与 posterFitText 同口径） ----

func TestPaidCardUsernameTruncation(t *testing.T) {
	paidcardEnsureFonts(t)
	long := strings.Repeat("夏夜很长很长的名字", 8)
	d := paidcardData(43, "Global 家庭版",
		paidcardTraffic(20, 300*paidcardGB, 1536*paidcardGB, false))
	d.Gate.User.Username = long
	in := paidCardInputFromData(d, paidcardNow())
	if !strings.HasSuffix(in.UserLine, "…") {
		t.Errorf("超宽用户行应以 … 结尾，got %q", in.UserLine)
	}
	if strings.Contains(in.UserLine, long) {
		t.Errorf("超宽用户行不应含完整用户名")
	}
	_, layout := paidcardRender(t, d)
	if !strings.HasSuffix(layout.UserLine, "…") {
		t.Errorf("layout 用户行应以 … 结尾，got %q", layout.UserLine)
	}
	if layout.UserLineWidth > float64(paidCardWidth-2*paidCardPad)+1 {
		t.Errorf("用户行渲染宽 %.0f 超出卡内宽 %d", layout.UserLineWidth, paidCardWidth-2*paidCardPad)
	}
}

// ---- 底图渐变：左上取第一段 oklch 色附近 ----

func TestPaidCardBaseGradient(t *testing.T) {
	base, err := paidCardBaseImage()
	if err != nil {
		t.Fatalf("paidCardBaseImage: %v", err)
	}
	if base.Bounds().Dx() != 1024 || base.Bounds().Dy() != 646 {
		t.Fatalf("底图尺寸 = %dx%d, want 1024x646", base.Bounds().Dx(), base.Bounds().Dy())
	}
	// 圆角外应透明。
	if a := base.RGBAAt(0, 0).A; a != 0 {
		t.Errorf("左上角圆角外 alpha = %d, want 0", a)
	}
	// 115° 渐变起点附近（左上内）：oklch(.38 .13 62)→(.40 .14 24) 之间
	// 插值后叠 sheen 白覆膜约 19%，实测 #914d3b（oklch 线性段阈值
	// 0.0031308：G 线性值 0.0241 走幂支得 43，非线性支的 79）。
	img := base
	paidcardPixelNear(t, img, 110, 30, color.RGBA{0x91, 0x4d, 0x3b, 0xff}, 6)
}

// ---- 指纹与缓存 ----

func TestPaidCardFingerprint(t *testing.T) {
	base := paidcardData(43, "Global 家庭版",
		paidcardTraffic(20, 300*paidcardGB, 1536*paidcardGB, false))
	fp0 := paidCardFingerprint(base)
	// 流量 +50MB（同 100MB 档）：指纹不变。
	d := paidcardData(43, "Global 家庭版",
		paidcardTraffic(20, 300*paidcardGB+50*1024*1024, 1536*paidcardGB, false))
	if got := paidCardFingerprint(d); got != fp0 {
		t.Errorf("同档流量指纹应不变：%q vs %q", got, fp0)
	}
	// 流量 +150MB（跨档）：指纹变。
	d = paidcardData(43, "Global 家庭版",
		paidcardTraffic(20, 300*paidcardGB+150*1024*1024, 1536*paidcardGB, false))
	if got := paidCardFingerprint(d); got == fp0 {
		t.Errorf("跨档流量指纹应变")
	}
	// 余额 +1 分：指纹变。
	d = paidcardData(43, "Global 家庭版",
		paidcardTraffic(20, 300*paidcardGB, 1536*paidcardGB, false))
	d.BalanceCents = 1251
	if got := paidCardFingerprint(d); got == fp0 {
		t.Errorf("余额变化指纹应变")
	}
	// 到期日 +1 天：指纹变。
	d = paidcardData(44, "Global 家庭版",
		paidcardTraffic(20, 300*paidcardGB, 1536*paidcardGB, false))
	if got := paidCardFingerprint(d); got == fp0 {
		t.Errorf("到期日变化指纹应变")
	}
	// 子账号归属变化：指纹变。
	d = paidcardData(43, "Global 家庭版",
		paidcardTraffic(20, 300*paidcardGB, 1536*paidcardGB, false))
	d.Gate.IsSubAccount = true
	d.Gate.ParentName = "夏夜"
	if got := paidCardFingerprint(d); got == fp0 {
		t.Errorf("家庭归属变化指纹应变")
	}
	// 未订阅（无流量）：指纹不含流量档，仍稳定。
	gate := &paidGate{User: &BotUser{ID: 1, Username: "夏夜"}, Tier: paidTierNoSub, EffectiveID: 1}
	d2 := paidVipCardData{Gate: gate, BalanceCents: 0}
	if paidCardFingerprint(d2) == "" || paidCardFingerprint(d2) == fp0 {
		t.Errorf("未订阅指纹异常：%q", paidCardFingerprint(d2))
	}
}

func TestPaidCardCacheTTLAndLRU(t *testing.T) {
	c := newPaidCardCache()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	pngBytes := []byte("fake-png")
	c.put(1, "fp1", pngBytes, now, 15*time.Minute)
	if got, ok := c.get(1, "fp1", now.Add(14*time.Minute)); !ok || !bytes.Equal(got, pngBytes) {
		t.Errorf("14 分钟内应命中缓存")
	}
	if _, ok := c.get(1, "fp1", now.Add(15*time.Minute)); ok {
		t.Errorf("15 分钟硬 TTL 到期应失效")
	}
	if _, ok := c.get(1, "fp-other", now); ok {
		t.Errorf("指纹变了应失效")
	}
	// LRU：上限 1000，第 1001 个挤掉最久未用的。
	for i := int64(0); i < 1001; i++ {
		c.put(i, "fp", pngBytes, now, time.Hour)
	}
	if _, ok := c.get(0, "fp", now); ok {
		t.Errorf("第 1001 个 put 后最早的条目应被淘汰")
	}
	if _, ok := c.get(1000, "fp", now); !ok {
		t.Errorf("最新条目应在缓存内")
	}
}

// ---- 配置键缺省与可配 ----

func TestPaidCardConfigDefaults(t *testing.T) {
	b := &Bot{}
	if got := b.paidBotTrafficWarnPct(context.Background()); got != 80 {
		t.Errorf("warn 缺省 = %d, want 80", got)
	}
	if got := b.paidBotCardCacheTTLSeconds(context.Background()); got != 900 {
		t.Errorf("cache TTL 缺省 = %d, want 900", got)
	}
}

// ---- multipart 捕获服务器（sendPhoto 的 caption 在 multipart 字段里） ----

type paidCardCapturedCall struct {
	Method     string
	Fields     map[string]string
	HasPhoto   bool
	PhotoBytes []byte
}

type paidCardCaptureServer struct {
	mu    sync.Mutex
	calls []paidCardCapturedCall
	// failMethods 是 Slice C 演练用：命中方法名时回 ok:false，
	// 模拟发图/发文字失败（默认全成功）。
	failMethods map[string]bool
}

func (c *paidCardCaptureServer) handler(w http.ResponseWriter, r *http.Request) {
	call := paidCardCapturedCall{Method: path.Base(r.URL.Path), Fields: map[string]string{}}
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		mr, err := r.MultipartReader()
		if err == nil {
			for {
				part, err := mr.NextPart()
				if err != nil {
					break
				}
				name := part.FormName()
				if name == "photo" {
					raw, _ := readAllPart(part)
					call.HasPhoto = true
					call.PhotoBytes = raw
					continue
				}
				raw, _ := readAllPart(part)
				call.Fields[name] = string(raw)
			}
		}
	} else {
		var body map[string]any
		_ = jsonUnmarshalAll(r, &body)
		for k, v := range body {
			call.Fields[k] = fmt.Sprint(v)
		}
	}
	c.mu.Lock()
	c.calls = append(c.calls, call)
	fail := c.failMethods != nil && c.failMethods[call.Method]
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if fail {
		_, _ = w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`))
		return
	}
	_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
}

func readAllPart(part *multipart.Part) ([]byte, error) {
	var buf bytes.Buffer
	_, err := buf.ReadFrom(part)
	return buf.Bytes(), err
}

func (c *paidCardCaptureServer) methods() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, call := range c.calls {
		out = append(out, call.Method)
	}
	return out
}

func (c *paidCardCaptureServer) photoCaptions() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, call := range c.calls {
		if call.Method == "sendPhoto" {
			out = append(out, call.Fields["caption"])
		}
	}
	return out
}

func (c *paidCardCaptureServer) messageTexts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, call := range c.calls {
		if call.Method == "sendMessage" {
			out = append(out, call.Fields["text"])
		}
	}
	return out
}

// ---- DB：团队池流量对齐 ----

const paidcardTeamSchema = `
	DROP TABLE IF EXISTS team_members;
	DROP TABLE IF EXISTS teams;
	CREATE TABLE teams (
		id bigint PRIMARY KEY, name text, owner_id bigint NOT NULL,
		status text NOT NULL DEFAULT 'active', plan_line text,
		plan_traffic_gb bigint, plan_traffic_bytes bigint,
		plan_member_limit bigint, plan_streams bigint, plan_price_fen bigint,
		plan_started_at timestamp, plan_expires_at timestamp,
		plan_period_anchor_day bigint, created_at timestamp);
	CREATE TABLE team_members (
		team_id bigint NOT NULL, user_id bigint NOT NULL,
		role text, PRIMARY KEY (team_id, user_id));`

func paidcardSeedTeam(t *testing.T, pool *pgxpool.Pool, teamID, ownerID, planBytes int64, anchorDay int, expiresAt time.Time) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO teams (id, owner_id, status, plan_traffic_bytes, plan_period_anchor_day, plan_expires_at)
		 VALUES ($1, $2, 'active', $3, $4, $5)`,
		teamID, ownerID, planBytes, anchorDay, expiresAt); err != nil {
		t.Fatalf("seed team: %v", err)
	}
}

func paidcardSeedTeamMember(t *testing.T, pool *pgxpool.Pool, teamID, userID int64) {
	t.Helper()
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO team_members (team_id, user_id, role) VALUES ($1, $2, 'member')`,
		teamID, userID); err != nil {
		t.Fatalf("seed team member: %v", err)
	}
}

func TestPaidCardTeamPoolTraffic(t *testing.T) {
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, paidcardTeamSchema); err != nil {
		t.Fatalf("team schema: %v", err)
	}
	paidbotSeedPlan(t, pool, 1, "Global 家庭版", `{"monthly_traffic_bytes": 1610612736000}`)
	now := time.Now()
	tgOwner := int64(910101)
	paidbotSeedUser(t, pool, 1, "夏夜", &tgOwner, true, nil)
	paidbotSeedSub(t, pool, 1, 1, 1, now.AddDate(0, 0, -5), now.AddDate(0, 1, 0))
	tgMember := int64(910102)
	paidbotSeedUser(t, pool, 2, "成员", &tgMember, true, nil)
	// 团队池 1.5TB，锚点日 = 今天，成员今天用了 50GB、主账号 100GB。
	paidcardSeedTeam(t, pool, 7, 1, 1536*paidcardGB, now.Day(), now.AddDate(0, 1, 0))
	paidcardSeedTeamMember(t, pool, 7, 2)
	paidbotSeedTraffic(t, pool, 1, now, 100*paidcardGB, 0)
	paidbotSeedTraffic(t, pool, 2, now, 50*paidcardGB, 0)
	gate := b.resolvePaidGate(ctx, tgOwner)
	tr := b.loadPaidTraffic(ctx, gate.EffectiveID, gate.Sub)
	if tr.Used != 150*paidcardGB {
		t.Errorf("团队池已用 = %d, want 150GB（主账号 100 + 成员 50）", tr.Used)
	}
	if tr.Quota != 1536*paidcardGB {
		t.Errorf("团队池配额 = %d, want 团队套餐 1.5TB", tr.Quota)
	}
	if tr.Remaining != 1536*paidcardGB-150*paidcardGB {
		t.Errorf("团队池剩余 = %d, want 1.5TB-150GB", tr.Remaining)
	}
	// 团队已过期 → 回落个人口径（只算主账号 100GB、配额走订阅套餐）。
	if _, err := pool.Exec(ctx, `UPDATE teams SET plan_expires_at = $1 WHERE id = 7`,
		now.AddDate(0, 0, -1)); err != nil {
		t.Fatalf("expire team: %v", err)
	}
	tr = b.loadPaidTraffic(ctx, gate.EffectiveID, gate.Sub)
	if tr.Used != 100*paidcardGB {
		t.Errorf("团队过期后已用 = %d, want 个人 100GB", tr.Used)
	}
	if tr.Quota != 1610612736000 {
		t.Errorf("团队过期后配额 = %d, want 订阅套餐 1610612736000", tr.Quota)
	}
}

// ---- DB：发图成功 / 渲染失败降级 / 群聊拒绝 ----

func paidcardBotWithCapture(t *testing.T) (*Bot, *paidCardCaptureServer) {
	t.Helper()
	b, pool := paidbotTestBot(t)
	ctx := context.Background()
	capSrv := &paidCardCaptureServer{}
	srv := httptest.NewServer(http.HandlerFunc(capSrv.handler))
	t.Cleanup(srv.Close)
	oldBase := APIBase
	APIBase = srv.URL
	t.Cleanup(func() { APIBase = oldBase })
	paidbotSetCfg(t, pool, "telegram_bot_token", "TESTTOKEN_SENTINEL_123")
	paidbotSetCfg(t, pool, "site_url", "https://www.aetrix.love")
	_ = ctx
	return b, capSrv
}

func TestPaidCardSendPhotoSuccess(t *testing.T) {
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	ctx := context.Background()
	paidbotSeedPlan(t, pool, 1, "Global 家庭版", `{"monthly_traffic_bytes": 1610612736000}`)
	now := time.Now()
	tg := int64(910201)
	paidbotSeedUser(t, pool, 1, "夏夜", &tg, true, nil)
	paidbotSeedSub(t, pool, 1, 1, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	paidbotSeedWallet(t, pool, 1, "12.50")
	if err := b.sendVipCard(ctx, tg, tg); err != nil {
		t.Fatalf("sendVipCard: %v", err)
	}
	caps := capSrv.photoCaptions()
	if len(caps) != 1 {
		t.Fatalf("应恰好发 1 张图，methods=%v", capSrv.methods())
	}
	for _, want := range []string{"Global 家庭版", "会员生效中", "钱包余额", "$12.50"} {
		if !strings.Contains(caps[0], want) {
			t.Errorf("caption 缺 %q：%q", want, caps[0])
		}
	}
	if len(capSrv.messageTexts()) != 0 {
		t.Errorf("发图成功不应再发文字版：%v", capSrv.messageTexts())
	}
	// 图字节应为合法 1024×646 PNG，且不含 token。
	var photo []byte
	capSrv.mu.Lock()
	for _, call := range capSrv.calls {
		if call.Method == "sendPhoto" {
			photo = call.PhotoBytes
		}
	}
	capSrv.mu.Unlock()
	img := paidcardDecode(t, photo)
	if img.Bounds().Dx() != 1024 || img.Bounds().Dy() != 646 {
		t.Errorf("发出图片尺寸 = %dx%d, want 1024x646", img.Bounds().Dx(), img.Bounds().Dy())
	}
	for _, call := range capSrv.calls {
		if bytes.Contains(call.PhotoBytes, []byte("TESTTOKEN_SENTINEL_123")) {
			t.Errorf("图片字节含 token")
		}
		for _, v := range call.Fields {
			if strings.Contains(v, "TESTTOKEN_SENTINEL_123") {
				t.Errorf("TG 请求字段含 token：%q", v)
			}
		}
	}
}

func TestPaidCardRenderFailureFallsBackToText(t *testing.T) {
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	ctx := context.Background()
	paidbotSeedPlan(t, pool, 1, "Global 家庭版", `{"monthly_traffic_bytes": 1610612736000}`)
	now := time.Now()
	tg := int64(910202)
	paidbotSeedUser(t, pool, 1, "夏夜", &tg, true, nil)
	paidbotSeedSub(t, pool, 1, 1, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	oldRender := paidCardRenderFunc
	paidCardRenderFunc = func(in paidCardInput) ([]byte, paidCardLayout, error) {
		return nil, paidCardLayout{}, fmt.Errorf("boom")
	}
	t.Cleanup(func() { paidCardRenderFunc = oldRender })
	if err := b.sendVipCard(ctx, tg, tg); err != nil {
		t.Fatalf("渲染失败也应回落文字版、不报错，got %v", err)
	}
	if len(capSrv.photoCaptions()) != 0 {
		t.Errorf("渲染失败不应发图")
	}
	texts := capSrv.messageTexts()
	if len(texts) != 1 {
		t.Fatalf("渲染失败应恰好发 1 条文字版，methods=%v", capSrv.methods())
	}
	for _, want := range []string{"图片版暂时出不来，文字版如下", "Global 家庭版", "会员生效中"} {
		if !strings.Contains(texts[0], want) {
			t.Errorf("降级文字版缺 %q：%q", want, texts[0])
		}
	}
}

func TestPaidCardGroupRenderRefused(t *testing.T) {
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	ctx := context.Background()
	paidbotSeedPlan(t, pool, 1, "Global 家庭版", `{"monthly_traffic_bytes": 1610612736000}`)
	now := time.Now()
	tg := int64(910203)
	paidbotSeedUser(t, pool, 1, "群里的人", &tg, true, nil)
	paidbotSeedSub(t, pool, 1, 1, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	if err := b.sendVipCard(ctx, tg, -100123); err == nil {
		t.Errorf("群聊调 sendVipCard 应被拒")
	}
	if len(capSrv.calls) != 0 {
		t.Errorf("群聊拒绝不应发任何请求，got %v", capSrv.methods())
	}
}

// ---- /vip 走 sendVipCard：卡开关开 → 图，关 → 同文文字版 ----

func TestPaidCardVipHandlerPhotoPath(t *testing.T) {
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	ctx := context.Background()
	paidbotSeedPlan(t, pool, 1, "Global 国际版", `{"monthly_traffic_bytes": 536870912000}`)
	now := time.Now()
	tg := int64(910204)
	paidbotSeedUser(t, pool, 61, "卡开关", &tg, true, nil)
	paidbotSeedSub(t, pool, 61, 61, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	r := b.HandleVip(ctx, paidbotTGUser(tg), tg, "")
	if !r.Silent {
		t.Errorf("/vip 发图后应回 Silent（不再由 router 补发文字），got %+v", r)
	}
	// 第二批契约变更：一次 /vip 发两张卡（订阅卡＋钱包卡），
	// 第 1 张是订阅卡；钱包卡开关与订阅卡共用 paid_bot_card_enabled。
	if len(capSrv.photoCaptions()) != 2 {
		t.Fatalf("/vip 卡开关开时应发图，methods=%v", capSrv.methods())
	}
	photoCaption := capSrv.photoCaptions()[0]
	paidbotSetCfg(t, pool, "paid_bot_card_enabled", "false")
	r = b.HandleVip(ctx, paidbotTGUser(tg), tg, "")
	if !r.Silent {
		t.Errorf("/vip 文字版也应回 Silent，got %+v", r)
	}
	texts := capSrv.messageTexts()
	if len(texts) != 1 {
		t.Fatalf("/vip 卡开关关时应发文字版，methods=%v", capSrv.methods())
	}
	if texts[0] != photoCaption {
		t.Errorf("卡开关关了也应走同一文字版：\nphoto caption=%q\ntext=%q", photoCaption, texts[0])
	}
}

// ---- vip:refresh：图消息改 caption ----

func TestPaidCardVipRefreshEditsCaption(t *testing.T) {
	b, capSrv := paidcardBotWithCapture(t)
	pool := b.Pool
	ctx := context.Background()
	paidbotSeedPlan(t, pool, 1, "Global 国际版", `{"monthly_traffic_bytes": 536870912000}`)
	now := time.Now()
	tg := int64(910205)
	paidbotSeedUser(t, pool, 61, "刷新者", &tg, true, nil)
	paidbotSeedSub(t, pool, 61, 61, 1, now.AddDate(0, -1, 0), now.AddDate(0, 1, 0))
	r := b.HandleVip(ctx, paidbotTGUser(tg), tg, "")
	// 第二批契约变更：一次 /vip 发两张卡（订阅卡＋钱包卡）；
	// 刷新只改第 1 张（订阅卡）的 caption。
	if !r.Silent || len(capSrv.photoCaptions()) != 2 {
		t.Fatalf("/vip 应先发图，r=%+v captions=%v", r, capSrv.photoCaptions())
	}
	b.HandleCallback(ctx, map[string]any{
		"id": "cq-refresh", "data": "vip:refresh",
		"from":    map[string]any{"id": float64(tg)},
		"message": map[string]any{"chat": map[string]any{"id": float64(tg)}, "message_id": float64(1)},
	})
	found := false
	capSrv.mu.Lock()
	for _, call := range capSrv.calls {
		if call.Method == "editMessageCaption" &&
			strings.Contains(call.Fields["caption"], "会员生效中") {
			found = true
		}
	}
	capSrv.mu.Unlock()
	if !found {
		t.Errorf("vip:refresh 应改图 caption，methods=%v", capSrv.methods())
	}
}

// ---- 样张：7 张真图＋对照 HTML（PAIDBOT_SAMPLE_DIR 门控） ----

func TestPaidCardRenderSamples(t *testing.T) {
	paidcardEnsureFonts(t)
	dir := os.Getenv("PAIDBOT_SAMPLE_DIR")
	if dir == "" {
		t.Skip("PAIDBOT_SAMPLE_DIR not set")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir samples: %v", err)
	}
	now := paidcardNow()
	type sample struct {
		file  string
		label string
		data  paidVipCardData
	}
	quota := 1536 * paidcardGB
	samples := []sample{
		{"01-sub-active.png", "订阅 · 生效中", paidcardData(43, "Global 家庭版",
			paidcardTraffic(79.2, 1216*paidcardGB, quota, false))},
		{"02-sub-expiring.png", "订阅 · 将到期", paidcardData(5, "Global 家庭版",
			paidcardTraffic(79.2, 1216*paidcardGB, quota, false))},
		{"03-sub-expired.png", "订阅 · 已过期", func() paidVipCardData {
			gate := &paidGate{User: &BotUser{ID: 1, Username: "夏夜"}, Tier: paidTierNoSub,
				EffectiveID: 1, Sub: &paidSub{PlanID: 1, PlanName: "Global 家庭版",
					EndDate: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}, HasAnySub: true}
			return paidVipCardData{Gate: gate, BalanceCents: 1250, WalletURL: "https://www.aetrix.love/wallet"}
		}()},
		{"04-sub-none.png", "订阅 · 未订阅", func() paidVipCardData {
			gate := &paidGate{User: &BotUser{ID: 1, Username: "夏夜"}, Tier: paidTierNoSub,
				EffectiveID: 1, HasAnySub: false}
			return paidVipCardData{Gate: gate, BalanceCents: 1250, WalletURL: "https://www.aetrix.love/wallet"}
		}()},
		{"05-traffic-ok.png", "流量 · 充足（20%）", paidcardData(43, "Global 家庭版",
			paidcardTraffic(20, 300*paidcardGB, quota, false))},
		{"06-traffic-warn.png", "流量 · 将尽（82%）", paidcardData(43, "Global 家庭版",
			paidcardTraffic(82, 1256*paidcardGB, quota, false))},
		{"07-traffic-exhausted.png", "流量 · 已用完（100%）", paidcardData(43, "Global 家庭版",
			paidcardTraffic(100, quota, quota, true))},
	}
	var rows strings.Builder
	for _, s := range samples {
		in := paidCardInputFromData(s.data, now)
		pngBytes, _, err := renderPaidBotCard(in)
		if err != nil {
			t.Fatalf("sample %s: %v", s.file, err)
		}
		if err := os.WriteFile(filepath.Join(dir, s.file), pngBytes, 0o644); err != nil {
			t.Fatalf("write %s: %v", s.file, err)
		}
		rows.WriteString(fmt.Sprintf(
			"<figure><figcaption>%s</figcaption><img src=\"%s\" style=\"width:100%%\"></figure>\n",
			s.label, s.file))
	}
	html := "<!DOCTYPE html><html lang=\"zh-CN\"><head><meta charset=\"UTF-8\">" +
		"<title>公费服专属 bot · 状态卡样张对照</title><style>body{background:#17181d;color:#fff;" +
		"font-family:system-ui,sans-serif;max-width:720px;margin:0 auto;padding:24px 16px}" +
		"figure{margin:0 0 28px}figcaption{font-size:14px;margin-bottom:8px;color:rgba(255,255,255,.75)}</style>" +
		"</head><body><h1>状态卡样张对照（深色版，1024×646）</h1>" +
		"<p>示例数据：Global 家庭版、夏夜 · ID 1、到期 2027-01-21、余额 $12.50；" +
		"流量三卡用量 20%／82%／100%。</p>" + rows.String() + "</body></html>"
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(html), 0o644); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	// 样张文件清单写进测试日志，供完成报告逐张引用。
	for _, s := range samples {
		t.Logf("sample: %s (%s)", s.file, s.label)
	}
}

// ---- 小工具 ----

func jsonUnmarshalAll(r *http.Request, v *map[string]any) error {
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(r.Body); err != nil {
		return err
	}
	return json.Unmarshal(buf.Bytes(), v)
}
