package dbx

import "testing"

// EscapeLike：%/_/\ 按字面量转义，普通文本（含中文、拼音）原样。
func TestEscapeLike(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"长津湖", "长津湖"},
		{"cjh", "cjh"},
		{"%", `\%`},
		{"_", `\_`},
		{`\`, `\\`},
		{"100%", `100\%`},
		{"a_b", `a\_b`},
		{`a\b%c_d`, `a\\b\%c\_d`},
		// 已带反斜杠的输入不能借转义翻出通配：\% 里的 % 仍须转义，
		// 且原反斜杠本身先翻倍，最终模式只匹配字面量 \%。
		{`\%`, `\\\%`},
		{`\_`, `\\\_`},
	}
	for _, c := range cases {
		if got := EscapeLike(c.in); got != c.want {
			t.Errorf("EscapeLike(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestLikeContains(t *testing.T) {
	if got := LikeContains("100%_x"); got != `%100\%\_x%` {
		t.Fatalf("LikeContains = %q", got)
	}
	if got := LikeContains("长津湖"); got != "%长津湖%" {
		t.Fatalf("LikeContains = %q", got)
	}
}
