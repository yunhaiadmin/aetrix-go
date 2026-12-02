package biz

// DV-80：额度驾驶舱用户盘配额探针的 biz 侧装配（探针本体在
// internal/proto，本文件只测缓存与逐行降级组装，探针用假
// 函数替换，不碰 DB/网络/真凭据）：
//   - 探针成功 → 行 status=ok＋三数；
//   - limit 测不到（不限量盘）→ status 仍 ok、limit/free
//     为 null（对齐 Python about_storage 返回 None 字段时
//     _user_disks_section 仍标 ok 的口径）；
//   - 探针失败 → 只降级本行（status=unknown＋三数 null）；
//   - 缓存：成功结果第二次取不再打探针；失败结果在负缓存
//     TTL 内也不再打探针。

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/proto"
)

func TestDV80QuotaDiskRowAndCache(t *testing.T) {
	resetCache := func() {
		driveQuotaCacheMu.Lock()
		driveQuotaCache = map[int64]driveQuotaCacheEntry{}
		driveQuotaCacheMu.Unlock()
	}
	resetCache()
	t.Cleanup(resetCache)

	origProbe := aboutProbeFn
	t.Cleanup(func() { aboutProbeFn = origProbe })

	ctx := context.Background()
	s := &Server{log: slog.Default()}
	label := "盘甲"

	rowVal := func(row *PyObj, key string) any {
		v, _ := row.Get(key)
		return v
	}

	// 成功：三数齐备 + 缓存命中（探针只打一次）。
	calls := 0
	aboutProbeFn = func(_ context.Context, _ *Server, _ int64) (*proto.DriveQuota, error) {
		calls++
		limit, usage, free := int64(1000), int64(250), int64(750)
		return &proto.DriveQuota{Limit: &limit, Usage: &usage, Free: &free}, nil
	}
	row := s.quotaDiskRow(ctx, 11, 21, &label)
	if got := rowVal(row, "status"); got != "ok" {
		t.Fatalf("success row status = %v, want ok", got)
	}
	if got := rowVal(row, "limit"); got != (PyNum{Raw: "1000"}) {
		t.Errorf("limit = %v, want PyNum 1000", got)
	}
	if got := rowVal(row, "free"); got != (PyNum{Raw: "750"}) {
		t.Errorf("free = %v, want PyNum 750", got)
	}
	_ = s.quotaDiskRow(ctx, 11, 21, &label)
	if calls != 1 {
		t.Errorf("probe calls after cached second row = %d, want 1", calls)
	}

	// 失败：本行降级 unknown＋三数 null；负缓存内不重打。
	resetCache()
	calls = 0
	aboutProbeFn = func(_ context.Context, _ *Server, _ int64) (*proto.DriveQuota, error) {
		calls++
		return nil, errors.New("boom")
	}
	row = s.quotaDiskRow(ctx, 12, 22, &label)
	if got := rowVal(row, "status"); got != "unknown" {
		t.Fatalf("failed row status = %v, want unknown", got)
	}
	for _, k := range []string{"limit", "usage", "free"} {
		if got := rowVal(row, k); got != nil {
			t.Errorf("failed row %s = %v, want nil", k, got)
		}
	}
	_ = s.quotaDiskRow(ctx, 12, 22, &label)
	if calls != 1 {
		t.Errorf("probe calls after negative-cached second row = %d, want 1", calls)
	}

	// limit 测不到：status ok、limit/free null、usage 照常。
	resetCache()
	aboutProbeFn = func(_ context.Context, _ *Server, _ int64) (*proto.DriveQuota, error) {
		usage := int64(42)
		return &proto.DriveQuota{Usage: &usage}, nil
	}
	row = s.quotaDiskRow(ctx, 13, 23, &label)
	if got := rowVal(row, "status"); got != "ok" {
		t.Fatalf("unlimited row status = %v, want ok", got)
	}
	if got := rowVal(row, "limit"); got != nil {
		t.Errorf("unlimited row limit = %v, want nil", got)
	}
	if got := rowVal(row, "usage"); got != (PyNum{Raw: "42"}) {
		t.Errorf("unlimited row usage = %v, want PyNum 42", got)
	}
	if got := rowVal(row, "free"); got != nil {
		t.Errorf("unlimited row free = %v, want nil", got)
	}
}
