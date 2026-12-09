package tmdb

import "testing"

// NetworksFromDetails（2026-12-09 播出平台 PR-2）：详情主载荷的
// networks 是 networks 列唯一来源，解析口径在此钉住：取 name、
// strip、去空、去重保序；条目形态异常（非对象、无 name）跳过
// 而不是整批失败。TMDB 详情里 networks 只有电视剧才有，电影
// 详情天生无该字段（缺字段即空，不算异常）。
func TestNetworksFromDetails(t *testing.T) {
	data := map[string]any{"networks": []any{
		map[string]any{"id": float64(49), "name": "HBO"},
		map[string]any{"id": float64(213), "name": "  Netflix "},
		map[string]any{"id": float64(49), "name": "HBO"},
		map[string]any{"id": float64(2), "name": ""},
		map[string]any{"id": float64(3)},
		"not-a-map",
		map[string]any{"id": float64(2739), "name": "Disney+"},
	}}
	got := NetworksFromDetails(data)
	want := []string{"HBO", "Netflix", "Disney+"}
	if len(got) != len(want) {
		t.Fatalf("networks = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("networks = %v, want %v", got, want)
		}
	}
}

func TestNetworksFromDetailsEmpty(t *testing.T) {
	if got := NetworksFromDetails(nil); got != nil {
		t.Errorf("nil data = %v, want nil", got)
	}
	if got := NetworksFromDetails(map[string]any{}); len(got) != 0 {
		t.Errorf("无 networks = %v, want 空（电影详情天生无该字段）", got)
	}
	if got := NetworksFromDetails(map[string]any{
		"networks": []any{},
	}); len(got) != 0 {
		t.Errorf("空 networks = %v, want 空", got)
	}
	if got := NetworksFromDetails(map[string]any{
		"networks": []any{
			map[string]any{"id": float64(1), "name": "  "},
		},
	}); len(got) != 0 {
		t.Errorf("名字全空 = %v, want 空", got)
	}
}
