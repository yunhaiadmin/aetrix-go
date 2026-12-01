package tgbot

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// 本文件移植 cedar backend/notify_prefs.py 的 tg_allowed：用户级
// TG 私聊偏好（web_users 上的开关列）。查不到/异常 → True（默认收）。

// 通知类别。
const (
	CatSeek   = "seek"
	CatExpiry = "expiry"
)

var prefFields = map[string]string{
	CatSeek:   "tg_notify_seek",
	CatExpiry: "tg_notify_expiry",
}

// Querier 抽象 pgxpool.Pool 与 pgx.Tx。
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// FieldFor 类别 → web_users 列名（未知类别回 error，对齐 ValueError）。
func FieldFor(category string) (string, error) {
	f, ok := prefFields[category]
	if !ok {
		return "", fmt.Errorf("未知通知类别: %q", category)
	}
	return f, nil
}

// TGAllowed 该用户是否愿意收这一类的 TG 私聊。
func TGAllowed(ctx context.Context, q Querier, userID *int64, category string) bool {
	if userID == nil {
		return true
	}
	field, err := FieldFor(category)
	if err != nil {
		// Python 在 tg_allowed 里先 field_for 再查库：未知类别抛
		// ValueError 给调用方。proactive 只用 CAT_SEEK，不会走到。
		panic(err)
	}
	var allowed *bool
	err = q.QueryRow(ctx,
		`SELECT `+field+` FROM web_users WHERE id = $1`, *userID).Scan(&allowed)
	if err != nil || allowed == nil {
		return true
	}
	return *allowed
}
