package tmdb

import "testing"

// StudiosLogosFromDetails / NetworksLogosFromDetails
// （2026-12-09 播出平台 PR-3）：详情主载荷的 logo_path 是厂牌
// logo 唯一来源，解析口径在此钉住：
//   - 与 StudiosFromDetails / NetworksFromDetails 同序、同去重，
//     位置与名单一一对应；
//   - 无 logo（字段缺失/null/空串）的公司以空串占位，不丢位；
//   - 条目形态异常（非对象、无 name）跳过而不是整批失败。
func TestStudiosLogosFromDetails(t *testing.T) {
	data := map[string]any{"production_companies": []any{
		map[string]any{"id": float64(1), "name": "HBO", "logo_path": "/hbo.png"},
		map[string]any{"id": float64(2), "name": "  Netflix ", "logo_path": "/nflx.png"},
		map[string]any{"id": float64(1), "name": "HBO", "logo_path": "/hbo2.png"},
		map[string]any{"id": float64(3), "name": "NoLogo"},
		map[string]any{"id": float64(4), "name": "NullLogo", "logo_path": nil},
		map[string]any{"id": float64(5), "name": ""},
		map[string]any{"id": float64(6)},
		"not-a-map",
		map[string]any{"id": float64(7), "name": "Disney+", "logo_path": "  /disney.png  "},
	}}
	got := StudiosLogosFromDetails(data)
	// 与 StudiosFromDetails 同批去重后名单：HBO、Netflix、NoLogo、
	// NullLogo、Disney+（无名/空名行跳过，HBO 重复行只留首条）。
	want := []string{"/hbo.png", "/nflx.png", "", "", "/disney.png"}
	if len(got) != len(want) {
		t.Fatalf("logos = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("logos = %v, want %v", got, want)
		}
	}
}

func TestStudiosLogosFromDetailsEmpty(t *testing.T) {
	if got := StudiosLogosFromDetails(nil); got != nil {
		t.Errorf("nil data = %v, want nil", got)
	}
	if got := StudiosLogosFromDetails(map[string]any{}); len(got) != 0 {
		t.Errorf("无 production_companies = %v, want 空", got)
	}
	if got := StudiosLogosFromDetails(map[string]any{
		"production_companies": []any{},
	}); len(got) != 0 {
		t.Errorf("空 companies = %v, want 空", got)
	}
}

func TestNetworksLogosFromDetails(t *testing.T) {
	data := map[string]any{"networks": []any{
		map[string]any{"id": float64(49), "name": "HBO", "logo_path": "/hbo.png"},
		map[string]any{"id": float64(213), "name": "Netflix", "logo_path": ""},
		map[string]any{"id": float64(49), "name": "HBO", "logo_path": "/hbo2.png"},
		map[string]any{"id": float64(2739), "name": "Disney+", "logo_path": "/disney.png"},
	}}
	got := NetworksLogosFromDetails(data)
	want := []string{"/hbo.png", "", "/disney.png"}
	if len(got) != len(want) {
		t.Fatalf("logos = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("logos = %v, want %v", got, want)
		}
	}
}

func TestNetworksLogosFromDetailsEmpty(t *testing.T) {
	if got := NetworksLogosFromDetails(nil); got != nil {
		t.Errorf("nil data = %v, want nil", got)
	}
	if got := NetworksLogosFromDetails(map[string]any{}); len(got) != 0 {
		t.Errorf("无 networks = %v, want 空（电影详情天生无该字段）", got)
	}
	if got := NetworksLogosFromDetails(map[string]any{
		"networks": []any{},
	}); len(got) != 0 {
		t.Errorf("空 networks = %v, want 空", got)
	}
}
