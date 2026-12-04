package builtin

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yunhaiadmin/aetrix-go/internal/plugins"
	"github.com/yunhaiadmin/aetrix-go/internal/tgbot"
)

// timeZero 表示 FlushDue 取当前时刻。
var timeZero = time.Time{}

// 本文件移植 cedar backend/plugins/builtin/proactive_notify.py：
// TG 主动播报插件（aetrix.proactive-notify）的契约适配层。播报判定
// 与发送实现在 internal/tgbot（proactive 本体），本层只做事件订阅、
// 调度登记与管理路由适配。

type proactiveModule struct {
	deps *Deps
	ctx  *plugins.Context
}

func (m *proactiveModule) Register(c *plugins.Context) error {
	m.ctx = c
	if err := c.On("seek.fulfilled", m.onSeekFulfilled); err != nil {
		return err
	}
	if err := c.On("transfer.terminal", m.onTransferTerminal); err != nil {
		return err
	}
	c.Every("flush", 5.0, m.flushTick)
	c.Route("GET", "status", m.hStatus, "admin")
	c.Route("POST", "flush-now", m.hFlushNow, "admin")
	return nil
}

// sessionTx 取发布方透传的事务；没有则自开（处理后由调用方 commit）。
func (m *proactiveModule) sessionTx(ctx context.Context, ev *plugins.EventContext) (pgx.Tx, bool, error) {
	if ev != nil && ev.Session != nil {
		if tx, ok := ev.Session.(pgx.Tx); ok {
			return tx, false, nil
		}
	}
	tx, err := m.deps.Pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	return tx, true, nil
}

func (m *proactiveModule) onSeekFulfilled(ctx context.Context, payload map[string]any, ev *plugins.EventContext) error {
	rawID, present := payload["request_id"]
	if !present || rawID == nil || !plugins.PyTruthy(rawID) {
		return nil
	}
	requestID, ok := plugins.PyInt(rawID)
	if !ok {
		return errBadPayload("request_id 须为整数")
	}
	tx, own, err := m.sessionTx(ctx, ev)
	if err != nil {
		return err
	}
	if own {
		defer tx.Rollback(ctx)
	}
	var req tgbot.MovieRequestRow
	var userID *int64
	// status 可空口径：指针中转扫，NULL 按空串落值（R7 硬化）。
	var reqStatus *string
	err = tx.QueryRow(ctx,
		`SELECT id, user_id, status, movie_name FROM movie_requests WHERE id = $1`,
		requestID).Scan(&req.ID, &userID, &reqStatus, &req.MovieName)
	if reqStatus != nil {
		req.Status = *reqStatus
	}
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil
		}
		return err
	}
	req.UserID = userID
	var voterIDs *[]int64
	if v, present := payload["voter_ids"]; present && v != nil {
		list, ok := v.([]any)
		if !ok {
			return errBadPayload("voter_ids 须为数组")
		}
		ids := make([]int64, 0, len(list))
		for _, item := range list {
			if item == nil {
				continue
			}
			n, ok := plugins.PyInt(item)
			if !ok {
				return errBadPayload("voter_ids 须为整数数组")
			}
			ids = append(ids, n)
		}
		voterIDs = &ids
	}
	if _, err := m.deps.Proactive.NoteStoreRequestCompleted(ctx, tx, &req, voterIDs); err != nil {
		return err
	}
	if own {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		m.deps.Proactive.WakeFlusher()
	}
	return nil
}

func (m *proactiveModule) onTransferTerminal(ctx context.Context, payload map[string]any, ev *plugins.EventContext) error {
	rawID, present := payload["job_id"]
	if !present || rawID == nil || !plugins.PyTruthy(rawID) {
		return nil
	}
	jobID, ok := plugins.PyInt(rawID)
	if !ok {
		return errBadPayload("job_id 须为整数")
	}
	tx, own, err := m.sessionTx(ctx, ev)
	if err != nil {
		return err
	}
	if own {
		defer tx.Rollback(ctx)
	}
	var job tgbot.TransferJobRow
	var itemID *int64
	var errorKind *string
	// owner_ref 可空口径：指针中转扫，NULL 按空串落值（R7 硬化）。
	var ownerRef *string
	err = tx.QueryRow(ctx,
		`SELECT id, status, owner_scope, trigger, owner_ref, item_id, error_kind
		 FROM emby_transfer_jobs WHERE id = $1`, jobID).Scan(
		&job.ID, &job.Status, &job.OwnerScope, &job.Trigger, &ownerRef,
		&itemID, &errorKind)
	if ownerRef != nil {
		job.OwnerRef = *ownerRef
	}
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil
		}
		return err
	}
	job.ItemID = itemID
	if errorKind != nil {
		job.ErrorKind = *errorKind
	}
	claimed, err := m.deps.Proactive.NoteTransferTerminal(ctx, tx, &job)
	if err != nil {
		return err
	}
	if own {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		if claimed {
			m.deps.Proactive.WakeFlusher()
		}
	}
	return nil
}

type payloadError struct{ msg string }

func (e *payloadError) Error() string { return e.msg }

func errBadPayload(msg string) error { return &payloadError{msg: msg} }

func (m *proactiveModule) flushTick(ctx context.Context) error {
	m.deps.Proactive.FlushDue(ctx, timeZero)
	return nil
}

func (m *proactiveModule) hStatus(ctx context.Context, req *plugins.Request) (int, any, error) {
	p := m.deps.Proactive
	return 200, map[string]any{
		"store_arrival_enabled": p.StoreArrivalEnabled(ctx, m.deps.Pool),
		"transfer_done_enabled": p.TransferDoneEnabled(ctx, m.deps.Pool),
		"flusher_env_enabled":   tgbot.FlusherEnabled(),
	}, nil
}

func (m *proactiveModule) hFlushNow(ctx context.Context, req *plugins.Request) (int, any, error) {
	sent := m.deps.Proactive.FlushDue(ctx, timeZero)
	return 200, map[string]any{"sent": sent}, nil
}
