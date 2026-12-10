package scan

import (
	"encoding/json"
	"os"
	"testing"
)

// 解析对拍：语料由 Python scanner.parse_media_filename 原函数生成
// （tools/workers-parity/scanner/gen_parse_corpus.py），逐例全等才算过。
type corpusCase struct {
	Path       string `json:"path"`
	LibType    string `json:"library_type"`
	Name       string `json:"name"`
	Year       *int   `json:"year"`
	Season     *int   `json:"season"`
	Episode    *int   `json:"episode"`
	EpisodeEnd *int   `json:"episode_end"`
}

func eqPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func TestParseCorpusParity(t *testing.T) {
	raw, err := os.ReadFile("testdata/parse_corpus.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []corpusCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	bad := 0
	for _, c := range cases {
		got := ParseMediaFilename(c.Path, c.LibType)
		if got.Name != c.Name || !eqPtr(got.Year, c.Year) ||
			!eqPtr(got.Season, c.Season) || !eqPtr(got.Episode, c.Episode) ||
			!eqPtr(got.EpisodeEnd, c.EpisodeEnd) {
			bad++
			t.Errorf("MISMATCH %s [%s]\n  py: name=%q year=%v season=%v ep=%v end=%v\n  go: name=%q year=%v season=%v ep=%v end=%v",
				c.Path, c.LibType, c.Name, pval(c.Year), pval(c.Season), pval(c.Episode), pval(c.EpisodeEnd),
				got.Name, pval(got.Year), pval(got.Season), pval(got.Episode), pval(got.EpisodeEnd))
		}
	}
	if bad > 0 {
		t.Fatalf("%d/%d mismatch", bad, len(cases))
	}
}

func pval(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

// TestParseEpisodeNumberForms 集号提取回归（L-085 上游根因）：
// S01EP09 / S01EE01 / S0101 / S<年份>E<集号> / [01] 五种实盘写法
// 必须提得出集号，无集号文件名不误提。S0101（第 57 例）与 S1960E03
// （第 75 例）的 tvshows 用例与 parse_corpus 同源——Python 原函数
// 亦漏提，本修复有意偏离 Python 口径，语料已同步改 expectation。
func TestParseEpisodeNumberForms(t *testing.T) {
	intp := func(v int) *int { return &v }
	cases := []struct {
		path    string
		libType string
		season  *int
		episode *int
		end     *int
	}{
		// 样张 1：S01EP09（E 后夹 P，旧模式要求 E 后紧跟数字）。
		{"mount://2/video/剧集/日韩剧/杀之 (2019)/Season 01/杀之.Blue.Eye.S01EP09.rmvb", "tvshows", intp(1), intp(9), nil},
		{"mount://2/video/剧集/日韩剧/杀之 (2019)/Season 01/杀之.Blue.Eye.S01EP10.rmvb", "tvshows", intp(1), intp(10), nil},
		{"mount://2/video/剧集/日韩剧/杀之 (2019)/Season 01/杀之.Blue.Eye.S01EP12.rmvb", "tvshows", intp(1), intp(12), nil},
		// 样张 2：方括号集号（[01] 后紧跟另一组方括号标签）。
		{"mount://1/nastool/动漫/街角魔族 (2019)/Season 0/[Airota&Nekomoe kissaten&VCB-Studio] Machikado Mazoku Mini [01][Ma10p_1080p][x265_flac].mkv", "tvshows", intp(0), intp(1), nil},
		{"mount://1/nastool/动漫/街角魔族 (2019)/Season 0/[Airota&Nekomoe kissaten&VCB-Studio] Machikado Mazoku Mini [02][Ma10p_1080p][x265_flac].mkv", "tvshows", intp(0), intp(2), nil},
		{"[KTXP][Plastic_Memories][05][GB][1080p][BDrip].mp4", "tvshows", intp(1), intp(5), nil},
		// 同类残余 1：S01EE01（双 E）。
		{"/media/剧集/东方华尔街/Season 01/东方华尔街.The.Trading.Floor.S01EE01.1080p.mkv", "tvshows", intp(1), intp(1), nil},
		{"/media/剧集/东方华尔街/Season 01/东方华尔街.The.Trading.Floor.S01EE05.1080p.mkv", "tvshows", intp(1), intp(5), nil},
		// 同类残余 2：S0101 粘连式。
		{"/media/剧集/某剧/Season 01/一吻不定情.S0101.1080p.mp4", "tvshows", intp(1), intp(1), nil},
		{"/media/剧集/某剧/Season 01/一吻不定情.S0110.1080p.mp4", "tvshows", intp(1), intp(10), nil},
		{"/media/剧集/某剧/Season 02/某剧.S0215.1080p.mp4", "tvshows", intp(2), intp(15), nil},
		// 同类残余 3：S<年份>E<集号>（季号年份，集号只补 E 数、季号
		// 仍从目录取；猫和老鼠 322 行即此形，全是 Season 1940）。
		{"/media/剧集/猫和老鼠/Season 1940/Tom and Jerry (1940) - S1940E01 - Puss Gets the Boot.mkv", "tvshows", intp(19), intp(1), nil},
		{"/media/剧集/猫和老鼠/Season 1940/Tom and Jerry (1940) - S1940E68 - The Last Episode.mkv", "tvshows", intp(19), intp(68), nil},
		{"/media/剧集/某剧/Season 2020/某剧.S2020E05.mkv", "tvshows", intp(20), intp(5), nil},
		// 区间形态同步带 P：S01EP02-EP03 / S01EP02E03。
		{"/media/剧集/某剧/Season 01/某剧.S01EP02-EP03.mkv", "tvshows", intp(1), intp(2), intp(3)},
		{"/media/剧集/某剧/Season 01/某剧.S01EP02E03.mkv", "tvshows", intp(1), intp(2), intp(3)},
		// 既有形态不退化。
		{"/media/剧集/琅琊榜/Season 1/琅琊榜.S01E01.1080p.mkv", "tvshows", intp(1), intp(1), nil},
		{"/media/剧集/海绵宝宝/Season 1/SpongeBob.S01E27E28.mkv", "tvshows", intp(1), intp(27), intp(28)},
		// 反例：无集号不误提。
		{"/media/剧集/幸存者/Season 31/幸存者：柬埔寨之第二次机会 第三十一季(2015) - 1080p.mkv", "tvshows", intp(31), nil, nil},
		{"/media/电影/第四公民 [2].mkv", "tvshows", nil, nil, nil},
		{"/media/电影/第四公民 [2].mkv", "movies", nil, nil, nil},
		{"/media/电影/纯标记 [2].mkv", "tvshows", nil, nil, nil},
		{"/media/电影/某片 [2024].mkv", "movies", nil, nil, nil},
		{"/media/剧集/某剧/Season 01/某剧.S01E.Pilot.mkv", "tvshows", intp(1), nil, nil},
		{"/media/剧集/某剧/Season 01/某剧.S01.1080p.mkv", "tvshows", intp(1), nil, nil},
		// S + 8 位数字串不是 SxxExx（尾守卫拦住）。
		{"/media/剧集/某剧/Season 01/某剧.S20240101.mkv", "tvshows", intp(1), nil, nil},
	}
	for _, c := range cases {
		got := ParseMediaFilename(c.path, c.libType)
		if !eqPtr(got.Season, c.season) || !eqPtr(got.Episode, c.episode) || !eqPtr(got.EpisodeEnd, c.end) {
			t.Errorf("ParseMediaFilename(%q, %q): season=%v episode=%v end=%v, want season=%v episode=%v end=%v",
				c.path, c.libType, pval(got.Season), pval(got.Episode), pval(got.EpisodeEnd),
				pval(c.season), pval(c.episode), pval(c.end))
		}
	}
}
