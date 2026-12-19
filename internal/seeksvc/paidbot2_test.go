package seeksvc

// 第二批状态图：NotifySeekCompleted 的 telegram 通道（求片到货卡）。
//
// 先红后绿：旧实现只传 ["in_app"]，本测试断言 tg_notify_seek
// 为真的用户应收到 "telegram" 通道（biz 接线据此发求片状态卡）。
// 2026-12-19：in_app 退役后，偏好关的用户 channels 为空（不再含 in_app）。
// DB 测试走 MB_TEST_DATABASE_URL 门控。

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

type seekNotifyCall struct {
	userID   int64
	event    string
	channels []string
}

func TestNotifySeekCompletedTelegramChannel(t *testing.T) {
	dsn := os.Getenv("MB_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("MB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS web_users;
		CREATE TABLE web_users (
			id bigint PRIMARY KEY, username text,
			tg_notify_seek boolean);
		INSERT INTO web_users (id, username, tg_notify_seek) VALUES
			(1, '夏夜', true),
			(2, '附议人', false);`); err != nil {
		t.Fatalf("setup: %v", err)
	}
	var calls []seekNotifyCall
	svc := New(Deps{Pool: pool, Log: slog.Default(),
		NotifyUserEvent: func(ctx context.Context, userID int64, eventType, title, content string, channels []string, relatedID, fromAdminID *int64) {
			calls = append(calls, seekNotifyCall{userID: userID, event: eventType, channels: append([]string{}, channels...)})
		}})
	season := "1"
	out := &markOutcome{
		Info:     &reviewInfo{ID: 101, UserID: 1, MovieName: "疾风劲草", Season: &season},
		Matched:  true,
		VoterIDs: []int64{2},
	}
	svc.NotifySeekCompleted(ctx, 9, out)
	if len(calls) != 2 {
		t.Fatalf("应通知请求人＋附议人共 2 次，实得 %d", len(calls))
	}
	has := func(ch []string, want string) bool {
		for _, c := range ch {
			if c == want {
				return true
			}
		}
		return false
	}
	if calls[0].userID != 1 || !has(calls[0].channels, "telegram") {
		t.Errorf("请求人（偏好开）应含 telegram 通道：%+v", calls[0])
	}
	if calls[1].userID != 2 || has(calls[1].channels, "telegram") {
		t.Errorf("附议人（偏好关）不应含 telegram 通道：%+v", calls[1])
	}
}
