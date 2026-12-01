// poster_rank.go 对齐 tg_bot/rank_poster.py：观影榜电影票根海报。
// 画布尺寸/版式/文案逐项对齐；像素与 PIL 不逐点等价（见 §16）。
package tgbot

import (
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"time"
)

const (
	rankPosterWidth        = 900
	rankTicketX            = 48
	rankTicketTop          = 62
	rankTicketBottomMargin = 62
	rankRowsOffset         = 240
	rankRowH               = 84
	rankRowsToStubGap      = 38
	rankStubH              = 178
	rankTicketRadius       = 30
	rankContentInset       = 52
	rankNameOffset         = 84
)

var (
	rankBGTop      = rgb(8, 46, 51)
	rankBGBottom   = rgb(3, 24, 28)
	rankPaper      = rgb(247, 241, 227)
	rankShadow     = rgb(2, 18, 21)
	rankInk        = rgb(35, 42, 38)
	rankMuted      = rgb(122, 110, 84)
	rankTan        = rgb(150, 128, 84)
	rankHeaderLine = rgb(222, 212, 184)
	rankRowLine    = rgb(230, 221, 196)
	rankDash       = rgb(196, 186, 158)
	rankNotch      = rgb(4, 30, 35)
	rankStamp      = rgb(190, 52, 38)
	rankFallback   = rgb(160, 148, 116)
)

var rankColors = map[int]color.RGBA{
	1: rgb(178, 44, 32),
	2: rgb(110, 122, 124),
	3: rgb(176, 116, 62),
}

var rankBarcodeWidths = []int{
	3, 1, 2, 1, 1, 3, 2, 2, 1, 1, 3, 1, 2, 1, 3, 2,
	1, 1, 2, 3, 1, 2, 1, 1, 3, 1, 2, 2, 1, 3, 1, 2,
}

// RankPosterHeight 对齐 rank_poster.poster_height。
func RankPosterHeight(rows int) int {
	if rows < 0 {
		rows = 0
	}
	return rankTicketTop + rankRowsOffset + rankRowH*rows +
		rankRowsToStubGap + rankStubH + rankTicketBottomMargin
}

// FormatRankDuration 对齐 rank_poster.format_duration。
func FormatRankDuration(seconds int64) string {
	if seconds < 0 {
		seconds = 0
	}
	h := seconds / 3600
	m := (seconds % 3600) / 60
	if h > 0 {
		if m > 0 {
			return fmt.Sprintf("%d小时%d分", h, m)
		}
		return fmt.Sprintf("%d小时", h)
	}
	if m > 0 {
		return fmt.Sprintf("%d分", m)
	}
	return "不到1分"
}

func rankDateLabel(period string, windowStart time.Time) string {
	if period == "week" {
		end := windowStart.AddDate(0, 0, 6)
		return fmt.Sprintf("%d月%d日 – %d月%d日",
			int(windowStart.Month()), windowStart.Day(),
			int(end.Month()), end.Day())
	}
	return fmt.Sprintf("%d年%d月%d日", windowStart.Year(),
		int(windowStart.Month()), windowStart.Day())
}

// RenderRankPoster 对齐 rank_poster.render_rank_poster（观影榜
// 口径：headline/value_of/session/foot 均走缺省）。
func RenderRankPoster(period string, rows []RankRow, windowStart time.Time) (string, error) {
	height := RankPosterHeight(len(rows))
	img := image.NewRGBA(image.Rect(0, 0, rankPosterWidth, height))
	fillGradientV(img, rankBGTop, rankBGBottom)
	// 装饰圆（很淡的白色叠加）。
	overlay := image.NewRGBA(img.Bounds())
	fillEllipse(overlay, rankPosterWidth-240, -180, rankPosterWidth+110, 170,
		color.RGBA{255, 255, 255, 9})
	fillEllipse(overlay, -140, height-260, 120, height,
		color.RGBA{255, 255, 255, 6})
	blendOver(img, overlay, 0, 0)

	ticketLeft := rankTicketX
	ticketTop := rankTicketTop
	ticketRight := rankPosterWidth - rankTicketX
	rowsTop := ticketTop + rankRowsOffset
	stubY := rowsTop + len(rows)*rankRowH + rankRowsToStubGap
	ticketBottom := stubY + rankStubH
	contentLeft := ticketLeft + rankContentInset
	contentRight := ticketRight - rankContentInset

	fillRoundRect(img, ticketLeft+6, ticketTop+10, ticketRight+6, ticketBottom+10,
		rankTicketRadius, rankShadow)
	fillRoundRect(img, ticketLeft, ticketTop, ticketRight, ticketBottom,
		rankTicketRadius, rankPaper)
	for _, cx := range []int{ticketLeft, ticketRight} {
		fillEllipse(img, cx-17, stubY-17, cx+17, stubY+17, rankNotch)
	}
	for dashX := ticketLeft + 34; dashX < ticketRight-30; dashX += 30 {
		fillRect(img, dashX, stubY, dashX+16, stubY+2, rankDash)
	}

	fKicker := posterFonts.face(25, false)
	fTitle := posterFonts.face(62, true)
	fDate := posterFonts.face(28, false)
	fRank := posterFonts.face(40, true)
	fName := posterFonts.face(34, false)
	fNameFirst := posterFonts.face(36, true)
	fDuration := posterFonts.face(34, true)
	fAdmit := posterFonts.face(34, true)
	fFoot := posterFonts.face(25, false)

	isWeek := period == "week"
	titleText := "今日观影榜"
	sessionText := "晚场 20:30"
	footText := "Aetrix · 每日 20:30 更新"
	if isWeek {
		titleText = "本周观影榜"
		sessionText = "周日 21:00 场"
		footText = "Aetrix · 每周日 21:00 更新"
	}
	posterSpacedText(img, float64(contentLeft), float64(ticketTop+40),
		"AETRIX CINEMA", fKicker, rankTan, 4)
	posterDrawText(img, titleText, fTitle, float64(contentLeft), float64(ticketTop+78), rankInk)
	posterDrawText(img, rankDateLabel(period, windowStart)+" · "+sessionText,
		fDate, float64(contentLeft), float64(ticketTop+162), rankMuted)
	hline(img, contentLeft, contentRight, ticketTop+214, rankHeaderLine, 2)

	for i, row := range rows {
		rank := i + 1
		y := rowsTop + i*rankRowH
		centerY := float64(y + rankRowH/2)
		nameFont := fName
		if rank == 1 {
			nameFont = fNameFirst
		}
		duration := FormatRankDuration(row.Seconds)
		durationWidth := posterMeasure(fDuration, duration)
		nameMax := float64(contentRight) - durationWidth - float64(contentLeft+rankNameOffset) - 24
		if nameMax < 0 {
			nameMax = 0
		}
		name := posterFitText(nameFont, row.Username, nameMax)
		rankColor, ok := rankColors[rank]
		if !ok {
			rankColor = rankFallback
		}
		posterDrawTextLM(img, fmt.Sprintf("%d", rank), fRank,
			float64(contentLeft), centerY, rankColor)
		posterDrawTextLM(img, name, nameFont,
			float64(contentLeft+rankNameOffset), centerY, rankInk)
		posterDrawTextLM(img, duration, fDuration,
			float64(contentRight)-durationWidth, centerY, rankInk)
		if i < len(rows)-1 {
			hline(img, contentLeft, contentRight, y+rankRowH, rankRowLine, 1)
		}
	}

	if len(rows) > 0 {
		stamp := championStamp()
		rotated := rotateExpand(stamp, 12)
		blendOver(img, rotated, contentRight-218, ticketTop+6)
	}

	bx := contentLeft
	for _, unit := range rankBarcodeWidths {
		bw := unit * 2
		fillRect(img, bx, stubY+44, bx+bw, stubY+44+84, rankInk)
		bx += bw + 4
	}
	admitText := "ADMIT ONE"
	admitWidth := posterMeasure(fAdmit, admitText)
	posterDrawText(img, admitText, fAdmit,
		float64(contentRight)-admitWidth, float64(stubY+42), rankTan)
	footWidth := posterMeasure(fFoot, footText)
	posterDrawText(img, footText, fFoot,
		float64(contentRight)-footWidth, float64(stubY+96), rankMuted)

	f, err := os.CreateTemp("", "aetrix-rank-*.png")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		return "", err
	}
	return f.Name(), nil
}

// championStamp 对齐 rank_poster._champion_stamp（未旋转的 190 层）。
func championStamp() *image.RGBA {
	stamp := image.NewRGBA(image.Rect(0, 0, 190, 190))
	outer := color.RGBA{rankStamp.R, rankStamp.G, rankStamp.B, 235}
	inner := color.RGBA{rankStamp.R, rankStamp.G, rankStamp.B, 160}
	strokeEllipse(stamp, 8, 8, 182, 182, outer, 7)
	strokeEllipse(stamp, 24, 24, 166, 166, inner, 2)
	posterDrawTextCenter(stamp, "冠军", posterFonts.face(56, true), 95, 95, outer)
	return stamp
}
