package readapi

// DatePlayed 头部快路径 miss reason 打点单测：每个原本静默 ok=false
// 的出口都应带一个非空 reason 常量（仅诊断，不改判定与返回结果），
// 且 miss 日志/统计记录在极简 Server（无 log、无 statsRedis）下不 panic。

import (
	"context"
	"testing"
)

func TestDatePlayedFastPageDiagReasons(t *testing.T) {
	ctx := context.Background()
	s := &Server{}

	if _, _, miss := s.datePlayedFastPageDiag(ctx, nil, "", nil, 0, 10, true, false); miss.reason != phMissBadArgs {
		t.Errorf("nil user reason = %q, want %q", miss.reason, phMissBadArgs)
	}
	u := &User{ID: 1}
	if _, _, miss := s.datePlayedFastPageDiag(ctx, u, "", nil, -1, 10, true, false); miss.reason != phMissBadArgs {
		t.Errorf("negative start reason = %q, want %q", miss.reason, phMissBadArgs)
	}
	if _, _, miss := s.datePlayedFastPageDiag(ctx, u, "", nil, 0, 0, true, false); miss.reason != phMissBadArgs {
		t.Errorf("zero limit reason = %q, want %q", miss.reason, phMissBadArgs)
	}
	if _, _, miss := s.datePlayedFastPageDiag(ctx, u, "i.id = $1", nil, 0, 10, true, false); miss.reason != phMissWhereArgsShort {
		t.Errorf("where args short reason = %q, want %q", miss.reason, phMissWhereArgsShort)
	}
}

func TestUnplayedDatePlayedPageDiagReasons(t *testing.T) {
	ctx := context.Background()
	s := &Server{}
	if _, _, reason := s.unplayedDatePlayedPageDiag(ctx, "", nil, 1, -1, 5); reason != phMissUnplayedBadArgs {
		t.Errorf("bad args reason = %q, want %q", reason, phMissUnplayedBadArgs)
	}
	if _, _, reason := s.unplayedDatePlayedPageDiag(ctx, "", nil, 1, 0, unplayedHeadGroupBudget); reason != phMissUnplayedGroupBudgetPrecheck {
		t.Errorf("group budget precheck reason = %q, want %q", reason, phMissUnplayedGroupBudgetPrecheck)
	}
}

func TestDatePlayedHeadTotalDiagReasons(t *testing.T) {
	ctx := context.Background()
	s := &Server{}
	if _, reason := s.datePlayedHeadTotalDiag(ctx, false, false); reason != phMissTotalNoTypes {
		t.Errorf("no types reason = %q, want %q", reason, phMissTotalNoTypes)
	}
	if _, reason := s.datePlayedHeadTotalDiag(ctx, true, true); reason != phMissTotalSoftDeleteOff {
		t.Errorf("softDelete off reason = %q, want %q", reason, phMissTotalSoftDeleteOff)
	}
}

func TestProjectionGateDiagReasonsNoWhitelist(t *testing.T) {
	ctx := context.Background()
	s := &Server{}
	if _, reason := s.projectionAllLibrariesGateDiag(ctx); reason != pepNoWhitelist {
		t.Errorf("episode gate reason = %q, want %q", reason, pepNoWhitelist)
	}
	if _, reason := s.movieProjectionWinnerCountDiag(ctx); reason != pmvNoWhitelist {
		t.Errorf("movie gate reason = %q, want %q", reason, pmvNoWhitelist)
	}
}

func TestDatePlayedSortNameProjPageDiagReasons(t *testing.T) {
	ctx := context.Background()
	s := &Server{}
	if _, _, _, miss := s.datePlayedSortNameProjPageDiag(ctx, 1, idSet{2: true}, 0, 10, true, true, true); miss.reason != pmkAllowedScoped {
		t.Errorf("allowed scoped reason = %q, want %q", miss.reason, pmkAllowedScoped)
	}
	if _, _, _, miss := s.datePlayedSortNameProjPageDiag(ctx, 0, nil, 0, 10, true, true, true); miss.reason != pmkBadArgs {
		t.Errorf("bad args reason = %q, want %q", miss.reason, pmkBadArgs)
	}
	if _, _, _, miss := s.datePlayedSortNameProjPageDiag(ctx, 1, nil, 0, 10, true, true, true); miss.reason != pmkNoProjectionLibs {
		t.Errorf("no projection libs reason = %q, want %q", miss.reason, pmkNoProjectionLibs)
	}
	// 原公开签名包装保持 ok=false。
	if _, _, _, ok := s.datePlayedSortNameProjPage(ctx, 1, idSet{2: true}, 0, 10, true, true, true); ok {
		t.Fatal("datePlayedSortNameProjPage must return ok=false when allowed != nil")
	}
}

func TestHeadWantTotalMissReason(t *testing.T) {
	if got := headWantTotalMissReason(false, idSet{2: true}, 0, false, 1); got != "" {
		t.Errorf("wantTotal=false must have no gate reason, got %q", got)
	}
	if got := headWantTotalMissReason(true, idSet{2: true}, 3, true, 0); got != phGateScopedWantTotal {
		t.Errorf("scoped reason = %q, want %q", got, phGateScopedWantTotal)
	}
	if got := headWantTotalMissReason(true, nil, 0, true, 0); got != phGateNoProjectionLibs {
		t.Errorf("no proj libs reason = %q, want %q", got, phGateNoProjectionLibs)
	}
	if got := headWantTotalMissReason(true, nil, 3, false, 0); got != phGateWantTotalNoExplicitTypes {
		t.Errorf("no explicit types reason = %q, want %q", got, phGateWantTotalNoExplicitTypes)
	}
	if got := headWantTotalMissReason(true, nil, 3, true, 1); got != phGateWantTotalWithFilters {
		t.Errorf("with filters reason = %q, want %q", got, phGateWantTotalWithFilters)
	}
}

func TestPlayedHeadMissReasonsUnique(t *testing.T) {
	reasons := []playedHeadMissReason{
		phMissBadArgs, phMissWhereArgsShort, phMissPlayedQueryErr, phMissPlayedRowsOverBudget,
		phMissGroupBudgetPrecheck, phMissSeriesKeyMapErr, phMissPlayedSiblingsErr,
		phMissDedupPrimaryIDsErr, phMissPlayedMoreProbeErr, phMissPlayedNoMore,
		phMissUnplayedBadArgs, phMissUnplayedGroupBudgetPrecheck, phMissUnplayedBatchQueryErr,
		phMissUnplayedScanBudget, phMissUnplayedSeriesKeyMapErr, phMissUnplayedGroupBudget,
		phMissUnplayedSiblingsErr, phMissUnplayedSelfNotInGroup, phMissUnplayedGroupWinnerErr,
		phMissTotalNoTypes, phMissTotalSoftDeleteOff,
		phGateTypesUnsupported, phGateFiltersUnsupported, phGateScopedWantTotal,
		phGateNoProjectionLibs, phGateWantTotalNoExplicitTypes, phGateWantTotalWithFilters,
		phGateMultiKeyScoped, phGateMultiKeyNoProjectionLibs, phGateMultiKeyTypesUnsupported,
		phGateMultiKeyNoExplicitTypes, phGateMultiKeyFiltersUnsupported, phGateMultiKeyOrderUnsupported,
		pepNoWhitelist, pepStateQueryErr, pepStateScanErr, pepStateRowsErr, pepStateEmpty,
		pepCountsQueryErr, pepCountsScanErr, pepMergeLibsQueryErr, pepMergeLibsScanErr,
		pepMergeLibsRowsErr, pepWhitelistMissing, pepShelfGateMismatch, pepMergeSameUnknown,
		pepMergeSameMismatch, pepStale, pepCountMismatch, pepExtraLib, pepOutsideProbeErr, pepOutsideRows,
		pmvNoWhitelist, pmvStateQueryErr, pmvStateScanErr, pmvStateEmpty, pmvStateRowsErr,
		pmvWhitelistMissing, pmvShelfGateMismatch, pmvStale, pmvCountsQueryErr, pmvCountsScanErr,
		pmvCountMismatch, pmvExtraLib, pmvMergeLibsQueryErr, pmvMergeLibsScanErr,
		pmvMergeSameMismatch, pmvMergeLibsRowsErr, pmvOutsideProbeErr, pmvOutsideRows, pmvCountQueryErr,
		pmkAllowedScoped, pmkBadArgs, pmkNoProjectionLibs, pmkEpLibsQueryErr, pmkEpLibsScanErr,
		pmkEpLibsRowsErr, pmkEpLibsEmpty, pmkPlayedQueryErr, pmkPlayedScanErr,
		pmkPlayedRowsOverBudget, pmkUnplayedFetchLimit, pmkUnplayedCandQueryErr,
		pmkUnplayedOrderQueryErr, pmkUnplayedOrderScanErr,
	}
	seen := map[playedHeadMissReason]bool{}
	for _, r := range reasons {
		if r == "" {
			t.Fatal("reason constant must not be empty")
		}
		if seen[r] {
			t.Errorf("duplicate reason constant %q", r)
		}
		seen[r] = true
	}
}

func TestNotePlayedHeadMissNilLogSafe(t *testing.T) {
	// 极简 Server（s.log == nil、s.statsRedis == nil）不得 panic。
	s := &Server{}
	ctx := context.Background()
	s.notePlayedHeadMiss(ctx, "single_key", newPlayedHeadMiss(phMissBadArgs, 3), 0, 10, true, true, false)
	s.notePlayedHeadMiss(ctx, "single_key", newPlayedHeadMiss("", 0), 0, 10, true, true, false)
	s.notePlayedHeadGateMiss(ctx, phGateScopedWantTotal, 0, 10, true)
	s.notePlayedHeadGateMiss(ctx, "", 0, 10, true)
}
