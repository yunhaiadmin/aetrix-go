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
