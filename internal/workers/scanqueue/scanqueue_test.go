package scanqueue

import (
	"testing"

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
