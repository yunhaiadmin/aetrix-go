// paidcard.go 是公费服专属 bot P1 Slice B：状态卡渲染器（深色版）。
//
// 依据：设计稿 §6（字段、版式、状态徽、尺寸、缓存、隐私、触发时机、
// 验收）＋ §7（各功能状态表与 §7.7 主结论优先级），以及已定稿的
// 视觉 mockup（优先于设计稿文字版式图）。
// mockup 要点：1024×646（1.586）、卡面数值取自站内 AxMemberCard.vue
// 实测值、流量三态卡顶行徽跟着流量状态走。
//
// 只出深色 prism 版（站内缺省主题）；浅色版是 P3，渲染器预留主题
// 参数（paidCardInput.Theme，当前只认 "dark"）。
//
// 基底预渲染：115° 八段粉彩渐变＋sheen＋foil 斜纹＋bevel 环＋
// reflection，进程内画一次缓存在内存里当底图；每次请求只在底图
// 副本上叠字／条／徽。图字节不写磁盘、不进日志、不进通知历史表。
package tgbot

import (
	"bytes"
	"container/list"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	paidCardWidth  = 1024
	paidCardHeight = 646
	paidCardPad    = 77 // 32px @425 ×2.409
	paidCardRadius = 96 // 40px @425 ×2.409
)

const (
	paidCardFontBrand   = 39 // 16px @425
	paidCardFontChip    = 29 // 12px @425
	paidCardFontPlan    = 67 // 28px @425
	paidCardFontUser    = 33 // 13.5px @425
	paidCardFontFamily  = 31 // 13px @425
	paidCardFontTraffic = 33
	paidCardFontReset   = 31
	paidCardFontExpiry  = 34 // 14px @425
	paidCardFontBalance = 29 // 12px @425
)

const (
	paidCardChipHeight = 53 // 22px @425
	paidCardChipHPad   = 22 // 9px @425
	paidCardLogoW      = 58 // 24px @425
	paidCardLogoH      = 55 // 23px @425
	paidCardBarHeight  = 24 // 10px @425
	// 吉祥物（2026-12-10 用户三选一挑定熊猫；mockup .mascot，1cqw=10.24px）：
	paidCardMascotSize   = 74 // 7.2cqw 盒
	paidCardMascotLeft   = 47 // 4.6cqw：三角标左侧探出
	paidCardMascotBottom = 4  // 0.4cqw：底部低于三角标
)

var (
	paidCardWhite = color.RGBA{255, 255, 255, 255}
	// 注意：color.RGBA 是预乘类型，半透明值必须写预乘后的分量
	// （如白 .55 → 140,140,140,140）；写 {255,255,255,140} 会在
	// Uniform＋DrawMask 里把字芯算成近黑（2026-12-09 样张实证）。
	paidCardWhite55  = color.RGBA{140, 140, 140, 140}    // 白 .55
	paidCardWhite45  = color.RGBA{115, 115, 115, 115}    // 白 .45
	paidCardWhite80  = color.RGBA{204, 204, 204, 204}    // 白 .8
	paidCardWhite85  = color.RGBA{217, 217, 217, 217}    // 白 .85（第二批成员行）
	paidCardLightRed = color.RGBA{0xf8, 0x71, 0x71, 255} // 成员「已停用」浅红（mockup part2 推断）
	paidCardGreen    = color.RGBA{0x16, 0xa3, 0x4a, 255} // --ax-dot-ok
	paidCardAmber    = color.RGBA{0xf5, 0x9e, 0x0b, 255} // --ax-dot-doing
	paidCardRed      = color.RGBA{0xdc, 0x26, 0x26, 255} // --ax-dot-bad
)

// ---- 徽样式 ----

type paidCardBadgeStyle int

const (
	paidCardBadgeOK paidCardBadgeStyle = iota
	paidCardBadgeWarn
	paidCardBadgeBad
	paidCardBadgeIdle
	paidCardBadgeHollow
	// paidCardBadgeDoing 是第二批新增的蓝徽（mockup part2 推断：
	// 底 #dbeafe、字 #1d4ed8，按琥珀徽实测款同构）。
	paidCardBadgeDoing
)

// paidCardBadgeStyleFor 把主结论文案映射到徽样式（§6.3＋§7.7；
// 第二批文案见 paid-bot-card-mockup-part2.html）。
func paidCardBadgeStyleFor(badge string) paidCardBadgeStyle {
	switch {
	case badge == "有效" || badge == "已上架" || badge == "余额正常":
		return paidCardBadgeOK
	case badge == "流量用完" || badge == "未通过" || badge == "有成员异常":
		return paidCardBadgeBad
	case badge == "流量将尽" || badge == "待处理" || badge == "待回复" ||
		badge == "余额不足" || badge == "待支付":
		return paidCardBadgeWarn
	case badge == "已过期" || badge == "已撤回" || badge == "已关闭" ||
		badge == "名额已满":
		return paidCardBadgeIdle
	case badge == "未订阅":
		return paidCardBadgeHollow
	case badge == "进行中" || badge == "已回复":
		return paidCardBadgeDoing
	case strings.HasPrefix(badge, "剩 "):
		return paidCardBadgeWarn
	case strings.HasPrefix(badge, "还可加 "):
		return paidCardBadgeOK
	default:
		return paidCardBadgeIdle
	}
}

// paidCardChipColors 是徽的底色/字色（mockup：琥珀款为 AxChip member
// 变体实测，其余三色按同一「浅底＋深字」构造）。
func paidCardChipColors(style paidCardBadgeStyle) (bg, fg color.RGBA, hollow bool) {
	switch style {
	case paidCardBadgeOK:
		return color.RGBA{0xdc, 0xfc, 0xe7, 255}, color.RGBA{0x15, 0x80, 0x3d, 255}, false
	case paidCardBadgeWarn:
		return color.RGBA{0xfe, 0xf3, 0xc7, 255}, color.RGBA{0xb4, 0x53, 0x09, 255}, false
	case paidCardBadgeBad:
		return color.RGBA{0xfe, 0xe2, 0xe2, 255}, color.RGBA{0xb9, 0x1c, 0x1c, 255}, false
	case paidCardBadgeDoing:
		return color.RGBA{0xdb, 0xea, 0xfe, 255}, color.RGBA{0x1d, 0x4e, 0xd8, 255}, false
	case paidCardBadgeHollow:
		return color.RGBA{}, paidCardWhite80, true
	default: // idle
		return color.RGBA{0xf3, 0xf4, 0xf6, 255}, color.RGBA{0x4b, 0x55, 0x63, 255}, false
	}
}

// ---- 输入与版式 ----

type paidCardInput struct {
	Theme            string // "dark"（P1 只出深色；浅色是 P3，预留参数）
	PlanName         string
	PlanDim          bool // 已过期：套餐名置灰
	UserLine         string
	FamilyLine       string // "" = 不画
	HasTraffic       bool
	UsedPct          float64
	TrafficExhausted bool
	Remaining        int64
	Quota            int64
	ResetDate        time.Time
	ExpiryLine       string
	ExpiryWarn       bool // 将到期：到期行琥珀色
	BalanceCents     int64
	Badge            string
	BadgeStyle       paidCardBadgeStyle
	WarnPct          int // 流量「将尽」阈值（0 → 80）
	// ---- 第二批（求片/工单/家庭/钱包）通用行 ----
	PlanWarn       bool               // 主标题琥珀（钱包余额不足）
	ExpiryDim      bool               // 到期行置灰（终态卡：已撤回/已关闭）
	HideExpiryRow  bool               // 不画到期行（家庭卡）
	BalanceLine    string             // 非空时替代默认「钱包余额 $X.XX」行（操作提示行）
	HideBalanceRow bool               // 不画最后一行（已撤回卡无操作提示）
	ExtraRows      []paidCardExtraRow // 画在 family 行之后（家庭成员行）
}

// paidCardExtraRow 是 family 行之后的一行（家庭成员行）：
// Text 全文画白 .85；BadSuffix 非空时，行尾这段字改画浅红
// （mockup part2 推断：成员「已停用」浅红 #f87171）。
type paidCardExtraRow struct {
	Text      string
	BadSuffix string
}

type paidCardLayout struct {
	Chip          image.Rectangle
	Bar           image.Rectangle // 无流量行时为空
	BarFill       image.Rectangle
	UserLine      string
	UserLineWidth float64
	// 第二批：实画的各行文案（测试断言用；P1 只填 UserLine）。
	PlanLine    string
	FamilyLine  string
	ExpiryLine  string
	BalanceLine string
	ExtraRows   []string
}

// paidWarnPctOrDefault 是流量「将尽」阈值归一化（0/越界 → 缺省 80）。
func paidWarnPctOrDefault(p int) int {
	if p <= 0 || p >= 100 {
		return 80
	}
	return p
}

// paidCardInputFromData 把 Slice A 的卡数据映射成渲染输入
// （徽按 §7.7 主结论优先级取；到期行精确到日）。
func paidCardInputFromData(d paidVipCardData, now time.Time) paidCardInput {
	gate := d.Gate
	warnPct := paidWarnPctOrDefault(d.WarnPct)
	badge, _ := vipMainConclusion(gate, d.Traffic, now, warnPct)
	in := paidCardInput{
		Theme:        "dark",
		Badge:        badge,
		BadgeStyle:   paidCardBadgeStyleFor(badge),
		BalanceCents: d.BalanceCents,
		WarnPct:      warnPct,
	}
	if gate != nil && gate.Sub != nil {
		in.PlanName = gate.Sub.PlanName
	} else {
		in.PlanName = "尚未订阅"
	}
	in.PlanDim = badge == "已过期"
	if gate != nil && gate.User != nil {
		line := gate.User.Username + " · ID " + strconv.FormatInt(gate.User.ID, 10)
		if f := posterFonts.face(paidCardFontUser, false); f != nil {
			line = posterFitText(f, line, float64(paidCardWidth-2*paidCardPad))
		}
		in.UserLine = line
	}
	if gate != nil {
		if gate.IsSubAccount {
			in.FamilyLine = "家庭版 · 子账号（归属：" + gate.ParentName + "）"
		} else if gate.Tier == paidTierActive && strings.Contains(in.PlanName, "家庭") {
			in.FamilyLine = "家庭版 · 主账号"
		}
	}
	if gate != nil && gate.Tier == paidTierActive && d.Traffic != nil && d.Traffic.HasQuota {
		in.HasTraffic = true
		in.UsedPct = d.Traffic.UsedPct
		in.TrafficExhausted = d.Traffic.Exhausted
		in.Remaining = d.Traffic.Remaining
		in.Quota = d.Traffic.Quota
		in.ResetDate = d.Traffic.ResetDate
	}
	if gate != nil {
		switch {
		case gate.Tier == paidTierActive && gate.Sub != nil:
			days := paidDaysUntil(gate.Sub.EndDate, now)
			if days <= 0 {
				in.ExpiryLine = "已于 " + gate.Sub.EndDate.Format("2006-01-02") + " 到期"
			} else {
				in.ExpiryLine = "到期 " + gate.Sub.EndDate.Format("2006-01-02") + " · 剩余 " +
					strconv.Itoa(days) + " 天"
				in.ExpiryWarn = strings.HasPrefix(badge, "剩 ")
			}
		case gate.Sub != nil:
			in.ExpiryLine = "已于 " + gate.Sub.EndDate.Format("2006-01-02") + " 到期"
		default:
			in.ExpiryLine = "订阅后即可观看"
		}
	} else {
		in.ExpiryLine = "订阅后即可观看"
	}
	return in
}

// ---- oklch → sRGB（mockup 深色 prism 色标是 oklch） ----

func oklchToRGBA(l, c, hDeg float64) color.RGBA {
	h := hDeg * math.Pi / 180
	a := c * math.Cos(h)
	b := c * math.Sin(h)
	l_ := l + 0.3963377774*a + 0.2158037573*b
	m_ := l - 0.1055613458*a - 0.0638541728*b
	s_ := l - 0.0894841775*a - 1.2914855480*b
	l_, m_, s_ = l_*l_*l_, m_*m_*m_, s_*s_*s_
	r := +4.0767416621*l_ - 3.3077115913*m_ + 0.2309699292*s_
	g := -1.2684380046*l_ + 2.6097574011*m_ - 0.3413193965*s_
	bl := -0.0041960863*l_ - 0.7034186147*m_ + 1.7076147010*s_
	toSRGB := func(v float64) uint8 {
		v = math.Max(0, math.Min(1, v))
		if v <= 0.0031308 {
			v = 12.92 * v
		} else {
			v = 1.055*math.Pow(v, 1.0/2.4) - 0.055
		}
		return uint8(math.Round(v * 255))
	}
	return color.RGBA{toSRGB(r), toSRGB(g), toSRGB(bl), 255}
}

// ---- 斜向渐变 ----

type paidGradStop struct {
	Offset float64
	Color  color.RGBA
}

type paidAlphaStop struct {
	Offset float64
	Alpha  float64 // 白覆膜透明度 0..1
}

// paidDiagT 是像素沿 angle 方向的归一化投影（CSS 线性渐变角口径：
// 0° 朝上、90° 朝右；投影在包围盒四角的 min..max 之间归一化）。
func paidDiagT(x, y int, angleDeg float64, w, h int) float64 {
	rad := angleDeg * math.Pi / 180
	dx, dy := math.Sin(rad), -math.Cos(rad)
	corners := [4]float64{0, float64(w) * dx, float64(h) * dy, float64(w)*dx + float64(h)*dy}
	mn, mx := corners[0], corners[0]
	for _, v := range corners {
		if v < mn {
			mn = v
		}
		if v > mx {
			mx = v
		}
	}
	if mx <= mn {
		return 0
	}
	return (float64(x)*dx + float64(y)*dy - mn) / (mx - mn)
}

func paidLerpColorStops(stops []paidGradStop, t float64) color.RGBA {
	if len(stops) == 0 {
		return color.RGBA{}
	}
	if t <= stops[0].Offset {
		return stops[0].Color
	}
	if t >= stops[len(stops)-1].Offset {
		return stops[len(stops)-1].Color
	}
	for i := 0; i+1 < len(stops); i++ {
		a, b := stops[i], stops[i+1]
		if t >= a.Offset && t <= b.Offset {
			span := b.Offset - a.Offset
			f := 0.0
			if span > 0 {
				f = (t - a.Offset) / span
			}
			return lerpColor(a.Color, b.Color, f)
		}
	}
	return stops[len(stops)-1].Color
}

func paidLerpAlphaStops(stops []paidAlphaStop, t float64) float64 {
	if len(stops) == 0 {
		return 0
	}
	if t <= stops[0].Offset {
		return stops[0].Alpha
	}
	if t >= stops[len(stops)-1].Offset {
		return stops[len(stops)-1].Alpha
	}
	for i := 0; i+1 < len(stops); i++ {
		a, b := stops[i], stops[i+1]
		if t >= a.Offset && t <= b.Offset {
			span := b.Offset - a.Offset
			if span <= 0 {
				return b.Alpha
			}
			return a.Alpha + (b.Alpha-a.Alpha)*(t-a.Offset)/span
		}
	}
	return stops[len(stops)-1].Alpha
}

func paidBlendWhite(img *image.RGBA, x, y int, alpha float64) {
	if alpha <= 0 {
		return
	}
	if alpha > 1 {
		alpha = 1
	}
	c := img.RGBAAt(x, y)
	img.SetRGBA(x, y, color.RGBA{
		uint8(float64(c.R) + (255-float64(c.R))*alpha),
		uint8(float64(c.G) + (255-float64(c.G))*alpha),
		uint8(float64(c.B) + (255-float64(c.B))*alpha),
		255,
	})
}

// paidRoundRectSDF 是圆角矩形有向距离（内负外正，像素中心取样）。
func paidRoundRectSDF(x, y, x0, y0, x1, y1, r float64) float64 {
	cx, cy := (x0+x1)/2, (y0+y1)/2
	hx, hy := (x1-x0)/2, (y1-y0)/2
	qx := math.Abs(x-cx) - (hx - r)
	qy := math.Abs(y-cy) - (hy - r)
	ox, oy := math.Max(qx, 0), math.Max(qy, 0)
	return math.Hypot(ox, oy) + math.Min(math.Max(qx, qy), 0) - r
}

// ---- 基底预渲染（进程内画一次） ----

// paidDarkPrismStops 是深色 prism 底（mockup 实测 oklch 色标，115°）。
func paidDarkPrismStops() []paidGradStop {
	return []paidGradStop{
		{0, oklchToRGBA(.38, .13, 62)},
		{.22, oklchToRGBA(.40, .14, 24)},
		{.42, oklchToRGBA(.43, .14, 302)},
		{.60, oklchToRGBA(.45, .14, 258)},
		{.78, oklchToRGBA(.48, .14, 232)},
		{1, oklchToRGBA(.50, .13, 175)},
	}
}

func paidBuildBase() *image.RGBA {
	w, h := paidCardWidth, paidCardHeight
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	stops := paidDarkPrismStops()
	// 115° 八段（实测六段色标）粉彩渐变。
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, paidLerpColorStops(stops, paidDiagT(x, y, 115, w, h)))
		}
	}
	// reflection（105° 微光带）。
	refl := []paidAlphaStop{{0, 0}, {.36, .008}, {.44, .012}, {.51, .004}, {.62, 0}}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			paidBlendWhite(img, x, y, paidLerpAlphaStops(refl, paidDiagT(x, y, 105, w, h)))
		}
	}
	// sheen（160° 白覆膜）。
	sheen := []paidAlphaStop{{0, .24}, {.24, .07}, {.44, 0}}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			paidBlendWhite(img, x, y, paidLerpAlphaStops(sheen, paidDiagT(x, y, 160, w, h)))
		}
	}
	// foil（115° 细斜纹，周期 13.2px、白线段 10.9–13.2px、透明度 .12）。
	rad := 115 * math.Pi / 180
	fdx, fdy := math.Sin(rad), -math.Cos(rad)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			p := float64(x)*fdx + float64(y)*fdy
			m := math.Mod(p, 13.2)
			if m < 0 {
				m += 13.2
			}
			if m >= 10.9 {
				paidBlendWhite(img, x, y, .12)
			}
		}
	}
	// bevel（145° 斜光环，3.6px）＋ 1px 白 .04 边框；随后圆角外裁透明。
	bevel := []paidAlphaStop{{0, .50}, {.30, .12}, {.68, .03}, {1, .25}}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			d := paidRoundRectSDF(float64(x)+.5, float64(y)+.5,
				0, 0, float64(w), float64(h), float64(paidCardRadius))
			if d > 0 {
				img.SetRGBA(x, y, color.RGBA{0, 0, 0, 0})
				continue
			}
			if d >= -3.6 {
				a := paidLerpAlphaStops(bevel, paidDiagT(x, y, 145, w, h))
				if d >= -1 && a < .04 {
					a = .04
				}
				paidBlendWhite(img, x, y, a)
			}
		}
	}
	return img
}

var (
	paidCardBaseOnce sync.Once
	paidCardBaseImg  *image.RGBA
)

// paidCardBaseImage 回底图（懒初始化一次；首张卡渲染时画，
// 之后全进程复用——等价于「启动时画一次」的成本口径）。
func paidCardBaseImage() (*image.RGBA, error) {
	paidCardBaseOnce.Do(func() {
		paidCardBaseImg = paidBuildBase()
	})
	if paidCardBaseImg == nil {
		return nil, fmt.Errorf("paid card: base image unavailable")
	}
	return paidCardBaseImg, nil
}

// paidBlendRoundRect 以白覆膜画圆角矩形（与底图混合、保持不透明）。
// 注意：不要用 fillRoundRect + 半透明 color.RGBA 写轨道——SetRGBA
// 会把不透明底图像素替换成半透明像素，PNG 里留下透明像素，
// 在 TG 里观感随聊天背景变。
func paidBlendRoundRect(img *image.RGBA, x0, y0, x1, y1, radius int, alpha float64) {
	for y := y0; y <= y1; y++ {
		for x := x0; x <= x1; x++ {
			if !inRoundRect(x, y, x0, y0, x1, y1, radius) {
				continue
			}
			paidBlendWhite(img, x, y, alpha)
		}
	}
}

// ---- 彩虹三角标（BrandMark play 变体，24×23 @425） ----

var paidLogoStops = []paidGradStop{
	{0, color.RGBA{0xff, 0x24, 0x42, 255}},
	{.25, color.RGBA{0xff, 0x8a, 0x1e, 255}},
	{.45, color.RGBA{0xff, 0xcf, 0x00, 255}},
	{.62, color.RGBA{0x2e, 0xcc, 0x40, 255}},
	{.80, color.RGBA{0x24, 0x78, 0xff, 255}},
	{1, color.RGBA{0x8a, 0x2b, 0xe2, 255}},
}

func paidInTriangle(px, py float64, ax, ay, bx, by, cx, cy float64) bool {
	sign := func(x1, y1, x2, y2, x3, y3 float64) float64 {
		return (x1-x3)*(y2-y3) - (x2-x3)*(y1-y3)
	}
	d1 := sign(px, py, ax, ay, bx, by)
	d2 := sign(px, py, bx, by, cx, cy)
	d3 := sign(px, py, cx, cy, ax, ay)
	neg := (d1 < 0) || (d2 < 0) || (d3 < 0)
	pos := (d1 > 0) || (d2 > 0) || (d3 > 0)
	return !(neg && pos)
}

func paidDrawLogo(img *image.RGBA, x0, y0, w, h int) {
	ax, ay := float64(x0)+0.325*float64(w), float64(y0)
	bx, by := float64(x0), float64(y0+h)
	cx, cy := float64(x0+w), float64(y0)+0.374*float64(h)
	for y := y0; y < y0+h; y++ {
		for x := x0; x < x0+w; x++ {
			if !paidInTriangle(float64(x)+.5, float64(y)+.5, ax, ay, bx, by, cx, cy) {
				continue
			}
			t := 0.0
			if w > 1 {
				t = float64(x-x0) / float64(w-1)
			}
			img.SetRGBA(x, y, paidLerpColorStops(paidLogoStops, t))
		}
	}
}

// paidDrawPandaMascot 画熊猫吉祥物（viewBox 0 0 100 100，按 size 等比缩放）。
// 与 /tmp/mockup-panda.html 的 PANDA 常量、磁盘现行 part2 mockup 一致：
// 耳 #2B2B33；脸白→#E9EEF2 竖渐变＋浅灰描边；眼罩左 rotate(-18)、右 rotate(18)；
// 眼光白；鼻＋嘴 #2B2B33；腮红 #FF9EB0 .45。半透明色预混成实色画进临时层，
// 再 blendOver（避免半透明像素进最终 PNG）；投影用剪影 boxBlur 下移 3px
// （mockup drop-shadow 0 0.25cqw 0.45cqw rgba(0,0,0,.35)）。
func paidDrawPandaMascot(img *image.RGBA, x0, y0, size int) {
	if size <= 0 {
		return
	}
	s := float64(size) / 100
	pi := func(v float64) int { return int(math.Round(v * s)) }
	dark := color.RGBA{0x2B, 0x2B, 0x33, 255}
	white := color.RGBA{255, 255, 255, 255}
	tmp := image.NewRGBA(image.Rect(0, 0, size, size))
	// 耳：圆心 (24,26)/(76,26)，r11。
	fillEllipse(tmp, pi(13), pi(15), pi(35), pi(37), dark)
	fillEllipse(tmp, pi(65), pi(15), pi(87), pi(37), dark)
	// 脸：圆心 (50,58) r34，竖渐变（逐像素，与 paidDrawLogo 同做法）。
	cx, cy, r := 50.0*s, 58.0*s, 34.0*s
	faceTop := color.RGBA{255, 255, 255, 255}
	faceBottom := color.RGBA{0xE9, 0xEE, 0xF2, 255}
	for y := int(cy - r); y <= int(cy+r); y++ {
		for x := int(cx - r); x <= int(cx+r); x++ {
			dx := (float64(x) + .5 - cx) / r
			dy := (float64(y) + .5 - cy) / r
			if dx*dx+dy*dy > 1 {
				continue
			}
			t := (float64(y) + .5 - (cy - r)) / (2 * r)
			tmp.SetRGBA(x, y, lerpColor(faceTop, faceBottom, t))
		}
	}
	// 脸描边：rgba(43,43,51,.15) 2px，预混白 85% 得浅灰（mockup 同色）。
	strokeEllipse(tmp, int(cx-r), int(cy-r), int(cx+r), int(cy+r),
		color.RGBA{0xDF, 0xDF, 0xE0, 255}, 2)
	// 眼罩：椭圆 rx8 ry11，中心 (36,56)/(64,56)；SVG 左 rotate(-18)、右 rotate(18)。
	paidFillRotatedEllipse(tmp, 36*s, 56*s, 8*s, 11*s, -18, dark)
	paidFillRotatedEllipse(tmp, 64*s, 56*s, 8*s, 11*s, 18, dark)
	// 眼光：白圆 r2.6，圆心 (38,53)/(62,53)。
	fillEllipse(tmp, pi(35.4), pi(50.4), pi(40.6), pi(55.6), white)
	fillEllipse(tmp, pi(59.4), pi(50.4), pi(64.6), pi(55.6), white)
	// 鼻：椭圆 rx5 ry3.6，中心 (50,70)。
	fillEllipse(tmp, pi(45), pi(66.4), pi(55), pi(73.6), dark)
	// 嘴：M50,74 q0,4 -4,4 与 M50,74 q0,4 4,4，2px 线。
	paidQuadCurve(tmp, 50*s, 74*s, 50*s, 78*s, 46*s, 78*s, dark)
	paidQuadCurve(tmp, 50*s, 74*s, 50*s, 78*s, 54*s, 78*s, dark)
	// 腮红：#FF9EB0 .45，预混白 55% 得 #FFD3DB；椭圆 rx5 ry3，中心 (28,68)/(72,68)。
	blush := color.RGBA{255, 211, 219, 255}
	fillEllipse(tmp, pi(23), pi(65), pi(33), pi(71), blush)
	fillEllipse(tmp, pi(67), pi(65), pi(77), pi(71), blush)
	// 投影：剪影黑 .35 → boxBlur(2) → 下移 3px。
	shadow := image.NewRGBA(tmp.Bounds())
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			if a := tmp.RGBAAt(x, y).A; a > 0 {
				shadow.SetRGBA(x, y, color.RGBA{0, 0, 0, uint8(float64(a) * 0.35)})
			}
		}
	}
	blendOver(img, boxBlur(shadow, 2), x0, y0+3)
	blendOver(img, tmp, x0, y0)
}

// paidFillRotatedEllipse 画旋转椭圆：angleDeg 正角＝屏上顺时针
// （与 SVG rotate 同向；左眼罩 -18、右眼罩 +18）。
func paidFillRotatedEllipse(img *image.RGBA, cx, cy, rx, ry, angleDeg float64, c color.RGBA) {
	if rx <= 0 || ry <= 0 {
		return
	}
	rad := angleDeg * math.Pi / 180
	cosA, sinA := math.Cos(rad), math.Sin(rad)
	ext := math.Max(rx, ry)
	for y := int(cy - ext - 1); y <= int(cy+ext+1); y++ {
		for x := int(cx - ext - 1); x <= int(cx+ext+1); x++ {
			dx := float64(x) + .5 - cx
			dy := float64(y) + .5 - cy
			u := dx*cosA + dy*sinA
			v := -dx*sinA + dy*cosA
			if (u*u)/(rx*rx)+(v*v)/(ry*ry) <= 1 {
				img.SetRGBA(x, y, c)
			}
		}
	}
}

// paidQuadCurve 沿二次贝塞尔采样画 2px 线（嘴）。
func paidQuadCurve(img *image.RGBA, x0, y0, cx, cy, x1, y1 float64, c color.RGBA) {
	const steps = 16
	for i := 0; i <= steps; i++ {
		t := float64(i) / steps
		mt := 1 - t
		x := mt*mt*x0 + 2*mt*t*cx + t*t*x1
		y := mt*mt*y0 + 2*mt*t*cy + t*t*y1
		ix, iy := int(math.Round(x)), int(math.Round(y))
		fillEllipse(img, ix-1, iy-1, ix+1, iy+1, c)
	}
}

// ---- 渲染 ----

// paidCardRenderFunc 是渲染入口（测试可替换以演练失败降级）。
var paidCardRenderFunc = renderPaidBotCard

func renderPaidBotCard(in paidCardInput) ([]byte, paidCardLayout, error) {
	var layout paidCardLayout
	// 字体缺失即失败（调用方回落文字版；缺字体本身是部署门禁）。
	brandFace := posterFonts.face(paidCardFontBrand, true)
	chipFace := posterFonts.face(paidCardFontChip, true)
	planFace := posterFonts.face(paidCardFontPlan, true)
	userFace := posterFonts.face(paidCardFontUser, false)
	familyFace := posterFonts.face(paidCardFontFamily, false)
	trafficFace := posterFonts.face(paidCardFontTraffic, false)
	resetFace := posterFonts.face(paidCardFontReset, false)
	expiryFace := posterFonts.face(paidCardFontExpiry, false)
	balanceFace := posterFonts.face(paidCardFontBalance, false)
	for name, f := range map[string]interface{}{
		"brand": brandFace, "chip": chipFace, "plan": planFace,
		"user": userFace, "family": familyFace, "traffic": trafficFace,
		"reset": resetFace, "expiry": expiryFace, "balance": balanceFace,
	} {
		if f == nil {
			return nil, layout, fmt.Errorf("paid card: font %s unavailable", name)
		}
	}
	base, err := paidCardBaseImage()
	if err != nil {
		return nil, layout, err
	}
	img := image.NewRGBA(image.Rect(0, 0, paidCardWidth, paidCardHeight))
	draw.Draw(img, img.Bounds(), base, image.Point{}, draw.Src)

	// ---- 顶行：品牌＋状态徽（左）、彩虹三角标（右） ----
	posterDrawText(img, "Aetrix", brandFace, paidCardPad, paidCardPad, paidCardWhite)
	brandW := posterMeasure(brandFace, "Aetrix")
	chipTextW := posterMeasure(chipFace, in.Badge)
	chipW := int(math.Ceil(chipTextW)) + 2*paidCardChipHPad
	chipX := paidCardPad + int(math.Ceil(brandW)) + paidCardChipHPad
	chipRect := image.Rect(chipX, paidCardPad, chipX+chipW, paidCardPad+paidCardChipHeight)
	layout.Chip = chipRect
	bg, fg, hollow := paidCardChipColors(in.BadgeStyle)
	if hollow {
		// 空心描边：2px 环（SDF 口径，与 bevel 同做法）。
		for y := chipRect.Min.Y; y < chipRect.Max.Y; y++ {
			for x := chipRect.Min.X; x < chipRect.Max.X; x++ {
				d := paidRoundRectSDF(float64(x)+.5, float64(y)+.5,
					float64(chipRect.Min.X), float64(chipRect.Min.Y),
					float64(chipRect.Max.X), float64(chipRect.Max.Y),
					float64(paidCardChipHeight)/2)
				if d <= 0 && d >= -2 {
					paidBlendWhite(img, x, y, .5)
				}
			}
		}
	} else {
		fillRoundRect(img, chipRect.Min.X, chipRect.Min.Y, chipRect.Max.X-1, chipRect.Max.Y-1,
			paidCardChipHeight/2, bg)
	}
	posterDrawTextCenter(img, in.Badge, chipFace,
		float64(chipRect.Min.X+chipRect.Dx()/2), float64(chipRect.Min.Y+chipRect.Dy()/2), fg)
	// 吉祥物（2026-12-10 用户挑定熊猫）：藏在三角标后方探头，先画
	// （z-index 0），三角标后画盖住其右侧约三成（mockup .mascot）。
	paidDrawPandaMascot(img,
		paidCardWidth-paidCardPad-paidCardLogoW-paidCardMascotLeft,
		paidCardPad+paidCardLogoH+paidCardMascotBottom-paidCardMascotSize,
		paidCardMascotSize)
	paidDrawLogo(img, paidCardWidth-paidCardPad-paidCardLogoW, paidCardPad,
		paidCardLogoW, paidCardLogoH)

	// ---- 底部块：自下而上锚定（mockup 行间距：6px→14、10px→24、5px→12） ----
	type row struct {
		kind      string
		height    int
		marginTop int
	}
	rows := []row{{"plan", 74, 0}, {"user", 43, 14}}
	if in.FamilyLine != "" {
		rows = append(rows, row{"family", 40, 14})
	}
	for range in.ExtraRows {
		rows = append(rows, row{"extra", 40, 14})
	}
	if in.HasTraffic {
		rows = append(rows, row{"traffic", 43, 24}, row{"reset", 40, 12})
	}
	if !in.HideExpiryRow {
		rows = append(rows, row{"expiry", 44, 24})
	}
	if !in.HideBalanceRow {
		rows = append(rows, row{"balance", 38, 12})
	}
	total := 0
	for _, r := range rows {
		total += r.height + r.marginTop
	}
	y := paidCardHeight - paidCardPad - total
	// 流量条几何（行内算一次，供 reset 行缩进与 layout 复用）。
	trafficNum := ""
	barX0, barX1 := 0, 0
	if in.HasTraffic {
		trafficNum = "剩余 " + formatPaidBytes(in.Remaining) + " / " + formatPaidBytes(in.Quota)
		labelW := posterMeasure(trafficFace, "流量")
		numW := posterMeasure(trafficFace, trafficNum)
		barX0 = paidCardPad + int(math.Ceil(labelW)) + 19
		barX1 = paidCardWidth - paidCardPad - int(math.Ceil(numW)) - 19
	}
	extraIdx := 0
	for _, r := range rows {
		y += r.marginTop
		fy := float64(y)
		switch r.kind {
		case "plan":
			c := paidCardWhite
			switch {
			case in.PlanWarn:
				c = paidCardAmber
			case in.PlanDim:
				c = paidCardWhite55
			}
			fitted := posterFitText(planFace, in.PlanName, float64(paidCardWidth-2*paidCardPad))
			layout.PlanLine = fitted
			posterDrawText(img, fitted, planFace, paidCardPad, fy, c)
		case "user":
			fitted := posterFitText(userFace, in.UserLine, float64(paidCardWidth-2*paidCardPad))
			layout.UserLine = fitted
			layout.UserLineWidth = posterMeasure(userFace, fitted)
			posterDrawText(img, fitted, userFace, paidCardPad, fy, paidCardWhite55)
		case "family":
			fitted := posterFitText(familyFace, in.FamilyLine, float64(paidCardWidth-2*paidCardPad))
			layout.FamilyLine = fitted
			posterDrawText(img, fitted, familyFace, paidCardPad, fy, paidCardWhite55)
		case "extra":
			er := in.ExtraRows[extraIdx]
			extraIdx++
			fitted := posterFitText(userFace, er.Text, float64(paidCardWidth-2*paidCardPad))
			layout.ExtraRows = append(layout.ExtraRows, fitted)
			posterDrawText(img, fitted, userFace, paidCardPad, fy, paidCardWhite85)
			if er.BadSuffix != "" && strings.HasSuffix(fitted, er.BadSuffix) {
				prefix := strings.TrimSuffix(fitted, er.BadSuffix)
				prefixW := posterMeasure(userFace, prefix)
				posterDrawText(img, er.BadSuffix, userFace, float64(paidCardPad)+prefixW, fy, paidCardLightRed)
			}
		case "traffic":
			posterDrawText(img, "流量", trafficFace, paidCardPad, fy, paidCardWhite55)
			barY := y + (43-paidCardBarHeight)/2
			barRect := image.Rect(barX0, barY, barX1, barY+paidCardBarHeight)
			layout.Bar = barRect
			paidBlendRoundRect(img, barRect.Min.X, barRect.Min.Y, barRect.Max.X-1, barRect.Max.Y-1,
				paidCardBarHeight/2, .14)
			pct := in.UsedPct
			if pct < 0 {
				pct = 0
			}
			if pct > 100 {
				pct = 100
			}
			fillW := int(math.Round(float64(barRect.Dx()) * pct / 100))
			var fillColor color.RGBA
			numColor := paidCardWhite
			switch {
			case in.TrafficExhausted:
				fillColor = paidCardRed
			case pct >= float64(paidWarnPctOrDefault(in.WarnPct)):
				fillColor = paidCardAmber
				numColor = paidCardAmber
			default:
				fillColor = paidCardGreen
			}
			if fillW > 0 {
				fillRect := image.Rect(barRect.Min.X, barRect.Min.Y,
					barRect.Min.X+fillW, barRect.Max.Y)
				layout.BarFill = fillRect
				fillRoundRect(img, fillRect.Min.X, fillRect.Min.Y, fillRect.Max.X-1, fillRect.Max.Y-1,
					paidCardBarHeight/2, fillColor)
			}
			numW := posterMeasure(trafficFace, trafficNum)
			posterDrawText(img, trafficNum, trafficFace,
				float64(paidCardWidth-paidCardPad)-numW, fy, numColor)
		case "reset":
			posterDrawText(img, "本月流量 "+in.ResetDate.Format("01-02")+" 重置",
				resetFace, float64(barX0), fy, paidCardWhite55)
		case "expiry":
			c := paidCardWhite
			switch {
			case in.ExpiryWarn:
				c = paidCardAmber
			case in.ExpiryDim:
				c = paidCardWhite55
			case in.Badge == "已过期" || in.Badge == "未订阅":
				c = paidCardWhite55
			}
			fitted := posterFitText(expiryFace, in.ExpiryLine, float64(paidCardWidth-2*paidCardPad))
			layout.ExpiryLine = fitted
			posterDrawText(img, fitted, expiryFace, paidCardPad, fy, c)
		case "balance":
			if in.BalanceLine != "" {
				fitted := posterFitText(balanceFace, in.BalanceLine, float64(paidCardWidth-2*paidCardPad))
				layout.BalanceLine = fitted
				posterDrawText(img, fitted, balanceFace, paidCardPad, fy, paidCardWhite45)
				break
			}
			layout.BalanceLine = "钱包余额 " + formatPaidMoney(in.BalanceCents)
			posterDrawText(img, layout.BalanceLine,
				balanceFace, paidCardPad, fy, paidCardWhite45)
		}
		y += r.height
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, layout, err
	}
	return buf.Bytes(), layout, nil
}

// ---- 指纹与缓存（§6.6） ----

// paidCardFingerprint 是缓存指纹：plan_id + end_date + 流量
// used_bytes 按 100MB 取整 + 余额按分取整 + 家庭归属。
func paidCardFingerprint(d paidVipCardData) string {
	gate := d.Gate
	if gate == nil {
		return "nogate"
	}
	var b strings.Builder
	if gate.Sub != nil {
		fmt.Fprintf(&b, "plan=%d|end=%s|", gate.Sub.PlanID, gate.Sub.EndDate.Format("2006-01-02"))
	} else {
		b.WriteString("plan=0|end=|")
	}
	usedBucket := int64(-1)
	if d.Traffic != nil && d.Traffic.HasQuota {
		usedBucket = d.Traffic.Used / (100 * 1024 * 1024)
	}
	fmt.Fprintf(&b, "used100m=%d|bal=%d|eff=%d|sub=%v|parent=%s",
		usedBucket, d.BalanceCents, gate.EffectiveID, gate.IsSubAccount, gate.ParentName)
	return b.String()
}

type paidCardCacheEntry struct {
	fp        string
	png       []byte
	expiresAt time.Time
}

type paidCardCache struct {
	mu    sync.Mutex
	items map[int64]*paidCardCacheEntry
	order *list.List // front = 最久未用；元素值为 user_id
}

func newPaidCardCache() *paidCardCache {
	return &paidCardCache{items: map[int64]*paidCardCacheEntry{}, order: list.New()}
}

const paidCardCacheMaxUsers = 1000

func (c *paidCardCache) get(userID int64, fp string, now time.Time) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[userID]
	if !ok || e.fp != fp || !now.Before(e.expiresAt) {
		if ok && !now.Before(e.expiresAt) {
			delete(c.items, userID)
			for el := c.order.Front(); el != nil; el = el.Next() {
				if el.Value.(int64) == userID {
					c.order.Remove(el)
					break
				}
			}
		}
		return nil, false
	}
	for el := c.order.Front(); el != nil; el = el.Next() {
		if el.Value.(int64) == userID {
			c.order.MoveToBack(el)
			break
		}
	}
	return e.png, true
}

func (c *paidCardCache) put(userID int64, fp string, pngBytes []byte, now time.Time, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[userID]; ok {
		e.fp, e.png, e.expiresAt = fp, pngBytes, now.Add(ttl)
		for el := c.order.Front(); el != nil; el = el.Next() {
			if el.Value.(int64) == userID {
				c.order.MoveToBack(el)
				break
			}
		}
		return
	}
	for len(c.items) >= paidCardCacheMaxUsers {
		front := c.order.Front()
		if front == nil {
			break
		}
		delete(c.items, front.Value.(int64))
		c.order.Remove(front)
	}
	c.items[userID] = &paidCardCacheEntry{fp: fp, png: pngBytes, expiresAt: now.Add(ttl)}
	c.order.PushBack(userID)
}

// paidCardCacheStore 是进程内卡缓存（Redis 优先、内存兜底：
// 登录令牌同形态的 Redis 客户端只在 login token 路径存在，
// 卡字节不进 Redis、不落盘，只放本进程内存，上限 1000 用户）。
var paidCardCacheStore = newPaidCardCache()

// paidCardFallbackText 是渲染失败降级文案前缀（Slice A 文字版之前一行）。
func paidCardFallbackText(text string) string {
	return "图片版暂时出不来，文字版如下\n" + text
}
