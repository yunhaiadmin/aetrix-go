package proto

import (
	"testing"
)

// 本文件钉住 play_preflight.py 纯判定层的 Go 移植：变体已知/可用
// 两道门、容器/编码/HDR/音轨四项检查的三态口径、verdict 汇总与
// 直链选择（绝不回落中继）。

func TestPreflightUnknownVariant(t *testing.T) {
	r := preflightVariant("bogus", []string{"drive_direct"}, preflightDeclared{})
	if r.Verdict != "blocked" || r.ErrorStatus == nil || *r.ErrorStatus != 404 {
		t.Fatalf("未知变体: %+v, want blocked/404", r)
	}
	if len(r.Checks) != 1 || r.Checks[0].Name != "variant_known" || r.Checks[0].Verdict != "fail" {
		t.Fatalf("checks = %+v", r.Checks)
	}
	d := preflightResultDict(r)
	fl := d["failures"].([]any)
	if len(fl) != 1 || fl[0] != r.Checks[0].Detail {
		t.Fatalf("failures = %v, want [变体未知 detail]", fl)
	}
	if d["error_status"] != 404 || d["fallback_variant"] != nil {
		t.Fatalf("dict = %v", d)
	}
}

func TestPreflightUnavailableVariant(t *testing.T) {
	r := preflightVariant("drive_relay", []string{"local_file"}, preflightDeclared{})
	if r.Verdict != "blocked" || r.ErrorStatus == nil || *r.ErrorStatus != 409 {
		t.Fatalf("已知但不可用: %+v, want blocked/409", r)
	}
	if len(r.Checks) != 2 || r.Checks[1].Name != "variant_available" || r.Checks[1].Verdict != "fail" {
		t.Fatalf("checks = %+v", r.Checks)
	}
}

func TestPreflightReadyAndContainerFail(t *testing.T) {
	declared := preflightDeclared{
		Container:  "mkv",
		VideoCodec: "hevc",
		AudioCodec: "aac",
		Streams: []preflightStream{
			{Type: "video", Codec: "hevc", VideoRange: "HDR10"},
			{Type: "audio", Codec: "aac", IsDefault: true},
		},
	}
	r := preflightVariant("drive_direct", []string{"drive_direct"}, declared)
	if r.Verdict != "ready" || r.ErrorStatus != nil {
		t.Fatalf("全申报: %+v, want ready", r)
	}
	for _, c := range r.Checks {
		if c.Verdict != "pass" {
			t.Fatalf("ready 时不应有非 pass 检查: %+v", c)
		}
	}
	// iso 容器：Http 变体不可流式 → fail → blocked/409。
	declared.Container = "iso"
	r = preflightVariant("drive_direct", []string{"drive_direct"}, declared)
	if r.Verdict != "blocked" || r.ErrorStatus == nil || *r.ErrorStatus != 409 {
		t.Fatalf("iso: %+v, want blocked/409", r)
	}
	// 同容器在 local_file 下不适用流式检查 → 不 fail。
	r = preflightVariant("local_file", []string{"local_file"}, declared)
	for _, c := range r.Checks {
		if c.Name == "container_streamable" && c.Verdict == "fail" {
			t.Fatalf("local_file 不应被容器检查挡: %+v", r.Checks)
		}
	}
	// 容器别名归一：m4v → mp4 可流式；带点大写 ".MKV" 归一后 pass。
	declared.Container = "m4v"
	r = preflightVariant("drive_direct", []string{"drive_direct"}, declared)
	for _, c := range r.Checks {
		if c.Name == "container_streamable" && c.Verdict != "pass" {
			t.Fatalf("m4v 应归一为 mp4 pass: %+v", c)
		}
	}
	declared.Container = ".MKV"
	r = preflightVariant("drive_direct", []string{"drive_direct"}, declared)
	for _, c := range r.Checks {
		if c.Name == "container_streamable" && c.Verdict != "pass" {
			t.Fatalf(".MKV 应归一为 mkv pass: %+v", c)
		}
	}
}

func TestPreflightDegradedOnMissingDeclarations(t *testing.T) {
	// 什么都没申报：无 fail、有 unknown → degraded（仍可选）。
	r := preflightVariant("drive_relay", []string{"drive_relay"}, preflightDeclared{})
	if r.Verdict != "degraded" || r.ErrorStatus != nil {
		t.Fatalf("未申报: %+v, want degraded", r)
	}
	d := preflightResultDict(r)
	warnings := d["warnings"].([]any)
	// container_declared / video_codec_declared / hdr（无视频轨）/
	// audio_declared 四项 unknown。
	if len(warnings) != 4 {
		t.Fatalf("warnings = %v, want 4 项", warnings)
	}
	if len(d["failures"].([]any)) != 0 {
		t.Fatalf("failures = %v, want 空", d["failures"])
	}
	// 仅条目级音频编码、无音轨清单 → audio 仍 unknown（另一种文案分支）。
	r = preflightVariant("drive_relay", []string{"drive_relay"},
		preflightDeclared{AudioCodec: "aac"})
	found := false
	for _, c := range r.Checks {
		if c.Name == "audio_declared" && c.Verdict == "unknown" {
			found = true
		}
	}
	if !found {
		t.Fatalf("仅条目级音频编码时 audio_declared 应 unknown: %+v", r.Checks)
	}
}

func TestSelectBestDirect(t *testing.T) {
	mk := func(variant, verdict string) preflightResult {
		return preflightResult{Variant: variant, Verdict: verdict}
	}
	// 中继 ready 也不选；直链 degraded 可选，按清单顺序取首个。
	got := selectBestDirect([]preflightResult{
		mk("drive_relay", "ready"), mk("drive_direct", "degraded"),
	})
	if got == nil || got.Variant != "drive_direct" {
		t.Fatalf("select = %+v, want drive_direct", got)
	}
	if got := selectBestDirect([]preflightResult{mk("drive_relay", "ready")}); got != nil {
		t.Fatalf("只有中继时 select = %+v, want nil（绝不回落中继）", got)
	}
	got = selectBestDirect([]preflightResult{
		mk("drive_direct", "blocked"), mk("byos_drive_direct", "ready"),
	})
	if got == nil || got.Variant != "byos_drive_direct" {
		t.Fatalf("select = %+v, want byos_drive_direct", got)
	}
}

func TestPreflightAllOrder(t *testing.T) {
	results := preflightAll([]string{"local_file", "drive_relay"}, preflightDeclared{})
	if len(results) != 2 || results[0].Variant != "local_file" || results[1].Variant != "drive_relay" {
		t.Fatalf("preflightAll 应保持清单顺序: %+v", results)
	}
}
