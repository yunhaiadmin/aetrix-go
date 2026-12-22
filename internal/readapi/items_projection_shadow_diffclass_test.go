package readapi

import "testing"

// 对拍差异分类钉（2026-12-22 用户亲批口径）：快照滞后自愈
// 类（same_key_flip 代表翻转 / lag_new 滞后新增 / lag_gone
// 滞后消失）单独计数合计设容忍，真差异零容忍。分类必须
// 保守：证据不足、混合形态、跨重建仍差异一律 true_diff。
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
		name    string
		live    []int64
		proj    []int64
		lagNew  map[int64]bool // 证据层判定：资格生效晚于投影构建
		lagGone map[int64]bool // 证据层判定：删除/解绑晚于投影构建
		want    string
	}{
		{"同组代表翻转", []int64{11, 31}, []int64{12, 31}, nil, nil, "same_key_flip"},
		{"多处同组翻转", []int64{11, 21, 31}, []int64{12, 22, 31}, nil, nil, "same_key_flip"},
		{"条数不同-缺片无证据", []int64{11, 31}, []int64{11}, nil, nil, "true_diff"},
		{"条数不同-多片无证据", []int64{11}, []int64{11, 31}, nil, nil, "true_diff"},
		{"顺序错-相邻互换", []int64{11, 31}, []int64{31, 11}, nil, nil, "true_diff"},
		{"异组代表", []int64{11, 31}, []int64{21, 31}, nil, nil, "true_diff"},
		{"一处翻转一处真差异", []int64{11, 21}, []int64{12, 31}, nil, nil, "true_diff"},
		{"键缺失", []int64{99, 31}, []int64{12, 31}, nil, nil, "true_diff"},
		{"空键不算同组", []int64{41, 31}, []int64{42, 31}, nil, nil, "true_diff"},
		// lag_new：live 多出、剔除后与投影逐字一致、且每条
		// 都有资格生效晚于构建的证据（2026-12-22 22:56 样本形态）。
		{"滞后新增一条", []int64{11, 31, 21}, []int64{11, 21},
			map[int64]bool{31: true}, nil, "lag_new"},
		{"滞后新增多条", []int64{31, 11, 21}, []int64{11},
			map[int64]bool{31: true, 21: true}, nil, "lag_new"},
		{"滞后新增证据缺一条", []int64{31, 11, 21}, []int64{11},
			map[int64]bool{31: true}, nil, "true_diff"},
		{"新增但顺序也错", []int64{21, 31, 11}, []int64{11, 21},
			map[int64]bool{31: true}, nil, "true_diff"},
		// lag_gone：投影多出、剔除后与 live 逐字一致、且每条
		// 都有删除/解绑晚于构建的证据。
		{"滞后消失一条", []int64{11, 21}, []int64{11, 31, 21},
			nil, map[int64]bool{31: true}, "lag_gone"},
		{"滞后消失证据缺失", []int64{11, 21}, []int64{11, 31, 21},
			nil, nil, "true_diff"},
		// 混合滞后（新增+消失、翻转+新增）保守归真差异，
		// 不让复合形态洗掉真问题。
		{"新增消失混合", []int64{11, 31}, []int64{11, 21},
			map[int64]bool{31: true}, map[int64]bool{21: true}, "true_diff"},
		{"翻转新增混合", []int64{11, 31, 21}, []int64{12, 21},
			map[int64]bool{31: true}, nil, "true_diff"},
	}
	for _, c := range cases {
		if got := classifyShadowDiff(c.live, c.proj, keys, c.lagNew, c.lagGone); got != c.want {
			t.Errorf("%s: classifyShadowDiff(%v,%v) = %q, want %q",
				c.name, c.live, c.proj, got, c.want)
		}
	}
}

// 证据层判定钉：资格/删除时刻必须严格晚于投影构建时刻才算
// 滞后；等于或早于（跨重建仍差异）一律不算，证据缺失不算。
func TestShadowLagEvidence(t *testing.T) {
	// 时刻以 unix 秒构造，computedAt=1000。
	cases := []struct {
		name       string
		eligible   bool
		eligAt     int64 // 0 = 无证据
		deletedAt  int64
		projWinner bool // 投影快照里已是货架赢家
		wantNew    bool
		wantGone   bool
	}{
		{"资格晚于构建", true, 1001, 0, false, true, false},
		{"资格等于构建", true, 1000, 0, false, false, false},
		{"资格早于构建-跨重建仍差异", true, 999, 0, false, false, false},
		{"资格无证据", true, 0, 0, false, false, false},
		{"投影已是赢家却缺席", true, 1001, 0, true, false, false},
		{"删除晚于构建", false, 0, 1001, false, false, true},
		{"删除早于构建-跨重建仍差异", false, 0, 999, false, false, false},
		{"解绑晚于构建", false, 1001, 0, false, false, true},
		{"消失无证据", false, 0, 0, false, false, false},
		{"仍有资格不算消失", true, 1001, 1001, false, true, false},
	}
	for _, c := range cases {
		newOK, goneOK := shadowLagEvidence(c.eligible, c.eligAt, c.deletedAt, c.projWinner, 1000)
		if newOK != c.wantNew || goneOK != c.wantGone {
			t.Errorf("%s: shadowLagEvidence = (%v,%v), want (%v,%v)",
				c.name, newOK, goneOK, c.wantNew, c.wantGone)
		}
	}
}
