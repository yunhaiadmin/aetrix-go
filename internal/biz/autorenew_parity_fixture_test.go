package biz

// G9c 自动续费影子验证夹具（灰度设计稿 §4.6）：env 门控的一次性
// 对拍驱动——对隔离库以固定 now 跑一轮 processAutoRenewals，再按
// 账本调度线同一路径 sendFulfillNotifications，把统计与待发通知
// 落 JSON，供 tools/autorenew-parity/compare.py 与 Python 侧逐项
// 比对（扣款额、订单号形态、幂等键、失败通知文案、终态行）。
//
// 未设 AUTORENEW_PARITY_DSN 时跳过（CI 无库环境，与 dv40 真库
// 测试同一先例）。由 tools/autorenew-parity/run.sh 编排调用。

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestAutoRenewParityFixture(t *testing.T) {
	dsn := os.Getenv("AUTORENEW_PARITY_DSN")
	if dsn == "" {
		t.Skip("AUTORENEW_PARITY_DSN 未设：跳过 G9c 自动续费对拍夹具")
	}
	now, err := time.ParseInLocation("2006-01-02T15:04:05",
		os.Getenv("AUTORENEW_PARITY_NOW"), time.UTC)
	if err != nil {
		t.Fatalf("AUTORENEW_PARITY_NOW 解析失败: %v", err)
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("连接隔离库失败: %v", err)
	}
	defer pool.Close()

	s := New(pool, nil, "autorenew-parity-secret")
	renewed, failed, skipped, pendings := s.processAutoRenewals(ctx, now)
	s.sendFulfillNotifications(ctx, pendings)

	type pend struct {
		EventType string `json:"event_type"`
		UserID    int64  `json:"user_id"`
		Title     string `json:"title"`
		Content   string `json:"content"`
		RelatedID *int64 `json:"related_id"`
	}
	out := struct {
		Renewed int64  `json:"renewed"`
		Failed  int64  `json:"failed"`
		Skipped int64  `json:"skipped"`
		Pending []pend `json:"pending"`
	}{Renewed: renewed, Failed: failed, Skipped: skipped, Pending: []pend{}}
	for _, p := range pendings {
		out.Pending = append(out.Pending, pend{
			EventType: p.EventType, UserID: p.UserID, Title: p.Title,
			Content: p.Content, RelatedID: p.RelatedID,
		})
	}
	raw, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		t.Fatalf("结果序列化失败: %v", err)
	}
	if err := os.WriteFile(os.Getenv("AUTORENEW_PARITY_OUT"),
		raw, 0o644); err != nil {
		t.Fatalf("结果落盘失败: %v", err)
	}
	t.Logf("go fixture: renewed=%d failed=%d skipped=%d pending=%d",
		renewed, failed, skipped, len(pendings))
}
