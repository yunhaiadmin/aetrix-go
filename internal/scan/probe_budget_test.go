package scan

// probe_budget_test.go —— 扫描内联探测预算回归（施工单 A）：
// probeOne 的总预算与 probe 工人 processItem 同口径
// （ItemTimeoutSec），不再是 NewBudget(0) 无截止；ProbeCfg 未
// 注入（ItemTimeoutSec<=0）时保持无截止的旧行为。

import (
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/workers/probe"
)

func TestScanProbeBudgetUsesItemTimeout(t *testing.T) {
	c := &ScanContext{ProbeCfg: probe.Config{ItemTimeoutSec: 60}}
	rem := c.probeBudget().Remaining()
	if rem <= 59*time.Second || rem > 60*time.Second {
		t.Fatalf("Remaining = %v, want (59s, 60s]", rem)
	}

	c = &ScanContext{ProbeCfg: probe.Config{ItemTimeoutSec: 1.5}}
	rem = c.probeBudget().Remaining()
	if rem <= time.Second || rem > 1500*time.Millisecond {
		t.Fatalf("Remaining = %v, want (1s, 1.5s]", rem)
	}

	// 未注入配置：无截止（Remaining=-1），与旧 NewBudget(0) 一致。
	c = &ScanContext{}
	if rem := c.probeBudget().Remaining(); rem != -1 {
		t.Fatalf("Remaining = %v, want -1 (no deadline)", rem)
	}
}
