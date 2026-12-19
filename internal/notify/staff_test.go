package notify

import (
	"context"
	"testing"
)

// 管理员 TG 通知在服务未接线时必须静默回 0，不 panic（proto/biz
// 直构 Server 的测试路径靠这条兜底）。
func TestNotifyStaffTelegramNilSafe(t *testing.T) {
	var nilSvc *Service
	if n := nilSvc.NotifyStaffTelegram(context.Background(), "t", "c", "share_guard", nil); n != 0 {
		t.Fatalf("nil service dispatched %d, want 0", n)
	}
	if n := (&Service{}).NotifyStaffTelegram(context.Background(), "t", "c", "", nil); n != 0 {
		t.Fatalf("pool-less service dispatched %d, want 0", n)
	}
}
