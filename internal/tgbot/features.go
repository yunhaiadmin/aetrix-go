// features.go 残留小件：旧命令集删除后，本文件只剩被 whois 面板
// 与 queries 共用的等级/进度口径（LevelInfoOf、bar、isAllDigits）。
// 账号卡、求片、登录、榜单、群规、治理、举报等 handler 已随旧
// 19 条命令删除（2026-12-09 用户亲令）。
package tgbot

import (
	"strings"
)

// ---- 白名单（codes.py 口径） ----

func isAllDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}

// bar 对齐 features._bar：进度条（frac 钳 0–1、格数四舍五入）。
func bar(frac float64, width int) string {
	f := frac
	if f < 0 {
		f = 0
	}
	if f > 1 {
		f = 1
	}
	filled := int(f*float64(width) + 0.5)
	if filled > width {
		filled = width
	}
	if filled < 0 {
		filled = 0
	}
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

// 等级表（features._DEFAULT_LEVEL_ROWS；member_xp 列已删，xp 恒 0）。
var defaultLevelRows = []struct {
	Level     int
	Name      string
	Threshold int
}{
	{1, "初幕", 0}, {2, "影迷", 100}, {3, "鉴赏家", 500},
	{4, "放映师", 1500}, {5, "造梦者", 5000}, {6, "传奇", 15000},
}

// LevelInfo 是 features._level_info 的快照形态。
type LevelInfo struct {
	Level         int
	Name          string
	XP            int
	CurThreshold  int
	NextLevel     *int
	NextName      *string
	NextThreshold *int
	XPToNext      *int
}

// LevelInfoOf 对齐 features._level_info（xp 恒 0：member_xp 列已删）。
func LevelInfoOf(user *BotUser) LevelInfo {
	xp := 0
	level := 1
	for _, t := range defaultLevelRows {
		if xp >= t.Threshold {
			level = t.Level
		}
	}
	var cur = defaultLevelRows[0]
	found := false
	for _, t := range defaultLevelRows {
		if t.Level == level {
			cur = t
			found = true
			break
		}
	}
	if !found {
		var below []struct {
			Level     int
			Name      string
			Threshold int
		}
		for _, t := range defaultLevelRows {
			if t.Threshold <= xp {
				below = append(below, t)
			}
		}
		if len(below) > 0 {
			cur = below[len(below)-1]
		} else {
			cur = defaultLevelRows[0]
		}
		level = cur.Level
	}
	info := LevelInfo{Level: cur.Level, Name: cur.Name, XP: xp, CurThreshold: cur.Threshold}
	for _, t := range defaultLevelRows {
		if t.Level > cur.Level {
			nl, nn, nt := t.Level, t.Name, t.Threshold
			xn := t.Threshold - xp
			info.NextLevel, info.NextName, info.NextThreshold, info.XPToNext = &nl, &nn, &nt, &xn
			break
		}
	}
	return info
}
