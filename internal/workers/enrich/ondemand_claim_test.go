package enrich

// ondemand_claim_test.go：预刮削只保热门认领谓词回归
// （2027-01-01 按需补立项）。默认关时谓词与改前一致（无热门
// 条件）；开时认领只取优先级达标/近期入库/repair 置顶。

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestClaimPredicatesHotOnlyDefaultOff(t *testing.T) {
	e := &Env{Tuning: NewTuning(nil)}
	pred := e.buildClaimPredicates(context.Background(), QueueIdentify, time.Now(), false, false)
	if strings.Contains(pred.where, "date_added>=") {
		t.Fatalf("hot_only 默认关时不应有热门谓词：%s", pred.where)
	}
}

func TestClaimPredicatesHotOnlyOn(t *testing.T) {
	t.Setenv("ENRICH_PRESCRAPE_HOT_ONLY", "1")
	t.Setenv("ENRICH_PRESCRAPE_HOT_DAYS", "7")
	t.Setenv("ENRICH_PRESCRAPE_HOT_PRIORITY", "90")
	e := &Env{Tuning: NewTuning(nil)}
	now := time.Now()
	pred := e.buildClaimPredicates(context.Background(), QueueFill, now, false, false)
	if !strings.Contains(pred.where, "enrich_priority>=") ||
		!strings.Contains(pred.where, "date_added>=") ||
		!strings.Contains(pred.where, "repair_requested_at IS NOT NULL") {
		t.Fatalf("hot_only 开时缺热门谓词：%s", pred.where)
	}
	// 参数尾两项应为热门优先级与入库截止时刻（配置驱动）。
	if len(pred.args) < 2 {
		t.Fatalf("args 过少：%v", pred.args)
	}
	if got := pred.args[len(pred.args)-2]; got != 90 {
		t.Fatalf("hot priority arg=%v want 90", got)
	}
	cutoff, ok := pred.args[len(pred.args)-1].(time.Time)
	if !ok || !cutoff.Equal(now.AddDate(0, 0, -7)) {
		t.Fatalf("hot days cutoff=%v want %v", pred.args[len(pred.args)-1], now.AddDate(0, 0, -7))
	}
}
