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
