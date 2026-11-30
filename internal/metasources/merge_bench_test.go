package metasources

import "testing"

func intp(v int) *int         { return &v }
func strp(v string) *string   { return &v }
func f64p(v float64) *float64 { return &v }

// BenchmarkMerge 对应 s0metaengine/bench.py（Python _merge ×10000）：
// 同一组多源 Hit 输入反复合并，量纯函数开销。数字入 scan-scrape-spec
// S0 实现小节。
func BenchmarkMerge(b *testing.B) {
	hits := []*Hit{
		{Source: "bangumi", Lang: "zh", Title: "进击的巨人", OriginalTitle: "進撃の巨人",
			Year: intp(2013), Poster: strp("https://img/bgm.jpg"),
			ExternalIDs: map[string]string{"bangumi": "75759"}},
		{Source: "douban", Lang: "zh", Title: "进击的巨人", OriginalTitle: "進撃の巨人",
			Overview: "一百年前，巨人突然出现……", Rating: f64p(9.6), Year: intp(2013),
			ExternalIDs: map[string]string{"douban": "26712345"}},
		{Source: "tmdb", Lang: "en", Title: "Attack on Titan", OriginalTitle: "進撃の巨人",
			Overview: "Humankind builds walls…", Genres: []string{"Animation", "Action"},
			Rating: f64p(8.7), Year: intp(2013), Poster: strp("https://img/tmdb.jpg"),
			ExternalIDs: map[string]string{"tmdb": "1429", "imdb": "tt2560140"}},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		result := &CollectResult{}
		Merge(result, hits)
	}
}
