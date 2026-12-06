package scan

// deferred_cleanup_test.go —— 全量降频轮被误判 partial＋
// 「来源整体不可用」假警报回归（2026-12-07 定案）：
//
//   - 全量扫描有降频口径：FullWalkDue 未到期（上次全量 walk
//     在 FullWalkReconcileAfter 内）时 walkDeferred=true，
//     enumerate 对挂载来源直接跳过（本轮 walk_list_calls=0），
//     这是设计内的预期跳过，不是来源故障。
//   - 缺陷：scanBody 的清理段旧门控只有 !snap.Targeted，降频
//     轮照样进 RemoveMissingItems；此时 SeenGUIDs 为空，
//     removal 的零文件守卫必然触发（RemovalSkipped=true、
//     RemovalGuard=「本轮一个文件都没看到…来源整体不可用」），
//     而 deriveScanOutcome 的降频豁免要求 RemovalGuard==""——
//     豁免条件与守卫必触发互斥，降频轮永判 partial 并把守卫
//     文案写进 run.error 与库行。生产实证 run 2265：stats 含
//     walk_deferred=true、walk_list_calls=0、walk_ms=0 却落
//     partial＋该文案；同轮两个挂载源经 rcd 实测全正常。
//   - 修法：清理门控收敛到 scanCleanupDue（定向轮与降频轮
//     都不进清理——没 walk 就没资格谈清理），降频轮不再产生
//     RemovalSkipped/RemovalGuard，既有豁免成立、终态落
//     success，stats 保留 walk_deferred=true 供审计。
//   - 本文件双向钉死：①降频轮清理门控关闭＋终态 success、
//     summary 不含守卫文案；②真实 walk 零文件轮（非降频）
//     清理门控照常打开、守卫照常拦截、终态仍 partial 且文案
//     逐字不变（用户 2026-12-07 亲定的保护口径不削弱）。

import (
	"strings"
	"testing"
)

// zeroFileGuardText 是 removalBudget 的零文件守卫文案
// （removal.go 逐字），②号用例用它钉死文案不漂移。
const zeroFileGuardText = "本轮一个文件都没看到，但库里有文件类条目——判定来源整体不可用，本轮禁止清理"

// 清理门控全分支：只有「非定向 × 非降频」才进清理。
func TestScanCleanupDue(t *testing.T) {
	cases := []struct {
		name         string
		snap         *Snapshot
		walkDeferred bool
		want         bool
	}{
		{"全量到期轮", &Snapshot{}, false, true},
		{"全量降频轮", &Snapshot{}, true, false},
		{"定向轮", &Snapshot{Targeted: true}, false, false},
		{"定向且降频", &Snapshot{Targeted: true}, true, false},
	}
	for _, tc := range cases {
		if got := scanCleanupDue(tc.snap, tc.walkDeferred); got != tc.want {
			t.Fatalf("%s: scanCleanupDue=%v want %v", tc.name, got, tc.want)
		}
	}
}

// ① 降频轮：门控关闭 → 清理从未运行 → stats 只有
// walk_deferred 留痕、无守卫字段 → 终态 success、summary
// 为空且不含守卫文案（run 2265 修复后形态）。
func TestDeferredRoundSkipsCleanupAndSucceeds(t *testing.T) {
	snap := &Snapshot{}
	if scanCleanupDue(snap, true) {
		t.Fatal("降频轮不许进清理段")
	}
	st := NewScanStats()
	st.WalkDeferred = true // scanBody 的降频留痕，审计字段保留
	// 门控关闭后 RemoveMissingItems 不运行：以下两字段必须
	// 保持零值，这正是与修复前 stats 的分界。
	if st.RemovalSkipped || st.RemovalGuard != "" {
		t.Fatalf("降频轮 stats 不应带守卫留痕, skipped=%v guard=%q", st.RemovalSkipped, st.RemovalGuard)
	}
	status, summary := deriveScanOutcome(st, snap)
	if status != "success" {
		t.Fatalf("降频轮终态应 success, got %q", status)
	}
	if summary != "" || strings.Contains(summary, "来源整体不可用") {
		t.Fatalf("降频轮 summary 应为空且不含守卫文案, got %q", summary)
	}
	if !st.WalkDeferred {
		t.Fatal("walk_deferred 审计留痕不应被清掉")
	}
}

// ② 真实 walk 零文件轮：门控打开 → 清理运行 → 零文件守卫
// 拦截（RemovalSkipped＋守卫文案）→ 终态仍 partial、summary
// 逐字带守卫文案。保护口径与修复前完全一致。
func TestRealZeroFileWalkStillGuardedPartial(t *testing.T) {
	snap := &Snapshot{}
	if !scanCleanupDue(snap, false) {
		t.Fatal("真实全量轮必须进清理段")
	}
	st := NewScanStats()
	st.RemovalSkipped = true
	st.RemovalGuard = zeroFileGuardText
	status, summary := deriveScanOutcome(st, snap)
	if status != "partial" {
		t.Fatalf("真实零文件轮终态应 partial, got %q", status)
	}
	if !strings.Contains(summary, zeroFileGuardText) {
		t.Fatalf("partial summary 应逐字带零文件守卫文案, got %q", summary)
	}
}
