package readapi

import "testing"

// TestSearchPrefilterNeeded 钉字元预筛门控：全部变体都有 ≥3 连续
// 字母/数字串（ILIKE trigram 索引可用）时不预筛——生产实测带
// 预筛的 bitmap recheck 逐行重算 search_vec，「第 1 集」COUNT
// 2.37s→0.13s、「xia」9.59s→0.32s（2026-12-16 晚高峰慢形态）。
// 任一变体无 trigram（1–2 字词）仍预筛，结果口径不变。
func TestSearchPrefilterNeeded(t *testing.T) {
	cases := []struct {
		variants []string
		want     bool
	}{
		{[]string{"第 1 集"}, false},        // 递归搜集生产慢形态
		{[]string{"xia"}, false},          // 无 Limit 递归搜索慢形态
		{[]string{"xian"}, false},         //
		{[]string{"流浪地球"}, false},         //
		{[]string{"ab"}, true},            // 2 字词无 trigram
		{[]string{"集"}, true},             // 1 字词
		{[]string{"第1集"}, false},          // 3 连字
		{[]string{"a b"}, false},          // 多串靠填充 trigram 走索引
		{[]string{"流浪地球", "流浪"}, true},   // 任一变体短即预筛
		{[]string{"流浪地球", "the wandering earth"}, false},
		{nil, true},
	}
	for _, c := range cases {
		if got := searchPrefilterNeeded(c.variants); got != c.want {
			t.Errorf("searchPrefilterNeeded(%q) = %v, want %v", c.variants, got, c.want)
		}
	}
}
