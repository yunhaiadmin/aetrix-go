package probe

import (
	"regexp"
	"strings"
)

// 片段派生（media_segments.derive_chapter_segments 的移植）：按章节名
// 正则分类 intro/recap/outro，每类型只取最早命中一章；片段区间为
// [本章起点, 下一章起点)，outro 终点取条目时长；end<=start 跳过。
var (
	introRe   = regexp.MustCompile(`(?i)intro|opening|片头|开场|theme|\bop\b`)
	recapRe   = regexp.MustCompile(`(?i)recap|previously|前情提要|上集回顾`)
	outroRe   = regexp.MustCompile(`(?i)credits|ending|片尾|staff|cast|\bed\b`)
	unnamedRe = regexp.MustCompile(`^\s*(chapter\s*)?\d+\s*$`)
)

var chapterTypeRes = []struct {
	typ string
	re  *regexp.Regexp
}{
	{"intro", introRe},
	{"recap", recapRe},
	{"outro", outroRe},
}

// DerivedSegment 是派生出的一条片头/片尾片段。
type DerivedSegment struct {
	Type        string
	StartTicks  int64
	EndTicks    int64
	ChapterName string
}

// DeriveChapterSegments 按章节表派生片段（chapters 须已按起点排序）。
func DeriveChapterSegments(chapters []Chapter, durationTicks int64) []DerivedSegment {
	taken := map[string]bool{}
	var out []DerivedSegment
	for i, ch := range chapters {
		name := strings.TrimSpace(ch.Name)
		if name == "" || unnamedRe.MatchString(name) {
			continue
		}
		var end int64
		if i+1 < len(chapters) {
			end = chapters[i+1].StartTicks
		} else {
			end = durationTicks
		}
		for _, t := range chapterTypeRes {
			if taken[t.typ] || !t.re.MatchString(name) {
				continue
			}
			e := end
			if t.typ == "outro" {
				e = durationTicks
			}
			if e <= ch.StartTicks {
				continue
			}
			taken[t.typ] = true
			out = append(out, DerivedSegment{
				Type: t.typ, StartTicks: ch.StartTicks, EndTicks: e, ChapterName: name,
			})
		}
	}
	return out
}
