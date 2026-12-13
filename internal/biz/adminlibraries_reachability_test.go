package biz

import "testing"

// 动态库（kind=dynamic）按规则从其它媒体库聚合内容，本就没有
// 路径/挂载来源，不该报 no_sources 警告（2026-12-14 生产误报：
// 高分电影/热门剧集/本周热门剧集三条动态库被报「待确认」）。
func TestLibraryReachabilityDynamicNoSourcesOK(t *testing.T) {
	s := &Server{}
	rc := &reachCtx{playback: "panel", label: "面板本机（EM 一体化）",
		mounts: map[int64]*mountRowLite{}, eaHealth: map[int64]map[string]any{}}
	lib := &libRowFull{ID: 15, Name: "高分电影", Kind: "dynamic", IsEnabled: true}
	out := s.libraryReachability(rc, lib)
	if out.Vals["level"] != "ok" {
		t.Fatalf("dynamic lib level = %v, want ok (code=%v message=%v)",
			out.Vals["level"], out.Vals["code"], out.Vals["message"])
	}
	if probs, _ := out.Vals["problems"].([]any); len(probs) != 0 {
		t.Fatalf("dynamic lib problems = %v, want none", probs)
	}
}

// 普通库无来源仍要警告，别把真警告一起关了。
func TestLibraryReachabilityLocalNoSourcesWarns(t *testing.T) {
	s := &Server{}
	rc := &reachCtx{playback: "panel", label: "面板本机（EM 一体化）",
		mounts: map[int64]*mountRowLite{}, eaHealth: map[int64]map[string]any{}}
	lib := &libRowFull{ID: 99, Name: "空库", Kind: "local", IsEnabled: true}
	out := s.libraryReachability(rc, lib)
	if out.Vals["level"] != "warn" || out.Vals["code"] != "no_sources" {
		t.Fatalf("local empty lib = level %v code %v, want warn/no_sources",
			out.Vals["level"], out.Vals["code"])
	}
}
