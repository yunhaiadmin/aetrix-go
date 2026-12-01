package seeksvc

// api/store_requests.py + emby_server/store_requests_contract.py 的
// 移植：想看商店三列表（读时到货联动 + 契约行形态）。

import (
	"context"
	"os"
	"strings"
)

// storeStateMap 对齐 STATUS_TO_R1_STATE。
var storeStateMap = map[string]string{
	"pending": "registered", "approved": "seeking",
	"completed": "stored", "rejected": "not_found", "withdrawn": "withdrawn",
}

// StoreEnabled 对齐 store_requests.store_enabled（env STORE_ENABLED
// 现读：不在关断集即开）。
func StoreEnabled() bool {
	raw := os.Getenv("STORE_ENABLED")
	if raw == "" {
		raw = "0"
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off", "":
		return false
	}
	return true
}

// storeRecord 对齐契约 RequestRecord 的组装。
func (s *Service) storeRecord(ctx context.Context, q Querier, row *RequestRow, libraryItemID any, voted bool) *Obj {
	state, ok := storeStateMap[row.Status]
	if !ok {
		state = row.Status
	}
	return NewObj().
		Set("request_id", row.ID).
		Set("tmdb_id", row.tmdbStr()).
		Set("movie_name", row.MovieName).
		Set("vote_count", row.VoteCount).
		Set("weighted_vote_count", int64(0)). // 由调用方覆盖
		Set("status", row.Status).
		Set("state", state).
		Set("in_library", libraryItemID != nil).
		Set("library_item_id", libraryItemID).
		Set("voted", voted).
		Set("message", "")
}

// storeListCore 是三列表的公共段：逐行 sync（有变更才提交）+ 契约
// 组装。sync 在独立短事务里逐行做（Python 在请求 session 里做、
// 末尾统一 commit；终态一致）。
func (s *Service) storeRecords(ctx context.Context, rowsList []*RequestRow, userID int64, admin bool) ([]any, error) {
	pool := s.deps.Pool
	out := []any{}
	ids := make([]int64, len(rowsList))
	for i, r := range rowsList {
		ids[i] = r.ID
	}
	weighted, err := s.weightedVotesFor(ctx, pool, ids)
	if err != nil {
		return nil, err
	}
	votedSet := map[int64]bool{}
	if !admin {
		votedSet, err = s.votedIDs(ctx, pool, userID, ids)
		if err != nil {
			return nil, err
		}
	}
	for _, row := range rowsList {
		// _sync_row：到货联动（独立短事务，变更才提交）
		tx, err := pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		changed, serr := s.SyncSeekLibraryRow(ctx, tx, row)
		if serr != nil {
			_ = tx.Rollback(ctx)
			return nil, serr
		}
		if changed {
			if err := tx.Commit(ctx); err != nil {
				return nil, err
			}
		} else {
			_ = tx.Rollback(ctx)
		}
		_, item, err := s.findLibraryItem(ctx, pool, row.tmdbStr())
		if err != nil {
			return nil, err
		}
		var itemID any
		if item != nil {
			itemID = item.ID
		}
		voted := admin == false && (row.UserID == userID || votedSet[row.ID])
		if admin {
			voted = false
		}
		rec := s.storeRecord(ctx, pool, row, itemID, voted)
		rec.Set("weighted_vote_count", weighted[row.ID])
		out = append(out, rec)
	}
	return out, nil
}

// StoreMyList 对齐 GET /api/user/store/requests。
func (s *Service) StoreMyList(ctx context.Context, user *UserRef) (*Obj, error) {
	pool := s.deps.Pool
	rows, err := pool.Query(ctx,
		`SELECT `+requestCols+` FROM movie_requests
		 WHERE tmdb_id IS NOT NULL AND tmdb_id <> ''
		   AND (user_id = $1 OR id IN (
		     SELECT request_id FROM movie_request_votes WHERE user_id = $1))
		 ORDER BY created_at DESC LIMIT 100`, user.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*RequestRow
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	items, err := s.storeRecords(ctx, list, user.ID, false)
	if err != nil {
		return nil, err
	}
	return NewObj().Set("items", items), nil
}

// StoreBoard 对齐 GET /api/user/store/requests/board。
func (s *Service) StoreBoard(ctx context.Context, user *UserRef) (*Obj, error) {
	pool := s.deps.Pool
	rows, err := pool.Query(ctx,
		`SELECT `+requestCols+` FROM movie_requests
		 WHERE tmdb_id IS NOT NULL AND tmdb_id <> ''
		   AND status IN ('pending', 'approved')
		 ORDER BY (SELECT COALESCE(SUM(COALESCE(v.weight_snapshot, 1)), 0)
		           FROM movie_request_votes v WHERE v.request_id = movie_requests.id) DESC,
		          created_at DESC
		 LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*RequestRow
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	items, err := s.storeRecords(ctx, list, user.ID, false)
	if err != nil {
		return nil, err
	}
	// sync 后过滤仍 ACTIVE 的前 50（storeRecords 已就地更新 row.Status）
	filtered := []any{}
	for i, row := range list {
		if activeStatuses[row.Status] {
			filtered = append(filtered, items[i])
		}
	}
	if len(filtered) > 50 {
		filtered = filtered[:50]
	}
	return NewObj().Set("items", filtered), nil
}

// StoreAdminList 对齐 GET /api/admin/store/requests。
func (s *Service) StoreAdminList(ctx context.Context) (*Obj, error) {
	pool := s.deps.Pool
	rows, err := pool.Query(ctx,
		`SELECT `+requestCols+` FROM movie_requests
		 WHERE tmdb_id IS NOT NULL AND tmdb_id <> ''
		 ORDER BY (SELECT COALESCE(SUM(COALESCE(v.weight_snapshot, 1)), 0)
		           FROM movie_request_votes v WHERE v.request_id = movie_requests.id) DESC,
		          created_at DESC
		 LIMIT 250`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*RequestRow
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	items, err := s.storeRecords(ctx, list, 0, true)
	if err != nil {
		return nil, err
	}
	if len(items) > 100 {
		items = items[:100]
	}
	return NewObj().Set("items", items), nil
}
