package scanqueue

import (
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/scan"
)

func TestMergeSnapshotsWholeSuperset(t *testing.T) {
	dst := &scan.Snapshot{Targeted: true, LimitPrefixes: []string{"mount://1/a/"}}
	src := &scan.Snapshot{Targeted: false}
	mergeSnapshots(dst, src)
	if dst.Targeted {
		t.Fatal("整库请求应把定向快照升为整库")
	}
	if dst.LimitPrefixes != nil {
		t.Fatal("整库后前缀应清空")
	}
}

func TestMergeSnapshotsPrefixUnionAndForceFull(t *testing.T) {
	dst := &scan.Snapshot{Targeted: true, LimitPrefixes: []string{"mount://1/a/"}}
	src := &scan.Snapshot{Targeted: true, LimitPrefixes: []string{"mount://1/b/", "mount://1/a/"}, ForceFull: true}
	mergeSnapshots(dst, src)
	if !dst.ForceFull {
		t.Fatal("force_full 只升不降")
	}
	if len(dst.LimitPrefixes) != 2 {
		t.Fatalf("前缀应并集去重, got %v", dst.LimitPrefixes)
	}
}

func TestPrefixesCoveredBoundary(t *testing.T) {
	scope := &scan.Snapshot{Targeted: true, LimitPrefixes: []string{"mount://1/剧"}}
	if !prefixesCovered(scope, []string{"mount://1/剧"}) {
		t.Fatal("相同前缀应覆盖")
	}
	if !prefixesCovered(scope, []string{"mount://1/剧/Season 1"}) {
		t.Fatal("子前缀应覆盖")
	}
	if prefixesCovered(scope, []string{"mount://1/剧集"}) {
		t.Fatal("无 / 边界的同头不应覆盖")
	}
	whole := &scan.Snapshot{Targeted: false}
	if !prefixesCovered(whole, []string{"mount://1/anything"}) {
		t.Fatal("整库 scope 覆盖一切")
	}
}

func TestStallExceeded(t *testing.T) {
	now := time.Now()
	last := now.Add(-31 * time.Minute)
	if !stallExceeded("enumerating", last, now, 30*time.Minute) {
		t.Fatal("枚举阶段 31 分钟无进展应判僵死")
	}
	if !stallExceeded("processing", last, now, 30*time.Minute) {
		t.Fatal("处理阶段无进展应判僵死")
	}
	if stallExceeded("cleanup", last, now, 30*time.Minute) {
		t.Fatal("清理阶段不归看门狗管")
	}
	if stallExceeded("enumerating", now.Add(-time.Minute), now, 30*time.Minute) {
		t.Fatal("刚有进展不应判僵死")
	}
	if stallExceeded("enumerating", last, now, 0) {
		t.Fatal("timeout=0 看门狗关闭")
	}
}

func TestConfigStallTimeout(t *testing.T) {
	cc, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if got := ConfigFromEnv(cc).StallTimeout; got != 30*time.Minute {
		t.Fatalf("看门狗默认应为 30 分钟, got %v", got)
	}
	t.Setenv("EMBY_SCAN_STALL_TIMEOUT_SEC", "10")
	cc2, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if got := ConfigFromEnv(cc2).StallTimeout; got != time.Minute {
		t.Fatalf("看门狗下限钳 60 秒, got %v", got)
	}
	t.Setenv("EMBY_SCAN_STALL_TIMEOUT_SEC", "0")
	cc3, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if got := ConfigFromEnv(cc3).StallTimeout; got != 0 {
		t.Fatalf("看门狗 0=关, got %v", got)
	}
}

func TestConfigClamps(t *testing.T) {
	// 只验钳制逻辑走的是 GetInt 缺省（无 env 时默认 2/12/2s）。
	t.Setenv("EMBY_SCAN_MAX_PARALLEL", "99")
	t.Setenv("EMBY_SCAN_QUEUE_HISTORY", "51")
	t.Setenv("EMBY_SCAN_PROGRESS_FLUSH", "0.1")
	cc, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg := ConfigFromEnv(cc)
	if cfg.MaxParallel != 8 {
		t.Fatalf("MaxParallel 钳 8, got %d", cfg.MaxParallel)
	}
	if cfg.HistorySize != 50 {
		t.Fatalf("HistorySize 钳 50, got %d", cfg.HistorySize)
	}
	if cfg.ProgressFlush < 500_000_000 {
		t.Fatalf("ProgressFlush 下限 0.5s, got %v", cfg.ProgressFlush)
	}
	if !cfg.QueueEnabled || !cfg.MountSerial {
		t.Fatal("队列/挂载串行默认开")
	}
}
