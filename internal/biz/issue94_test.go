package biz

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestFSWatchStatusObj 组装口径：发布快照 → 端点响应形状与
// Python watcher_status 一致（数字保精度、对象按键序、null 透传）。
func TestFSWatchStatusObj(t *testing.T) {
	raw := `{"available":true,"running":true,"sync_running":false,` +
		`"debounce_sec":1.0,"min_interval_sec":60.0,"reconcile_interval_sec":900,` +
		`"last_reconcile_at":1700000000.5,"last_reconcile_changed":true,` +
		`"watched_libraries":[2,5],"degraded":{"7":"路径不可读"},` +
		`"pending_retries":[9],"stats":{"events":12,"triggers":3}}`
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var snap map[string]any
	if err := dec.Decode(&snap); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(fsWatchStatusObj(snap))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"available":true,"running":true,"sync_running":false,"debounce_sec":1.0,"min_interval_sec":60.0,"reconcile_interval_sec":900,"last_reconcile_at":1700000000.5,"last_reconcile_changed":true,"watched_libraries":[2,5],"degraded":{"7":"路径不可读"},"pending_retries":[9],"stats":{"events":12,"triggers":3}}`
	if string(out) != want {
		t.Fatalf("got  %s\nwant %s", out, want)
	}
	// last_reconcile 未跑过时是 null（Python .get 初值 None）。
	snap["last_reconcile_at"] = nil
	snap["last_reconcile_changed"] = nil
	out, _ = json.Marshal(fsWatchStatusObj(snap))
	if !strings.Contains(string(out), `"last_reconcile_at":null`) {
		t.Fatalf("null passthrough broken: %s", out)
	}
}

// TestBuildProviderDriveFailures 对齐 mount_drive 的失败形：
// 缺盘 ID 回 Python 构造期原文；有盘 ID 回 Go 未移植的明确失败形。
func TestBuildProviderDriveFailures(t *testing.T) {
	s := &Server{}
	ctx := context.Background()
	strPtr := func(v string) *string { return &v }

	noID := &mountRowCensus{MountType: "drive", Path: strPtr("")}
	_, err := s.buildProvider(ctx, nil, noID, nil)
	if err == nil || !strings.Contains(err.Error(), "Google 云盘挂载缺少盘 ID：路径应为 drive:<共享盘 ID>，个人盘为 drive:myDrive:<rclone remote 名>") {
		t.Fatalf("missing id err = %v", err)
	}
	// 路径带 ID：构造通过，test 回未移植失败形。
	withID := &mountRowCensus{MountType: "drive", Path: strPtr("drive:0ABC")}
	p, err := s.buildProvider(ctx, nil, withID, nil)
	if err != nil || p == nil {
		t.Fatalf("with id: provider=%v err=%v", p, err)
	}
	if _, terr := p.test(ctx); terr == nil || !strings.Contains(terr.Error(), "暂无等价提供者") {
		t.Fatalf("with id test err = %v", terr)
	}
	// config 里的 drive_id 也算数（Python 口径：config 优先）。
	cfgJSON := `{"drive_id":"0XYZ"}`
	withCfg := &mountRowCensus{MountType: "drive", Path: strPtr(""), Config: &cfgJSON}
	p, err = s.buildProvider(ctx, nil, withCfg, nil)
	if err != nil || p == nil {
		t.Fatalf("with cfg id: provider=%v err=%v", p, err)
	}
}
