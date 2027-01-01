package pinyin

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

func TestFullEdgeCases(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"ABC", "abc"},
		{"Hello World", "helloworld"},
		{"长津湖", "zhangjinhu"},
		{"重庆", "chongqing"},
		{"朝阳", "zhaoyang"},
		{"音乐", "yinyue"},
		{"重新", "chongxin"},
		{"行长", "hangzhang"},
		{"The Shawshank Redemption", "theshawshankredemption"},
		{"女人", "nvren"},
		{"绿", "lv"},
		{"a1b2", "a1b2"},
		{"你好世界", "nihaoshijie"},
		{"S01E01", "s01e01"},
		{"哈利·波特", "halibote"},
		{"  前后空格  ", "qianhoukongge"},
		{"007", "007"},
		{"侏罗纪世界3", "zhuluojishijie3"},
		{"——", ""},
		{"A·B", "ab"},
		{"三体Ⅱ", "santi"},
		{"龙与地下城：侠盗荣耀", "longyudixiachengxiadaorongyao"},
		// _has_cjk guard: no rune in U+4E00..U+9FFF means pypinyin never
		// runs and the name is only compacted. 〇 (U+3007) and 㐀 (CJK
		// Extension A) have pinyin readings, but pinyin_full still
		// returns "" for them on their own.
		{"〇", ""},
		{"㐀", ""},
		{"豈", ""},
		{"㐀A", "a"},
		// With a basic CJK character present, the pypinyin path runs and
		// the out-of-range characters get their readings too.
		{"〇二", "linger"},
		{"㐀二", "qiuer"},
		{"中㐀", "zhongqiu"},
		{"𐀀二", "er"},
	}
	for _, c := range cases {
		if got := Full(c.in); got != c.want {
			t.Errorf("Full(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestFullGolden256 replays the 256 real titles whose pinyin_full output was
// captured from pypinyin 0.55.0 (the version pinned by cedar-stack).
func TestFullGolden256(t *testing.T) {
	f, err := os.Open("testdata/titles_golden.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	n := 0
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		title, want, ok := strings.Cut(line, "\t")
		if !ok {
			t.Fatalf("golden line %d has no tab: %q", n+1, line)
		}
		if got := Full(title); got != want {
			t.Errorf("Full(%q) = %q, want %q", title, got, want)
		}
		n++
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 256 {
		t.Fatalf("golden file has %d titles, want 256", n)
	}
}

// TestInitialsVariantsHeteronym 多音字变体：主串取第一读音、
// 变体含用户按另一读音打的首字母串（《长津湖》zjh→cjh、
// 《重庆森林》zqsl→cqsl，重庆的「重」还有 tong 异读 tqsl）。
func TestInitialsVariantsHeteronym(t *testing.T) {
	cases := []struct {
		name, primary, variants string
	}{
		{"长津湖", "zjh", "cjh"},
		{"重庆森林", "zqsl", "cqsl tqsl"},
		{"肖申克的救赎", "xskdjs", ""},               // 无多音字（首字母异读口径）→ 空
		{"The Shawshank", "the shawshank", ""}, // 无基本 CJK → 空
		{"", "", ""},
		{"长", "z", "c"},
	}
	for _, c := range cases {
		if got := Initials(c.name); got != c.primary {
			t.Errorf("Initials(%q) = %q, want %q", c.name, got, c.primary)
		}
		if got := InitialsVariants(c.name); got != c.variants {
			t.Errorf("InitialsVariants(%q) = %q, want %q", c.name, got, c.variants)
		}
	}
}

// TestInitialsVariantsCap 组合上限：满是多音字的长标题封顶
// MaxInitialsVariants 个变体、每串与主串等长、单字替换排在
// 双字替换之前（截断先保单字异读）。
func TestInitialsVariantsCap(t *testing.T) {
	name := "长长长长长长长长长长" // 10 个多音字，组合 2^10-1
	primary := Initials(name)
	vs := strings.Fields(InitialsVariants(name))
	if len(vs) != MaxInitialsVariants {
		t.Fatalf("variants = %d, want cap %d", len(vs), MaxInitialsVariants)
	}
	for i, v := range vs {
		if len(v) != len(primary) {
			t.Fatalf("variant %q len != primary %q", v, primary)
		}
		if v == primary {
			t.Fatalf("variant %d equals primary", i)
		}
	}
	// 前 10 个是单字替换（恰一位与主串不同）。
	for i := 0; i < 10; i++ {
		diff := 0
		for j := 0; j < len(primary); j++ {
			if vs[i][j] != primary[j] {
				diff++
			}
		}
		if diff != 1 {
			t.Errorf("variant %d %q diff=%d, want single substitution", i, vs[i], diff)
		}
	}
}

func BenchmarkFull(b *testing.B) {
	titles := []string{
		"长津湖",
		"肖申克的救赎",
		"龙与地下城：侠盗荣耀",
		"The Shawshank Redemption",
		"哈利·波特与魔法石",
	}
	for i := 0; i < b.N; i++ {
		Full(titles[i%len(titles)])
	}
}
