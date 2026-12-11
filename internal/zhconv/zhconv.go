// Package zhconv 是繁简转换的唯一实现（工程攻坚批 15a/16 收口：
// 内嵌映射表替代 liuzl/gocc，连带清掉 cedar-go/da 两个老库）。
//
// 两套口径并存、互不冒充，调用方按原口径选用：
//
//   - ToSimplified / ToTraditional：OpenCC t2s/s2t 口径，与原 gocc
//     逐字等价。词典 data/{TS,ST}{Phrases,Characters}.txt 原样取自
//     gocc 内嵌的 OpenCC 词典（Apache-2.0，见 data/NOTICE）；
//     匹配规则复刻 gocc.Convert：先查词组表、命中取最长键，
//     词组表无命中才查单字表；多候选值取第一个。
//     readapi 搜索归一化与 tgbot inline 搜索用这套。
//   - CharToSimplified / CharToTraditional：逐字映射口径，表
//     data/zh_{t2s,s2t}.txt 由原 internal/workers/tmdb 的
//     zht2s_gen.go/zhs2t_gen.go（cedar-stack zhconv 码表）机械
//     转出，逐字等价。TMDB 标题归一化用这套——两套表实测不一致
//     （T2S 694/179 字互缺、16 字值不同），不许互相替代。
package zhconv

import (
	_ "embed"
	"strings"
	"sync"
	"unicode/utf8"
)

//go:embed data/TSPhrases.txt
var tsPhrases string

//go:embed data/TSCharacters.txt
var tsCharacters string

//go:embed data/STPhrases.txt
var stPhrases string

//go:embed data/STCharacters.txt
var stCharacters string

//go:embed data/zh_t2s.txt
var zhT2SData string

//go:embed data/zh_s2t.txt
var zhS2TData string

// dict 是一张「键 -> 首选值」映射表，maxRunes 是最长键的字数。
type dict struct {
	m        map[string]string
	maxRunes int
}

// parseDict 解析 OpenCC txt 词典格式：每行「键<TAB>值 [候选…]」，
// 多候选取第一个（与 gocc/da.Build + Convert 的口径一致）；
// 重复键后行覆盖前行（da 的 trie Insert 同口径，实测四表均无重键）。
func parseDict(data string) dict {
	d := dict{m: make(map[string]string, 4096)}
	for _, line := range strings.Split(data, "\n") {
		key, rest, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		d.m[key] = fields[0]
		if n := utf8.RuneCountInString(key); n > d.maxRunes {
			d.maxRunes = n
		}
	}
	return d
}

// converter 是一条转换链：按序查表，前表有任一前缀命中即用其最长键，
// 不再查后表（gocc 的 group 语义）。
type converter struct {
	dicts []dict
}

func (c *converter) convert(s string) string {
	if s == "" {
		return s
	}
	// 预计算每个 rune 的字节偏移，末尾补 len(s) 作哨兵。
	offs := make([]int, 0, len(s)/2+2)
	for i := range s {
		offs = append(offs, i)
	}
	offs = append(offs, len(s))
	n := len(offs) - 1

	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < n; {
		matched := 0
		for _, d := range c.dicts {
			limit := d.maxRunes
			if limit > n-i {
				limit = n - i
			}
			for l := limit; l >= 1; l-- {
				if v, ok := d.m[s[offs[i]:offs[i+l]]]; ok {
					b.WriteString(v)
					matched = l
					break
				}
			}
			if matched > 0 {
				break
			}
		}
		if matched == 0 {
			// 无命中原样输出该 rune；非法 UTF-8 字节按 gocc 的
			// range 语义输出 U+FFFD。
			r, _ := utf8.DecodeRuneInString(s[offs[i]:])
			b.WriteRune(r)
			matched = 1
		}
		i += matched
	}
	return b.String()
}

var (
	openCCOnce sync.Once
	t2sConv    *converter
	s2tConv    *converter
)

func openCC() {
	openCCOnce.Do(func() {
		t2sConv = &converter{dicts: []dict{parseDict(tsPhrases), parseDict(tsCharacters)}}
		s2tConv = &converter{dicts: []dict{parseDict(stPhrases), parseDict(stCharacters)}}
	})
}

// ToSimplified 繁体转简体（OpenCC t2s 口径，原 gocc.New("t2s")）。
func ToSimplified(s string) string {
	openCC()
	return t2sConv.convert(s)
}

// ToTraditional 简体转繁体（OpenCC s2t 口径，原 gocc.New("s2t")）。
func ToTraditional(s string) string {
	openCC()
	return s2tConv.convert(s)
}

var (
	charOnce sync.Once
	charT2S  map[rune]rune
	charS2T  map[rune]rune
)

func parseCharDict(data string) map[rune]rune {
	m := make(map[rune]rune, 4096)
	for _, line := range strings.Split(data, "\n") {
		key, rest, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok {
			continue
		}
		kr, _ := utf8.DecodeRuneInString(key)
		vr, _ := utf8.DecodeRuneInString(rest)
		if kr == utf8.RuneError || vr == utf8.RuneError {
			continue
		}
		m[kr] = vr
	}
	return m
}

func charDicts() {
	charOnce.Do(func() {
		charT2S = parseCharDict(zhT2SData)
		charS2T = parseCharDict(zhS2TData)
	})
}

func charConvert(s string, m map[rune]rune) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if v, ok := m[r]; ok {
			b.WriteRune(v)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// CharToSimplified 逐字繁转简（zhconv 码表口径，TMDB 归一化用）。
func CharToSimplified(s string) string {
	charDicts()
	return charConvert(s, charT2S)
}

// CharToTraditional 逐字简转繁（zhconv 码表口径，TMDB 归一化用）。
func CharToTraditional(s string) string {
	charDicts()
	return charConvert(s, charS2T)
}
