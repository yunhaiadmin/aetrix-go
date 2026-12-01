package scan

// status_honesty_test.go —— L-049 回归：扫描终态必须诚实。
//
// 事故（2026-12-01 生产）：run 1607（库 2）两个来源枚举中途被
// 批次写入失败中止（enumerated 15600/52000 处断掉），整轮终态
// 却落 success、error 列为空——缺陷被状态藏住；同晚 run 1608
// 的 partial 则来自清理守卫跳过，与来源健康无关，口径不一致。
//
// 根因：旧 finishScan 的 partial 只由 RemovalSkipped 推导，
// FailedRoots（来源失败记录）只在已 skipped 时作豁免项出现，
// 从不主动触发 partial；且 partial 时 error 列恒传 nil。
// Python finish_scan 口径：来源失败→清理跳过→partial，error
// 列写 failed_roots 摘要（见 cedar scanner.py finish_scan）。
//
// 本组用例锁 deriveScanOutcome 的推导与摘要：
//   - 来源中止（flush/walk/尾批任一失败）→ partial＋摘要可见；
//   - 清理段失败（非 ctx 取消）→ partial＋摘要可见；
//   - 清理守卫拦截 → partial＋守卫原因（1608 形态，保持旧行为）；
//   - 定向/降频的预期跳过且无真实失败 → success（保持旧行为）；
//   - 定向轮里来源真失败 → partial（豁免不成立，与 Python 一致）；
//   - 干净轮 → success、摘要为空。

import (
	"errors"
	"strings"
	"testing"
)

func outcomeStats(mut func(*ScanStats)) *ScanStats {
	st := NewScanStats()
	if mut != nil {
		mut(st)
	}
	return st
}

func TestDeriveScanOutcomeCleanSuccess(t *testing.T) {
	status, summary := deriveScanOutcome(outcomeStats(nil), &Snapshot{})
	if status != "success" || summary != "" {
		t.Fatalf("干净轮应 success＋空摘要，得 status=%q summary=%q", status, summary)
	}
}

func TestDeriveScanOutcomeSourceAbortedPartial(t *testing.T) {
	// run 1607 形态：来源批次写入失败中止枚举，清理未被跳过。
	st := outcomeStats(func(s *ScanStats) {
		s.AddFailedRoot("mount://1/nastool/剧集/国产剧: ERROR: duplicate key value violates unique constraint \"ix_emby_items_guid\" (SQLSTATE 23505)")
	})
	status, summary := deriveScanOutcome(st, &Snapshot{})
	if status != "partial" {
		t.Fatalf("来源中止必须落 partial，得 %q", status)
	}
	if !strings.Contains(summary, "ix_emby_items_guid") {
		t.Fatalf("partial 摘要必须带来源错误，得 %q", summary)
	}
}

func TestDeriveScanOutcomeCleanupErrorPartial(t *testing.T) {
	st := outcomeStats(func(s *ScanStats) {
		s.NoteCleanupError(errors.New("cleanup: delete failed"))
	})
	status, summary := deriveScanOutcome(st, &Snapshot{})
	if status != "partial" {
		t.Fatalf("清理失败必须落 partial，得 %q", status)
	}
	if !strings.Contains(summary, "清理失败") || !strings.Contains(summary, "cleanup: delete failed") {
		t.Fatalf("partial 摘要必须带清理错误，得 %q", summary)
	}
}

func TestDeriveScanOutcomeRemovalGuardPartial(t *testing.T) {
	// run 1608 形态（旧行为保持）：清理被守卫拦截 → partial＋守卫原因。
	st := outcomeStats(func(s *ScanStats) {
		s.RemovalSkipped = true
		s.RemovalGuard = "删除预算超限：本轮拟删 1200 条超过上限"
	})
	status, summary := deriveScanOutcome(st, &Snapshot{})
	if status != "partial" {
		t.Fatalf("守卫拦截应落 partial，得 %q", status)
	}
	if !strings.Contains(summary, "删除预算超限") {
		t.Fatalf("partial 摘要应优先展示守卫原因，得 %q", summary)
	}
}

func TestDeriveScanOutcomeExpectedSkipSuccess(t *testing.T) {
	// 定向轮：清理跳过是预期行为、无真实失败 → success（旧行为保持）。
	st := outcomeStats(func(s *ScanStats) {
		s.RemovalSkipped = true
	})
	if status, summary := deriveScanOutcome(st, &Snapshot{Targeted: true}); status != "success" || summary != "" {
		t.Fatalf("定向预期跳过应 success，得 status=%q summary=%q", status, summary)
	}
	// 降频轮同口径。
	st2 := outcomeStats(func(s *ScanStats) {
		s.RemovalSkipped = true
		s.WalkDeferred = true
	})
	if status, _ := deriveScanOutcome(st2, &Snapshot{}); status != "success" {
		t.Fatalf("降频预期跳过应 success，得 %q", status)
	}
}

func TestDeriveScanOutcomeTargetedSourceFailureStillPartial(t *testing.T) {
	// 定向轮里来源真失败：豁免不成立（Python _is_expected_skip
	// 要求 failed_roots 为空），仍落 partial。
	st := outcomeStats(func(s *ScanStats) {
		s.RemovalSkipped = true
		s.AddFailedRoot("mount://2/video: rcd 列举超时")
	})
	status, summary := deriveScanOutcome(st, &Snapshot{Targeted: true})
	if status != "partial" {
		t.Fatalf("定向轮来源失败应落 partial，得 %q", status)
	}
	if !strings.Contains(summary, "rcd 列举超时") {
		t.Fatalf("摘要应带来源错误，得 %q", summary)
	}
}

func TestDeriveScanOutcomeSummaryTruncated500(t *testing.T) {
	st := outcomeStats(func(s *ScanStats) {
		for i := 0; i < 10; i++ {
			s.AddFailedRoot("mount://1: " + strings.Repeat("错", 200))
		}
	})
	_, summary := deriveScanOutcome(st, &Snapshot{})
	if n := len([]rune(summary)); n > 500 {
		t.Fatalf("摘要须按 Python 口径截 500 字符，得 %d", n)
	}
}

func TestDeriveScanOutcomeFallbackSummary(t *testing.T) {
	// RemovalSkipped 但既无 failed_roots、无守卫、无清理错误
	// （如「无来源」形态）→ Python 兜底文案逐字。
	st := outcomeStats(func(s *ScanStats) {
		s.RemovalSkipped = true
	})
	_, summary := deriveScanOutcome(st, &Snapshot{})
	if summary != "媒体库没有可用来源，本轮已跳过清理" {
		t.Fatalf("兜底摘要应为 Python 逐字文案，得 %q", summary)
	}
}
