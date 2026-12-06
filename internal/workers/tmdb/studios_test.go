package tmdb

import "testing"

// StudiosFromDetails（2026-12-07 播出平台治本）：详情主载荷的
// production_companies 是 studios 列唯一的新增来源，解析口径
// 在此钉住：取 name、strip、去空、去重保序；条目形态异常
// （非对象、无 name）跳过而不是整批失败。
func TestStudiosFromDetails(t *testing.T) {
	data := map[string]any{"production_companies": []any{
		map[string]any{"id": float64(4), "name": "Paramount"},
		map[string]any{"id": float64(999), "name": "  StudioCanal "},
		map[string]any{"id": float64(4), "name": "Paramount"},
		map[string]any{"id": float64(5), "name": ""},
		map[string]any{"id": float64(6)},
		"not-a-map",
		map[string]any{"id": float64(7), "name": "Walt Disney Pictures"},
	}}
	got := StudiosFromDetails(data)
	want := []string{"Paramount", "StudioCanal", "Walt Disney Pictures"}
	if len(got) != len(want) {
		t.Fatalf("studios = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("studios = %v, want %v", got, want)
		}
	}
}

func TestStudiosFromDetailsEmpty(t *testing.T) {
	if got := StudiosFromDetails(nil); got != nil {
		t.Errorf("nil data = %v, want nil", got)
	}
	if got := StudiosFromDetails(map[string]any{}); len(got) != 0 {
		t.Errorf("无 production_companies = %v, want 空", got)
	}
	if got := StudiosFromDetails(map[string]any{
		"production_companies": []any{},
	}); len(got) != 0 {
		t.Errorf("空 companies = %v, want 空（无公司不写空串由落库侧守）", got)
	}
}
