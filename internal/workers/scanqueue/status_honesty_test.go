package scanqueue

// status_honesty_test.go —— L-049 回归（scanqueue 侧）：任务历史
// 终态必须与 runs 表同口径。旧实现只按 err 二值判 success/failed，
// Scanner 内部落 partial 的轮次在 history 里照样记 success。
// 修后：err→failed；无 err 且 Scanner 终态 partial→partial＋摘要；
// 其余 success。partial 仍走 succeeded 计数与钩子分支（与 Python
// scan_queue result∈(success, partial) 口径一致，见 runTask）。

import (
	"errors"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/scan"
)

func TestTaskOutcomeFailedOnError(t *testing.T) {
	status, errText := taskOutcome(nil, errors.New("boom"))
	if status != "failed" || errText != "boom" {
		t.Fatalf("err 非空应 failed＋原文，得 status=%q err=%q", status, errText)
	}
}

func TestTaskOutcomePartialFromScanner(t *testing.T) {
	st := scan.NewScanStats()
	st.SetFinalOutcome("partial", "mount://1: 批次写入失败")
	status, errText := taskOutcome(st, nil)
	if status != "partial" {
		t.Fatalf("Scanner 终态 partial 应透传，得 %q", status)
	}
	if errText != "mount://1: 批次写入失败" {
		t.Fatalf("partial 摘要应透传，得 %q", errText)
	}
}

func TestTaskOutcomeSuccess(t *testing.T) {
	st := scan.NewScanStats()
	st.SetFinalOutcome("success", "")
	if status, errText := taskOutcome(st, nil); status != "success" || errText != "" {
		t.Fatalf("干净轮应 success，得 status=%q err=%q", status, errText)
	}
	if status, _ := taskOutcome(nil, nil); status != "success" {
		t.Fatalf("stats 为空（虚拟库等）应 success，得 %q", status)
	}
}
