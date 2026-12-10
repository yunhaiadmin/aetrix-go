package readapi

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// 分段计时日志（批 1 观测先行）：H2 /Items 普通分支三段（候选拉取 /
// 去重 / 回取+DTO）的耗时与行数，必须是一行合法 JSON 且带 request_id。

func parseItemsLogLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	out := strings.TrimRight(buf.String(), "\n")
	if out == "" {
		t.Fatal("期望一条分段日志，实际无输出")
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("分段日志不是合法 JSON：%v，行：%s", err, out)
	}
	return m
}

func TestLogItemsSegments(t *testing.T) {
	var buf bytes.Buffer
	s := failTestServer(&buf)
	ctx := httpx.WithRequestID(context.Background(), "req-items-1")
	s.logItemsSegments(ctx, itemsSegments{
		Branch:      "ordinary",
		CandidateMs: 1800, CandidateRows: 120000,
		DedupMs: 900, DedupIn: 120000, DedupOut: 54000,
		PageMs: 350, PageRows: 100,
		TotalMs: 3050,
	})
	m := parseItemsLogLine(t, &buf)
	if m["msg"] != "items segments" {
		t.Fatalf("msg = %v, want items segments", m["msg"])
	}
	if m["request_id"] != "req-items-1" {
		t.Fatalf("request_id = %v, want req-items-1", m["request_id"])
	}
	for k, want := range map[string]any{
		"branch":       "ordinary",
		"candidate_ms": float64(1800), "candidate_rows": float64(120000),
		"dedup_ms": float64(900), "dedup_in": float64(120000), "dedup_out": float64(54000),
		"page_ms": float64(350), "page_rows": float64(100),
		"total_ms": float64(3050),
	} {
		if m[k] != want {
			t.Fatalf("%s = %v, want %v（全部：%v）", k, m[k], want, m)
		}
	}
}

// TestFacetCoversHot：namedItems 段的冷/热判定——全部名字的派生
// 封面与 logo 映射都在 60 秒缓存里才算 hot；任一缺失即 cold。
func TestFacetCoversHot(t *testing.T) {
	s := &Server{
		facetCovers: newTTLMap[string, facetCover](time.Minute),
		facetLogos:  newTTLMap[string, map[string]string](time.Minute),
	}
	s.facetCovers.set("studio:A", facetCover{primaryID: 1, tag: "vb-aaa"})
	s.facetLogos.set("studio", map[string]string{"A": "/logo/a.png"})
	if !s.FacetCoversHot("Studio", []string{"A"}) {
		t.Fatal("封面与 logo 都在缓存里时应判 hot")
	}
	if s.FacetCoversHot("Studio", []string{"A", "B"}) {
		t.Fatal("B 的封面不在缓存里时应判 cold")
	}
	if s.FacetCoversHot("Network", []string{"A"}) {
		t.Fatal("network 的 logo 映射不在缓存里时应判 cold")
	}
	if !s.FacetCoversHot("Studio", nil) {
		t.Fatal("空名单时应判 hot（无回源工作）")
	}
	s.facetCovers.set("genre:A", facetCover{primaryID: 2, tag: "vb-bbb"})
	if !s.FacetCoversHot("Genre", []string{"A"}) {
		t.Fatal("Genre 无 logo 映射，hot 只看封面缓存")
	}
	if s.FacetCoversHot("Genre", []string{"A", "B"}) {
		t.Fatal("Genre 里 B 的封面不在缓存里时应判 cold")
	}
}
