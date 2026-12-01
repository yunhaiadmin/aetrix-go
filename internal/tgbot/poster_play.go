// poster_play.go 对齐 tg_bot/playrank_poster.py：每日播放排行榜
// 海报（电影/剧集双分区）。画布尺寸/版式/文案逐项对齐；背景辉光
// 以盒式模糊近似 PIL 高斯模糊，像素不逐点等价（见 §16）。
package tgbot

import (
	"context"
	"fmt"

	"golang.org/x/image/font"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"os"
	"strings"
	"time"
)

// PlayrankPosterLimit 对齐 playrank_poster.POSTER_LIMIT。
const PlayrankPosterLimit = 5

const (
	playWidth        = 1080
	playMargin       = 56
	playGap          = 16
	playFirstW       = 232
	playCellW        = 168
	playFirstH       = 348
	playCellH        = 252
	playRowH         = playFirstH
	playCaptionGap   = 14
	playCaptionH     = 96
	playSectionHeadH = 58
	playSectionH     = playSectionHeadH + playRowH + playCaptionGap + playCaptionH
	playSectionGap   = 34
	playHeaderBottom = 222
	playBottomPad    = 30
)

var (
	playBGTop           = rgb(13, 12, 16)
	playBGBottom        = rgb(5, 5, 7)
	playRed             = rgb(216, 58, 48)
	playInk             = rgb(238, 238, 241)
	playMuted           = rgb(154, 152, 160)
	playRankRest        = rgb(172, 170, 178)
	playPlaceholderBG   = rgb(34, 31, 38)
	playPlaceholderEdge = rgb(96, 90, 104)
)

// PlayrankCanvasHeight 对齐 playrank_poster.canvas_height。
func PlayrankCanvasHeight(sectionCount int) int {
	if sectionCount < 0 {
		sectionCount = 0
	}
	gaps := sectionCount - 1
	if gaps < 0 {
		gaps = 0
	}
	return playHeaderBottom + sectionCount*playSectionH + gaps*playSectionGap + playBottomPad
}

type playCell struct {
	Name   string
	Poster string // 本地文件路径，空＝占位
}

// posterFileForItem 对齐 playrank_poster.poster_file_for_item。
func (b *Bot) posterFileForItem(ctx context.Context, item *Item) string {
	if item == nil {
		return ""
	}
	local := ""
	if item.PosterPath != nil {
		local = *item.PosterPath
	}
	if local != "" && !strings.HasPrefix(local, "http://") && !strings.HasPrefix(local, "https://") {
		if fi, err := os.Stat(local); err == nil && !fi.IsDir() {
			return local
		}
	}
	var url string
	if item.PrimaryImageURL != nil && *item.PrimaryImageURL != "" {
		url = *item.PrimaryImageURL
	} else if local != "" && (strings.HasPrefix(local, "http://") || strings.HasPrefix(local, "https://")) {
		url = local
	}
	if url != "" && b.LocalizeImage != nil {
		path := b.LocalizeImage(ctx, url)
		if path != "" {
			if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
				return path
			}
		}
	}
	return ""
}

// buildPlaySections 对齐 playrank_poster.build_sections。
func (b *Bot) buildPlaySections(ctx context.Context, movies, series []PlayEntry) (movieCells, seriesCells []playCell) {
	trunc := func(es []PlayEntry) []PlayEntry {
		if len(es) > PlayrankPosterLimit {
			return es[:PlayrankPosterLimit]
		}
		return es
	}
	movies = trunc(movies)
	series = trunc(series)
	var ids []int64
	for _, e := range append(append([]PlayEntry{}, movies...), series...) {
		if e.ItemID != 0 {
			ids = append(ids, e.ItemID)
		}
	}
	items := b.ItemsByIDs(ctx, ids)
	build := func(es []PlayEntry) []playCell {
		var cells []playCell
		for _, e := range es {
			item := items[e.ItemID]
			name := e.Name
			if name == "" && item != nil {
				name = item.Name
			}
			cells = append(cells, playCell{
				Name:   name,
				Poster: b.posterFileForItem(ctx, item),
			})
		}
		return cells
	}
	return build(movies), build(series)
}

// wrapPlayText 对齐 playrank_poster._wrap（逐字折行、空格优先断）。
func wrapPlayText(face font.Face, text string, maxWidth float64) []string {
	var lines []string
	cur := ""
	for _, ch := range text {
		if ch == '\n' {
			lines = append(lines, cur)
			cur = ""
			continue
		}
		s := string(ch)
		if cur != "" && posterMeasure(face, cur+s) > maxWidth {
			if sp := strings.LastIndex(cur, " "); sp > 0 && sp >= len([]rune(cur))/2 {
				lines = append(lines, cur[:sp])
				cur = cur[sp+1:] + s
			} else {
				lines = append(lines, cur)
				cur = s
			}
		} else {
			cur += s
		}
	}
	if cur != "" || len(lines) == 0 {
		lines = append(lines, cur)
	}
	return lines
}

// placeholderTile 对齐 playrank_poster._placeholder。
func placeholderTile(name string, w, h int) *image.RGBA {
	tile := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			tile.SetRGBA(x, y, playPlaceholderBG)
		}
	}
	strokeRect(tile, 0, 0, w-1, h-1, playPlaceholderEdge, 2)
	face := posterFonts.face(26, true)
	lines := wrapPlayText(face, name, float64(w-28))
	if len(lines) > 4 {
		lines = lines[:4]
	}
	lineH := 36
	totalH := len(lines) * lineH
	y := (h - totalH) / 2
	fillRect(tile, w/2-14, y-18, w/2+14, y-14, playRed)
	for _, line := range lines {
		lw := posterMeasure(face, line)
		posterDrawText(tile, line, face, float64(w-int(lw))/2, float64(y), playInk)
		y += lineH
	}
	return tile
}

// posterTile 对齐 playrank_poster._poster_tile。
func posterTile(cell playCell, w, h int) *image.RGBA {
	if cell.Poster != "" {
		if f, err := os.Open(cell.Poster); err == nil {
			defer f.Close()
			if src, _, err := image.Decode(f); err == nil {
				tile := image.NewRGBA(image.Rect(0, 0, w, h))
				coverDraw(tile, src, 0, 0, w, h)
				return tile
			}
		}
	}
	return placeholderTile(cell.Name, w, h)
}

// RenderPlayrankPoster 对齐 playrank_poster.render_playrank_poster。
func RenderPlayrankPoster(dateSH time.Time, movieCells, seriesCells []playCell) (string, error) {
	type section struct {
		cn, en string
		cells  []playCell
	}
	var sections []section
	if len(movieCells) > 0 {
		sections = append(sections, section{"电影", "FILMS", movieCells})
	}
	if len(seriesCells) > 0 {
		sections = append(sections, section{"剧集", "SERIES", seriesCells})
	}
	if len(sections) == 0 {
		return "", fmt.Errorf("playrank 海报至少要一个分区有条目")
	}
	height := PlayrankCanvasHeight(len(sections))
	img := image.NewRGBA(image.Rect(0, 0, playWidth, height))
	fillGradientV(img, playBGTop, playBGBottom)
	// 中段红色辉光（盒式模糊近似高斯）。
	glow := image.NewRGBA(img.Bounds())
	fw, fh := float64(playWidth), float64(height)
	fillEllipse(glow, int(fw*0.06), int(fh*0.30),
		int(fw*0.94), int(fh*0.80),
		color.RGBA{168, 30, 22, 32})
	glow = boxBlur(glow, 24)
	blendOver(img, glow, 0, 0)

	fKicker := posterFonts.face(23, false)
	fEnSmall := posterFonts.face(19, false)
	fDate := posterFonts.face(56, true)
	fTitle := posterFonts.face(98, true)
	fGhost := posterFonts.face(168, true)
	fSecCN := posterFonts.face(40, true)
	fSecEN := posterFonts.face(22, false)
	fRank := posterFonts.face(30, true)
	fName := posterFonts.face(24, false)

	// 幽灵字（分区大字背景，白色 alpha 13）。
	ghost := image.NewRGBA(img.Bounds())
	for i, sec := range sections {
		top := playHeaderBottom + i*(playSectionH+playSectionGap)
		tw := posterMeasure(fGhost, sec.en)
		posterDrawText(ghost, sec.en, fGhost,
			float64(playWidth-playMargin+6)-tw, float64(top-64),
			color.RGBA{255, 255, 255, 13})
	}
	blendOver(img, ghost, 0, 0)

	// 页眉。
	fillRect(img, playMargin, 52, playMargin+30, 57, playRed)
	posterSpacedText(img, float64(playMargin+44), 44, "PLAYBACK RANKING", fKicker, playMuted, 4)
	dateText := fmt.Sprintf("%02d.%02d", int(dateSH.Month()), dateSH.Day())
	dateW := posterMeasure(fDate, dateText)
	dateX := float64(playWidth-playMargin) - dateW
	posterDrawText(img, dateText, fDate, dateX, 40, playRed)
	for j, small := range []string{"DAILY EDITION", "24 HOURS / CST"} {
		sw := posterMeasure(fEnSmall, small)
		posterDrawText(img, small, fEnSmall, dateX-20-sw, float64(50+j*27), playMuted)
	}
	posterDrawText(img, "今日热播榜", fTitle, float64(playMargin-4), 92, playInk)

	for si, sec := range sections {
		top := playHeaderBottom + si*(playSectionH+playSectionGap)
		if si > 0 {
			divY := top - playSectionGap/2
			hline(img, playMargin, playWidth-playMargin, divY, color.RGBA{255, 255, 255, 26}, 1)
			hline(img, playWidth/2-32, playWidth/2+32, divY, playRed, 2)
		}
		rangeLabel := fmt.Sprintf("%s · 01–%02d", sec.en, len(sec.cells))
		cnW := posterMeasure(fSecCN, sec.cn)
		enW := posterMeasure(fSecEN, rangeLabel)
		if si == 0 {
			fillRect(img, playMargin, top-16, playMargin+56, top-11, playRed)
			posterDrawText(img, sec.cn, fSecCN, float64(playMargin), float64(top), playInk)
			posterDrawText(img, rangeLabel, fSecEN,
				float64(playMargin)+cnW+14, float64(top+16), playMuted)
		} else {
			startX := float64(playWidth-playMargin) - (cnW + 14 + enW)
			fillRect(img, playWidth-playMargin-56, top-16, playWidth-playMargin, top-11, playRed)
			posterDrawText(img, sec.cn, fSecCN, startX, float64(top), playInk)
			posterDrawText(img, rangeLabel, fSecEN, startX+cnW+14, float64(top+16), playMuted)
		}
		postersTop := top + playSectionHeadH
		rowBottom := postersTop + playRowH
		x := playMargin
		for i, cell := range sec.cells {
			w, h := playCellW, playCellH
			if i == 0 {
				w, h = playFirstW, playFirstH
			}
			y0 := rowBottom - h
			tile := posterTile(cell, w, h)
			blendOver(img, tile, x, y0)
			if i == 0 {
				strokeRect(img, x, y0, x+w-1, y0+h-1, playRed, 2)
			} else {
				strokeRect(img, x, y0, x+w-1, y0+h-1, color.RGBA{255, 255, 255, 40}, 1)
			}
			cy := rowBottom + playCaptionGap
			rankText := fmt.Sprintf("%02d", i+1)
			rankColor := playRankRest
			if i == 0 {
				rankColor = playRed
			}
			posterDrawText(img, rankText, fRank, float64(x), float64(cy), rankColor)
			rankW := posterMeasure(fRank, rankText)
			titleX := float64(x) + rankW + 10
			maxW := float64(x+w) - titleX
			lines := wrapPlayText(fName, cell.Name, maxW)
			if len(lines) > 3 {
				lines = lines[:3]
				lines[2] = posterFitText(fName, lines[2], maxW)
			}
			for li, line := range lines {
				posterDrawText(img, line, fName, titleX, float64(cy+li*31), playInk)
			}
			x += w + playGap
		}
	}

	f, err := os.CreateTemp("", "aetrix-playrank-*.png")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := png.Encode(f, img); err != nil {
		return "", err
	}
	return f.Name(), nil
}

// SendRankPhoto 对齐 playrank_poster.send_rank_photo。
func (b *Bot) SendRankPhoto(ctx context.Context, chatID int64, dateSH time.Time, movies, series []PlayEntry, caption *string) (bool, *int64) {
	movieCells, seriesCells := b.buildPlaySections(ctx, movies, series)
	if len(movieCells) == 0 && len(seriesCells) == 0 {
		return false, nil
	}
	path, err := RenderPlayrankPoster(dateSH, movieCells, seriesCells)
	if err != nil {
		b.log().Error("playrank 海报生成/发送异常", "error", err)
		return false, nil
	}
	defer os.Remove(path)
	captionText := ""
	if caption != nil {
		captionText = *caption
	}
	ok, _, mid := b.Sender.SendPhotoEx(ctx, chatID, captionText, nil, &path, PMNone)
	if !ok {
		b.log().Warn("playrank 海报发送失败")
		return false, nil
	}
	return true, mid
}
