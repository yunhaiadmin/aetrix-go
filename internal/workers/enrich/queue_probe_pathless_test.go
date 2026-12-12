package enrich

// 回归：无 file_path 的行（series/season/占位行）不排探测队列。
// 2026-12-12 生产 2 条 series probe_status='pending' 残留：
// MaybeQueueProbe 按「从未探过」排队，ClaimRows shape 要求有
// 路径永不认领，Triage 扫 skipped 后 enrich 又排回 pending。

import "testing"

func TestMaybeQueueProbeSkipsPathless(t *testing.T) {
	e := &Env{}
	series := NewItemFromRow(map[string]any{
		"item_type": "series", "file_path": nil,
		"probe_status": "skipped", "duration_ticks": int64(0),
	})
	e.MaybeQueueProbe(series)
	if got := series.Str("probe_status"); got != "skipped" {
		t.Errorf("无路径 series 排队后 probe_status = %q，want skipped（不排队）", got)
	}

	ep := NewItemFromRow(map[string]any{
		"item_type": "episode", "file_path": "mount://2/国产剧/剧A/S01E01.mkv",
		"probe_status": "skipped", "duration_ticks": int64(0),
	})
	e.MaybeQueueProbe(ep)
	if got := ep.Str("probe_status"); got != "pending" {
		t.Errorf("有路径 episode 排队后 probe_status = %q，want pending（照常排队）", got)
	}
}
