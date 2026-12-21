package biz

import (
	"strings"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

func TestPlaybackLinesCopy(t *testing.T) {
	label, summary, scope := playbackLinesCopy(true, true, false)
	if label != "302 直链" || !strings.Contains(summary, "Drive 文件 302") ||
		!strings.Contains(summary, "挂载源优先 302") || !strings.Contains(scope, "302 直链") {
		t.Fatalf("both direct copy wrong: %q / %q / %q", label, summary, scope)
	}
	label, summary, _ = playbackLinesCopy(false, false, false)
	if label != "服务器中继" || !strings.Contains(summary, "均已关闭") {
		t.Fatalf("relay copy wrong: %q / %q", label, summary)
	}
	label, summary, _ = playbackLinesCopy(true, false, true)
	if label != "302 直链" || !strings.Contains(summary, "服务器中继（自有盘/BYOS）已开启") {
		t.Fatalf("drive+relay copy wrong: %q / %q", label, summary)
	}
}

func TestCollectPlaybackPolicyValues(t *testing.T) {
	rootVal, jerr := ParsePyJSON([]byte(`{"policy":{` +
		`"mount_direct_play_enabled":false,` +
		`"drive_direct_play_enabled":null,` +
		`"drive_relay_enabled":true,` +
		`"unknown_key":"x"}}`))
	if jerr != nil {
		t.Fatalf("parse: %v", jerr)
	}
	root, ok := rootVal.(*PyObj)
	if !ok {
		t.Fatalf("root type %T", rootVal)
	}
	pv, _ := root.Get("policy")
	policy, ok := pv.(*PyObj)
	if !ok {
		t.Fatalf("policy type %T", pv)
	}
	values := collectPlaybackPolicyValues(policy)
	// 固定键表顺序：drive_direct（null 跳过）→ drive_relay → mount_direct。
	if len(values) != 2 || values[0].Key != "drive_relay_enabled" ||
		values[1].Key != "mount_direct_play_enabled" {
		t.Fatalf("collect values wrong: %+v", values)
	}
	specs := bizcfg.Schemas["playback"]
	if specs == nil {
		t.Fatal("bizcfg schema playback missing")
	}
	for _, kv := range values {
		spec, ok := specs[kv.Key]
		if !ok {
			t.Fatalf("schema missing key %s", kv.Key)
		}
		norm, err := bizcfg.Normalize(kv.Key, spec, kv.Value, "word")
		if err != nil || norm == nil {
			t.Fatalf("normalize %s: %v %v", kv.Key, norm, err)
		}
		if kv.Key == "drive_relay_enabled" && *norm != "true" {
			t.Fatalf("drive_relay_enabled normalized to %q", *norm)
		}
		if kv.Key == "mount_direct_play_enabled" && *norm != "false" {
			t.Fatalf("mount_direct_play_enabled normalized to %q", *norm)
		}
	}
}
