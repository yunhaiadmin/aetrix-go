package tgbot

// 公费服专属 bot 第二批状态图回归：求片 5 态／工单 3 态／家庭 3 态／
// 钱包 3 态的渲染（2026-12-10 用户亲令「每个功能都需要有状态图」）。
//
// 先红后绿：本文件先于实现写出，旧代码上编译失败即红。
// 视觉真源：~/workspace/goals/aetrix-go/hidden_files/
// paid-bot-card-mockup-part2.html（14 张卡，编号 08–21）。
// 每态断言：PNG 1024×646、徽文案与徽底色、主标题／片名行／
// 状态行／操作行逐行在位（layout 暴露的实画行）。

import (
	"bytes"
	"image/color"
	"image/png"
	"testing"
	"time"
)

func paidcard2Now() time.Time {
	return time.Date(2026, 12, 10, 12, 0, 0, 0, time.FixedZone("CST", 8*3600))
}

func paidcard2Time(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, time.FixedZone("CST", 8*3600))
	if err != nil {
		panic(err)
	}
	return t
}

func paidcard2Season(s string) *string { return &s }

// paidcard2Render 渲染一张第二批卡并解码，断言尺寸与各行文案。
func paidcard2Render(t *testing.T, in paidCardInput, want paidCardLayout) []byte {
	t.Helper()
	paidcardEnsureFonts(t)
	pngBytes, layout, err := renderPaidBotCard(in)
	if err != nil {
		t.Fatalf("renderPaidBotCard: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png decode: %v", err)
	}
	if img.Bounds().Dx() != 1024 || img.Bounds().Dy() != 646 {
		t.Errorf("图片尺寸 = %dx%d, want 1024x646", img.Bounds().Dx(), img.Bounds().Dy())
	}
	if layout.Chip.Empty() {
		t.Errorf("layout.Chip 为空")
	}
	if layout.PlanLine != want.PlanLine {
		t.Errorf("PlanLine = %q, want %q", layout.PlanLine, want.PlanLine)
	}
	if layout.FamilyLine != want.FamilyLine {
		t.Errorf("FamilyLine = %q, want %q", layout.FamilyLine, want.FamilyLine)
	}
	if layout.ExpiryLine != want.ExpiryLine {
		t.Errorf("ExpiryLine = %q, want %q", layout.ExpiryLine, want.ExpiryLine)
	}
	if layout.BalanceLine != want.BalanceLine {
		t.Errorf("BalanceLine = %q, want %q", layout.BalanceLine, want.BalanceLine)
	}
	// 徽底色：芯片顶缘中点（文字区之外）应为徽底色。
	if !layout.Chip.Empty() {
		cx := layout.Chip.Min.X + layout.Chip.Dx()/2
		bg, _, _ := paidCardChipColors(in.BadgeStyle)
		paidcardPixelNear(t, img, cx, layout.Chip.Min.Y+3, bg, 2)
	}
	return pngBytes
}

// ---- 求片五态（mockup 08–12） ----

func TestPaidCard2SeekPending(t *testing.T) {
	d := paidSeekCardData{
		RequestID: 101, Username: "夏夜", UserID: 1, MovieName: "疾风劲草",
		Type: "剧集", Kind: "seek", Status: "pending",
		Season: paidcard2Season("1"), CreatedAt: paidcard2Time("2026-12-08 21:32"),
		UpdatedAt: paidcard2Time("2026-12-08 21:32"), MissingCount: -1, EpisodeCount: -1,
	}
	in := paidSeekCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "已收到，正在排队", FamilyLine: "《疾风劲草》 · 剧集",
		ExpiryLine:  "待处理 · 提交于 2026-12-08 21:32",
		BalanceLine: "可撤回 · 在「我的求片」查看",
	})
	if in.Badge != "待处理" || in.BadgeStyle != paidCardBadgeWarn {
		t.Errorf("Badge = %q/%v, want 待处理/warn", in.Badge, in.BadgeStyle)
	}
}

func TestPaidCard2SeekApprovedChase(t *testing.T) {
	last := paidcard2Time("2026-12-10 03:00")
	d := paidSeekCardData{
		RequestID: 101, Username: "夏夜", UserID: 1, MovieName: "疾风劲草",
		Type: "剧集", Kind: "chase", Status: "approved",
		Season: paidcard2Season("1"), CreatedAt: paidcard2Time("2026-12-08 21:32"),
		UpdatedAt:    paidcard2Time("2026-12-09 10:00"),
		MissingCount: 2, LastChecked: &last, EpisodeCount: -1,
	}
	in := paidSeekCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "已通过，正在找片", FamilyLine: "《疾风劲草》 · 剧集",
		ExpiryLine:  "进行中 · 追新中，缺 2 集 · 最后检查 12-10 03:00",
		BalanceLine: "在「我的求片」查看进度",
	})
	if in.Badge != "进行中" || in.BadgeStyle != paidCardBadgeDoing {
		t.Errorf("Badge = %q/%v, want 进行中/doing", in.Badge, in.BadgeStyle)
	}
}

func TestPaidCard2SeekApprovedPlain(t *testing.T) {
	d := paidSeekCardData{
		RequestID: 102, Username: "夏夜", UserID: 1, MovieName: "疾风劲草",
		Type: "剧集", Kind: "seek", Status: "approved",
		Season: paidcard2Season("1"), CreatedAt: paidcard2Time("2026-12-08 21:32"),
		UpdatedAt: paidcard2Time("2026-12-09 10:00"), MissingCount: -1, EpisodeCount: -1,
	}
	in := paidSeekCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "已通过，正在找片", FamilyLine: "《疾风劲草》 · 剧集",
		ExpiryLine:  "进行中 · 通过于 12-09 10:00",
		BalanceLine: "在「我的求片」查看进度",
	})
}

func TestPaidCard2SeekCompleted(t *testing.T) {
	emby := "guid-series-1"
	d := paidSeekCardData{
		RequestID: 101, Username: "夏夜", UserID: 1, MovieName: "疾风劲草",
		Type: "剧集", Kind: "seek", Status: "completed",
		Season: paidcard2Season("1"), CreatedAt: paidcard2Time("2026-12-08 21:32"),
		UpdatedAt: paidcard2Time("2026-12-09 18:40"), EmbyItemID: &emby,
		MissingCount: -1, EpisodeCount: 12,
	}
	in := paidSeekCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "已入库，可以看了", FamilyLine: "《疾风劲草》 · 剧集",
		ExpiryLine:  "已上架 · 2026-12-09 18:40 · S01 共 12 集",
		BalanceLine: "去详情页观看",
	})
	if in.Badge != "已上架" || in.BadgeStyle != paidCardBadgeOK {
		t.Errorf("Badge = %q/%v, want 已上架/ok", in.Badge, in.BadgeStyle)
	}
}

func TestPaidCard2SeekRejected(t *testing.T) {
	d := paidSeekCardData{
		RequestID: 101, Username: "夏夜", UserID: 1, MovieName: "疾风劲草",
		Type: "剧集", Kind: "seek", Status: "rejected", AdminNote: "暂无片源",
		Season: paidcard2Season("1"), CreatedAt: paidcard2Time("2026-12-08 21:32"),
		UpdatedAt: paidcard2Time("2026-12-09 11:00"), MissingCount: -1, EpisodeCount: -1,
	}
	in := paidSeekCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "这次没通过", FamilyLine: "《疾风劲草》 · 剧集",
		ExpiryLine:  "未通过 · 原因：暂无片源",
		BalanceLine: "重新求片",
	})
	if in.Badge != "未通过" || in.BadgeStyle != paidCardBadgeBad {
		t.Errorf("Badge = %q/%v, want 未通过/bad", in.Badge, in.BadgeStyle)
	}
}

func TestPaidCard2SeekWithdrawn(t *testing.T) {
	d := paidSeekCardData{
		RequestID: 101, Username: "夏夜", UserID: 1, MovieName: "疾风劲草",
		Type: "剧集", Kind: "seek", Status: "withdrawn",
		Season: paidcard2Season("1"), CreatedAt: paidcard2Time("2026-12-08 21:32"),
		UpdatedAt: paidcard2Time("2026-12-09 18:20"), MissingCount: -1, EpisodeCount: -1,
	}
	in := paidSeekCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "你已撤回这条求片", FamilyLine: "《疾风劲草》 · 剧集",
		ExpiryLine:  "已撤回 · 撤回于 2026-12-09 18:20 · 终态",
		BalanceLine: "",
	})
	if in.Badge != "已撤回" || in.BadgeStyle != paidCardBadgeIdle {
		t.Errorf("Badge = %q/%v, want 已撤回/idle", in.Badge, in.BadgeStyle)
	}
	if !in.PlanDim || !in.ExpiryDim || !in.HideBalanceRow {
		t.Errorf("终态卡应 PlanDim/ExpiryDim/HideBalanceRow 全真，got %v/%v/%v",
			in.PlanDim, in.ExpiryDim, in.HideBalanceRow)
	}
}

// ---- 工单三态（mockup 13–15） ----

func paidcard2TicketBase() paidTicketCardData {
	return paidTicketCardData{
		TicketID: 55, Username: "夏夜", UserID: 1, Title: "充值后余额没到账",
		CreatedAt: paidcard2Time("2026-12-09 22:14"),
	}
}

func TestPaidCard2TicketWaiting(t *testing.T) {
	d := paidcard2TicketBase()
	d.Status = "open"
	lastUser := false
	d.LastIsAdmin = &lastUser
	d.LastAt = &d.CreatedAt
	in := paidTicketCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "已收到，等客服回复", FamilyLine: "工单 · 充值后余额没到账",
		ExpiryLine:  "待回复 · 你 12-09 22:14 发起 · 暂无客服回复",
		BalanceLine: "发消息追问",
	})
	if in.Badge != "待回复" || in.BadgeStyle != paidCardBadgeWarn {
		t.Errorf("Badge = %q/%v, want 待回复/warn", in.Badge, in.BadgeStyle)
	}
}

func TestPaidCard2TicketReplied(t *testing.T) {
	d := paidcard2TicketBase()
	d.Status = "open"
	lastAdmin := true
	d.LastIsAdmin = &lastAdmin
	d.LastMessage = "已到账，请查看"
	last := paidcard2Time("2026-12-10 09:02")
	d.LastAt = &last
	d.UpdatedAt = last
	in := paidTicketCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "客服已回复，去看看", FamilyLine: "工单 · 充值后余额没到账",
		ExpiryLine:  "已回复 · 客服 12-10 09:02 回复：已到账，请查看",
		BalanceLine: "查看回复 · 继续追问",
	})
	if in.Badge != "已回复" || in.BadgeStyle != paidCardBadgeDoing {
		t.Errorf("Badge = %q/%v, want 已回复/doing", in.Badge, in.BadgeStyle)
	}
}

func TestPaidCard2TicketClosed(t *testing.T) {
	d := paidcard2TicketBase()
	d.Status = "closed"
	closed := paidcard2Time("2026-12-10 10:15")
	d.UpdatedAt = closed
	in := paidTicketCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "这单已关闭", FamilyLine: "工单 · 充值后余额没到账",
		ExpiryLine:  "已关闭 · 关闭于 12-10 10:15 · 已解决",
		BalanceLine: "有新问题请重新开单",
	})
	if in.Badge != "已关闭" || in.BadgeStyle != paidCardBadgeIdle {
		t.Errorf("Badge = %q/%v, want 已关闭/idle", in.Badge, in.BadgeStyle)
	}
	if !in.PlanDim || !in.ExpiryDim {
		t.Errorf("终态卡应 PlanDim/ExpiryDim 全真，got %v/%v", in.PlanDim, in.ExpiryDim)
	}
}

// ---- 家庭三态（mockup 16–18） ----

func paidcard2FamilyBase() paidFamilyCardData {
	return paidFamilyCardData{
		Username: "夏夜", UserID: 1, PlanName: "Global 家庭版", Limit: 2,
		ActiveCount: 1,
		Members: []paidFamilyMember{
			{Username: "夏夜", IsMain: true},
			{Username: "阿杰"},
		},
	}
}

func TestPaidCard2FamilyOpen(t *testing.T) {
	d := paidcard2FamilyBase()
	in := paidFamilyCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "家庭成员 1/2，还可加 1 人", FamilyLine: "家庭版 · 主账号",
		ExpiryLine: "", BalanceLine: "在「家庭管理」添加成员",
		ExtraRows: []string{"夏夜（主账号）· 正常", "阿杰 · 正常"},
	})
	if in.Badge != "还可加 1 人" || in.BadgeStyle != paidCardBadgeOK {
		t.Errorf("Badge = %q/%v, want 还可加 1 人/ok", in.Badge, in.BadgeStyle)
	}
	if !in.HideExpiryRow {
		t.Errorf("家庭卡不应画到期行")
	}
}

func TestPaidCard2FamilyFull(t *testing.T) {
	d := paidcard2FamilyBase()
	d.ActiveCount = 2
	d.Members = append(d.Members, paidFamilyMember{Username: "小北"})
	in := paidFamilyCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "家庭成员已满（2/2）", FamilyLine: "家庭版 · 主账号",
		ExpiryLine: "", BalanceLine: "在「家庭管理」查看成员",
		ExtraRows: []string{"夏夜（主账号）· 正常", "阿杰 · 正常", "小北 · 正常"},
	})
	if in.Badge != "名额已满" || in.BadgeStyle != paidCardBadgeIdle {
		t.Errorf("Badge = %q/%v, want 名额已满/idle", in.Badge, in.BadgeStyle)
	}
}

func TestPaidCard2FamilyAbnormal(t *testing.T) {
	d := paidcard2FamilyBase()
	d.Members[1].Abnormal = true
	in := paidFamilyCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "有成员被停用", FamilyLine: "家庭版 · 主账号",
		ExpiryLine: "", BalanceLine: "去「家庭管理」处理",
		ExtraRows: []string{"夏夜（主账号）· 正常", "阿杰 · 已停用"},
	})
	if in.Badge != "有成员异常" || in.BadgeStyle != paidCardBadgeBad {
		t.Errorf("Badge = %q/%v, want 有成员异常/bad", in.Badge, in.BadgeStyle)
	}
}

// ---- 钱包三态（mockup 19–21） ----

func paidcard2WalletBase() paidWalletCardData {
	expiry := paidcard2Time("2027-01-21 00:00")
	return paidWalletCardData{
		Username: "夏夜", UserID: 1, PlanName: "Global 家庭版",
		Expiry: &expiry, BalanceCents: 1250,
	}
}

func TestPaidCard2WalletOK(t *testing.T) {
	d := paidcard2WalletBase()
	in := paidWalletCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "钱包余额 $12.50", FamilyLine: "Global 家庭版 · 到期 2027-01-21",
		ExpiryLine:  "余额正常 · 够买一次 100GB 流量（$0.30）",
		BalanceLine: "去钱包充值",
	})
	if in.Badge != "余额正常" || in.BadgeStyle != paidCardBadgeOK {
		t.Errorf("Badge = %q/%v, want 余额正常/ok", in.Badge, in.BadgeStyle)
	}
}

func TestPaidCard2WalletLow(t *testing.T) {
	d := paidcard2WalletBase()
	d.BalanceCents = 10
	in := paidWalletCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "钱包余额 $0.10", FamilyLine: "Global 家庭版 · 到期 2027-01-21",
		ExpiryLine:  "余额不足 · 不够买一次流量，100GB 需 $0.30",
		BalanceLine: "去钱包充值",
	})
	if in.Badge != "余额不足" || in.BadgeStyle != paidCardBadgeWarn {
		t.Errorf("Badge = %q/%v, want 余额不足/warn", in.Badge, in.BadgeStyle)
	}
	if !in.PlanWarn || !in.ExpiryWarn {
		t.Errorf("余额不足卡应 PlanWarn/ExpiryWarn 全真，got %v/%v", in.PlanWarn, in.ExpiryWarn)
	}
}

func TestPaidCard2WalletUnpaid(t *testing.T) {
	d := paidcard2WalletBase()
	d.UnpaidCount = 1
	d.UnpaidAmountCents = 1000
	created := paidcard2Time("2026-12-10 02:15")
	d.UnpaidAt = &created
	in := paidWalletCardInput(d, paidcard2Now())
	paidcard2Render(t, in, paidCardLayout{
		PlanLine: "钱包余额 $12.50", FamilyLine: "Global 家庭版 · 到期 2027-01-21",
		ExpiryLine:  "有 1 笔充值待支付 · $10.00 · 12-10 02:15 创建",
		BalanceLine: "去钱包完成支付",
	})
	if in.Badge != "待支付" || in.BadgeStyle != paidCardBadgeWarn {
		t.Errorf("Badge = %q/%v, want 待支付/warn", in.Badge, in.BadgeStyle)
	}
}

// TestPaidCard2PandaMascot：吉祥物（2026-12-10 用户三选一挑定熊猫）。
// 视觉真源：磁盘现行 part2 mockup（熊猫版）与 /tmp/mockup-panda.html
// 的 PANDA 常量一致。mockup .mascot：盒 7.2cqw（74px），左探 4.6cqw
// （47px）、底出 0.4cqw（4px）；三角标在上（z-index 1）盖住其右侧约三成。
// 采样点（卡 1024×646；logo 盒 x889 y77 w58 h55；熊猫盒 x842 y62 74×74）：
//   - 左耳心 SVG(24,26) → (860,81)，应为耳深色 #2B2B33；
//   - 脸心 SVG(50,58) → (879,105)，应为脸渐变中值近白；
//   - SVG(80,58) → (901,105)，脸与三角重叠处，应为三角彩虹色（不是熊猫白），
//     即熊猫先画、三角后画盖住其右侧。
func TestPaidCard2PandaMascot(t *testing.T) {
	paidcardEnsureFonts(t)
	d := paidSeekCardData{
		RequestID: 101, Username: "夏夜", UserID: 1, MovieName: "疾风劲草",
		Type: "剧集", Kind: "seek", Status: "pending",
		Season: paidcard2Season("1"), CreatedAt: paidcard2Time("2026-12-08 21:32"),
		UpdatedAt: paidcard2Time("2026-12-08 21:32"), MissingCount: -1, EpisodeCount: -1,
	}
	in := paidSeekCardInput(d, paidcard2Now())
	pngBytes, _, err := renderPaidBotCard(in)
	if err != nil {
		t.Fatalf("renderPaidBotCard: %v", err)
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("png decode: %v", err)
	}
	paidcardPixelNear(t, img, 860, 81, color.RGBA{43, 43, 51, 255}, 12)
	paidcardPixelNear(t, img, 879, 105, color.RGBA{246, 247, 249, 255}, 10)
	paidcardPixelNear(t, img, 901, 105, color.RGBA{255, 122, 36, 255}, 15)
}
