package readapi

import "testing"

// TestScoreItemPinyinVariants 多音字变体打分：《长津湖》主串
// zjh、变体 cjh，按 cjh 打与按 zjh 打同分（精确 52）；
// 《重庆森林》主串 zqsl、变体 "cqsl tqsl"，第二串也逐串命中。
func TestScoreItemPinyinVariants(t *testing.T) {
	s := testServer(t)
	changjin := &Item{
		Name:                   strPtr("长津湖"),
		PinyinFull:             strPtr("zhangjinhu"),
		PinyinInitials:         strPtr("zjh"),
		PinyinInitialsVariants: strPtr("cjh"),
	}
	if got := s.scoreItem(changjin, "cjh"); got != 52 {
		t.Errorf("scoreItem(长津湖, cjh) = %d, want 52", got)
	}
	if got := s.scoreItem(changjin, "zjh"); got != 52 {
		t.Errorf("scoreItem(长津湖, zjh) = %d, want 52", got)
	}
	if got := s.scoreItem(changjin, "cj"); got != 50 {
		t.Errorf("scoreItem(长津湖, cj) = %d, want 50 (variant prefix)", got)
	}
	chongqing := &Item{
		Name:                   strPtr("重庆森林"),
		PinyinFull:             strPtr("zhongqingsenlin"),
		PinyinInitials:         strPtr("zqsl"),
		PinyinInitialsVariants: strPtr("cqsl tqsl"),
	}
	if got := s.scoreItem(chongqing, "cqsl"); got != 52 {
		t.Errorf("scoreItem(重庆森林, cqsl) = %d, want 52", got)
	}
	if got := s.scoreItem(chongqing, "tqsl"); got != 52 {
		t.Errorf("scoreItem(重庆森林, tqsl) = %d, want 52", got)
	}
	// 无变体行不误命中。
	plain := &Item{
		Name:                   strPtr("肖申克的救赎"),
		PinyinInitials:         strPtr("xskdjs"),
		PinyinInitialsVariants: strPtr(""),
	}
	if got := s.scoreItem(plain, "cjh"); got != 0 {
		t.Errorf("scoreItem(肖申克的救赎, cjh) = %d, want 0", got)
	}
}

// TestPinyinVariantPrefilterGate 变体词预筛门控：≥3 字变体词
// （cjh/cqsl）不走字元预筛、ILIKE trigram 直达变体列；2 字
// 变体短词（cj）仍预筛且 vec 不含变体 gram——已知短词召回
// 缺口（见 textutil.go searchPrefilterNeeded 注释），本测试钉
// 住该口径，改 vec 签名时须同步改这里。
func TestPinyinVariantPrefilterGate(t *testing.T) {
	if searchPrefilterNeeded([]string{"cjh"}) {
		t.Error("cjh (3 letters) must not need prefilter")
	}
	if searchPrefilterNeeded([]string{"cqsl"}) {
		t.Error("cqsl (4 letters) must not need prefilter")
	}
	if !searchPrefilterNeeded([]string{"cj"}) {
		t.Error("cj (2 letters) still prefilters: documented short-variant recall gap")
	}
}
