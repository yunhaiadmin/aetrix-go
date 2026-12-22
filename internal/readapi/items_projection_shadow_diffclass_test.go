package readapi

import "testing"

// 对拍差异分类钉（2026-12-22 用户亲批口径）：同 dedup_key
// 代表翻转（快照滞后自愈）单独计数设容忍，真差异零容忍。
// 分类必须保守：拿不准一律 true_diff。
func TestClassifyShadowDiff(t *testing.T) {
	keys := map[int64]string{
		11: "lib2|movie|tmdb|t1",
		12: "lib2|movie|tmdb|t1", // 与 11 同组
		21: "lib2|movie|tmdb|t2",
		22: "lib2|movie|tmdb|t2", // 与 21 同组
		31: "lib2|movie|tmdb|t3",
		41: "", // 空键不算同组证据
		42: "",
	}
	cases := []struct {
		name string
		live []int64
		proj []int64
		want string
	}{
		{"同组代表翻转", []int64{11, 31}, []int64{12, 31}, "same_key_flip"},
		{"多处同组翻转", []int64{11, 21, 31}, []int64{12, 22, 31}, "same_key_flip"},
		{"条数不同-缺片", []int64{11, 31}, []int64{11}, "true_diff"},
		{"条数不同-多片", []int64{11}, []int64{11, 31}, "true_diff"},
		{"顺序错-相邻互换", []int64{11, 31}, []int64{31, 11}, "true_diff"},
		{"异组代表", []int64{11, 31}, []int64{21, 31}, "true_diff"},
		{"一处翻转一处真差异", []int64{11, 21}, []int64{12, 31}, "true_diff"},
		{"键缺失", []int64{99, 31}, []int64{12, 31}, "true_diff"},
		{"空键不算同组", []int64{41, 31}, []int64{42, 31}, "true_diff"},
	}
	for _, c := range cases {
		if got := classifyShadowDiff(c.live, c.proj, keys); got != c.want {
			t.Errorf("%s: classifyShadowDiff(%v,%v) = %q, want %q",
				c.name, c.live, c.proj, got, c.want)
		}
	}
}
