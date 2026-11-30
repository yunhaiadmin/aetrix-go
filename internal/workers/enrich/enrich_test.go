package enrich

import (
	"context"
	"strings"
	"testing"
	"time"
)

// rule_pack effective_hash 必须与 Python 逐字一致（规格 §6 归一化项）。
// 期望值由 cedar rule_pack.default_pack().effective_hash 实算（2026-11-30）。
func TestRulePackHashMatchesPython(t *testing.T) {
	p := DefaultRulePack()
	if p.EffectiveHash != "6c9febbbd52d6d566b52af87fee25bb9443a31de84cb245dc008089781d5e724" {
		t.Fatalf("hash mismatch: %s", p.EffectiveHash)
	}
	if len(p.EffectiveTerms) != 55 {
		t.Fatalf("terms = %d, want 55", len(p.EffectiveTerms))
	}
	if p.Name != "naming-cleanup" || p.Version != "v2" {
		t.Fatalf("pack identity: %s %s", p.Name, p.Version)
	}
}

func TestTitleTrailingYear(t *testing.T) {
	cases := []struct {
		in   string
		want *int
	}{
		{"流浪地球 (2019)", intp(2019)},
		{"流浪地球2019", intp(2019)},
		{"流浪地球", nil},
		{"流浪地球 (1899)", nil}, // 超下限
		{"流浪地球 (2099)", nil}, // 超今年+2
	}
	for _, c := range cases {
		got := TitleTrailingYear(c.in)
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("TitleTrailingYear(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestExternalBoundSQLShape(t *testing.T) {
	sql := externalBoundSQL("external_ids")
	for _, k := range ExternalIDKeys {
		if !strings.Contains(sql, `"`+k+`": "`) || !strings.Contains(sql, `"`+k+`":"`) {
			t.Errorf("externalBoundSQL missing key %s", k)
		}
	}
}

func TestNeedsProbe(t *testing.T) {
	mk := func(cols map[string]any) *Item { return NewItemFromRow(cols) }
	now := time.Now()
	if !NeedsProbe(mk(map[string]any{"probe_status": "none"})) {
		t.Error("never probed should need probe")
	}
	if NeedsProbe(mk(map[string]any{
		"probe_status": "degraded", "last_probed_at": now, "duration_ticks": int64(5),
	})) {
		t.Error("degraded terminal should not re-probe")
	}
	if NeedsProbe(mk(map[string]any{
		"probe_status": "done", "last_probed_at": now, "duration_ticks": int64(5),
	})) {
		t.Error("probed with duration should not re-probe")
	}
}

func TestClearBlankIdentity(t *testing.T) {
	it := NewItemFromRow(map[string]any{"tmdb_id": "  ", "imdb_id": "tt123"})
	ClearBlankIdentity(it)
	if it.Get("tmdb_id") != nil {
		t.Error("blank tmdb_id should be cleared to nil")
	}
	if it.Get("imdb_id") != "tt123" {
		t.Error("real imdb_id must be untouched")
	}
}

func TestItemKind(t *testing.T) {
	if itemKind("series") != "series" || itemKind("folder") != "" {
		t.Error("itemKind mapping wrong")
	}
}

// TestVerifyOutboundURL 对齐 outbound_http.verify_outbound_url 的
// 判定表（字面 IP 与 localhost，不依赖外网 DNS）。
func TestVerifyOutboundURL(t *testing.T) {
	ctx := context.Background()
	blocked := []string{
		"http://127.0.0.1/x.jpg",
		"http://10.0.0.5/x.jpg",
		"http://172.16.0.9/x.jpg",
		"http://192.168.1.1/x.jpg",
		"http://169.254.1.1/x.jpg",
		"http://240.0.0.1/x.jpg",
		"http://0.0.0.0/x.jpg",
		"http://[::1]/x.jpg",
		"http://[::ffff:127.0.0.1]/x.jpg",
		"http://localhost/x.jpg",
		"ftp://8.8.8.8/x.jpg",
		"http://user:pass@8.8.8.8/x.jpg",
		"http:///x.jpg",
		"not-a-url",
	}
	for _, u := range blocked {
		if err := verifyOutboundURL(ctx, u); err == nil {
			t.Errorf("expected blocked: %s", u)
		}
	}
	allowed := []string{
		"http://8.8.8.8/x.jpg",
		"https://1.1.1.1:8443/x.jpg",
	}
	for _, u := range allowed {
		if err := verifyOutboundURL(ctx, u); err != nil {
			t.Errorf("expected allowed: %s (%v)", u, err)
		}
	}
}
